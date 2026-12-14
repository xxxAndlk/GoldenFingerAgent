// Package agentshare 维护金手指与其它 Agent 之间共享的 Skill 与 MCP 配置。
//
// 设计边界：
//   - 只读本机已有配置，不修改 Claude Code / Pi / Codex 等 Agent 的文件；
//   - 注册表只做发现、去重、选择和“生成一次性注入文件”；
//   - 真正执行 MCP 的是目标 Agent（Pi/Claude Code），金手指不代理 MCP 调用；
//   - 密钥、环境变量和请求头只在目标进程的临时配置里出现，HTTP 视图全部脱敏。
package agentshare

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Skill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Path        string   `json:"path"`
	Dir         string   `json:"dir"`
	Source      string   `json:"source"`
	Sources     []string `json:"sources,omitempty"`
	Hash        string   `json:"hash"`
	Conflict    bool     `json:"conflict,omitempty"`
}

type MCPServer struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Transport   string            `json:"transport"` // stdio | http
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	URL         string            `json:"url,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Tools       []string          `json:"tools,omitempty"`
	Source      string            `json:"source"`
	Sources     []string          `json:"sources,omitempty"`
	Hash        string            `json:"hash"`
	Conflict    bool              `json:"conflict,omitempty"`
}

// MCPView 是 HTTP API 可安全返回的 MCP 摘要：不包含 env/headers 的值。
type MCPView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Transport   string   `json:"transport"`
	Command     string   `json:"command,omitempty"`
	ArgCount    int      `json:"arg_count,omitempty"`
	URL         string   `json:"url,omitempty"`
	Source      string   `json:"source"`
	Sources     []string `json:"sources,omitempty"`
	EnvKeys     []string `json:"env_keys,omitempty"`
	HeaderKeys  []string `json:"header_keys,omitempty"`
	Tools       []string `json:"tools,omitempty"`
	ToolCount   int      `json:"tool_count,omitempty"`
	HasSecrets  bool     `json:"has_secrets"`
	Conflict    bool     `json:"conflict,omitempty"`
}

type Snapshot struct {
	Skills      []Skill   `json:"skills"`
	MCPServers  []MCPView `json:"mcp_servers"`
	Warnings    []string  `json:"warnings,omitempty"`
	RefreshedAt string    `json:"refreshed_at,omitempty"`
}

type Selection struct {
	Skills     []string `json:"skills,omitempty"`
	MCPServers []string `json:"mcp_servers,omitempty"`
}

type Registry struct {
	mu              sync.RWMutex
	skills          map[string]*Skill
	mcp             map[string]*MCPServer
	warnings        []string
	extraSkillRoots []string
	refreshed       time.Time
}

func New() *Registry {
	return &Registry{skills: map[string]*Skill{}, mcp: map[string]*MCPServer{}}
}

// SetSkillRoots 允许调用方补充本地技能根目录（例如打包后 server/skills）。
func (r *Registry) SetSkillRoots(roots []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.extraSkillRoots = append([]string(nil), roots...)
}

// Refresh 重新扫描本机 Skill 与 MCP 配置。workspace 用于项目级 .claude/.pi/.agents。
func (r *Registry) Refresh(workspace, home string) {
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}
	if strings.TrimSpace(workspace) == "" {
		workspace, _ = os.Getwd()
	}
	skills := map[string]*Skill{}
	mcp := map[string]*MCPServer{}
	var warnings []string

	skillRoots := []struct {
		path   string
		source string
	}{
		{filepath.Join(workspace, "skills"), "金手指"},
		{filepath.Join(workspace, "server", "skills"), "金手指"},
		{filepath.Join(workspace, "desktop", "server", "skills"), "金手指"},
		{filepath.Join(home, ".claude", "skills"), "Claude Code"},
		{filepath.Join(home, ".agents", "skills"), "Agent Skills"},
		{filepath.Join(home, ".pi", "agent", "skills"), "Pi"},
		{filepath.Join(workspace, ".claude", "skills"), "项目 Claude Code"},
		{filepath.Join(workspace, ".agents", "skills"), "项目 Agent Skills"},
		{filepath.Join(workspace, ".pi", "skills"), "项目 Pi"},
	}
	for _, root := range skillRoots {
		scanSkillRoot(root.path, root.source, skills, &warnings)
	}
	r.mu.RLock()
	extras := append([]string(nil), r.extraSkillRoots...)
	r.mu.RUnlock()
	for _, root := range extras {
		if strings.TrimSpace(root) != "" {
			scanSkillRoot(filepath.Join(root, "skills"), "金手指", skills, &warnings)
		}
	}

	mcpConfigs := []struct {
		path   string
		source string
	}{
		{filepath.Join(home, ".claude.json"), "Claude Code"},
		{filepath.Join(home, ".claude", "settings.json"), "Claude Code"},
		{filepath.Join(home, ".pi", "agent", "mcp.json"), "Pi"},
		{filepath.Join(home, ".cursor", "mcp.json"), "Cursor"},
		{filepath.Join(home, ".config", "opencode", "opencode.json"), "OpenCode"},
		{filepath.Join(home, ".gemini", "settings.json"), "Gemini"},
		{filepath.Join(workspace, ".mcp.json"), "项目 MCP"},
		{filepath.Join(workspace, ".pi", "mcp.json"), "项目 Pi"},
		{filepath.Join(workspace, ".vscode", "mcp.json"), "项目 VS Code"},
	}
	for _, cfg := range mcpConfigs {
		scanMCPFile(cfg.path, cfg.source, mcp, &warnings)
	}
	scanOhMyGame(home, mcp, &warnings)

	r.mu.Lock()
	r.skills, r.mcp = skills, mcp
	r.warnings = warnings
	r.refreshed = time.Now()
	r.mu.Unlock()
}

func (r *Registry) Snapshot() Snapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := Snapshot{Skills: make([]Skill, 0, len(r.skills)), MCPServers: make([]MCPView, 0, len(r.mcp))}
	for _, item := range r.skills {
		out.Skills = append(out.Skills, *item)
	}
	for _, item := range r.mcp {
		out.MCPServers = append(out.MCPServers, mcpView(item))
	}
	sort.Slice(out.Skills, func(i, j int) bool {
		if out.Skills[i].Source != out.Skills[j].Source {
			return out.Skills[i].Source < out.Skills[j].Source
		}
		return out.Skills[i].Name < out.Skills[j].Name
	})
	sort.Slice(out.MCPServers, func(i, j int) bool {
		if out.MCPServers[i].Source != out.MCPServers[j].Source {
			return out.MCPServers[i].Source < out.MCPServers[j].Source
		}
		return out.MCPServers[i].Name < out.MCPServers[j].Name
	})
	out.Warnings = append(out.Warnings, r.warnings...)
	if !r.refreshed.IsZero() {
		out.RefreshedAt = r.refreshed.Format(time.RFC3339)
	}
	return out
}

func sanitizeURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if index := strings.IndexAny(raw, "?#"); index >= 0 {
		return raw[:index]
	}
	return raw
}

func mcpView(item *MCPServer) MCPView {
	view := MCPView{
		ID: item.ID, Name: item.Name, Description: item.Description, Transport: item.Transport,
		Command: item.Command, ArgCount: len(item.Args), URL: sanitizeURL(item.URL),
		Source: item.Source, Sources: append([]string(nil), item.Sources...), Conflict: item.Conflict,
		Tools: append([]string(nil), item.Tools...), ToolCount: len(item.Tools),
	}
	for key := range item.Env {
		view.EnvKeys = append(view.EnvKeys, key)
	}
	for key := range item.Headers {
		view.HeaderKeys = append(view.HeaderKeys, key)
	}
	sort.Strings(view.EnvKeys)
	sort.Strings(view.HeaderKeys)
	view.HasSecrets = len(view.EnvKeys) > 0 || len(view.HeaderKeys) > 0
	return view
}

// Resolve 把用户/模型给出的 ID 或名称解析成真实配置。未知 ID 返回错误，
// 避免拼写错误悄悄变成“没有共享资源”。
func (r *Registry) Resolve(sel Selection) (Selection, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := Selection{}
	for _, key := range sel.Skills {
		item := findSkill(r.skills, key)
		if item == nil {
			return Selection{}, fmt.Errorf("未找到共享 Skill：%s", key)
		}
		out.Skills = appendUnique(out.Skills, item.ID)
	}
	for _, key := range sel.MCPServers {
		item := findMCP(r.mcp, key)
		if item == nil {
			return Selection{}, fmt.Errorf("未找到共享 MCP：%s", key)
		}
		out.MCPServers = appendUnique(out.MCPServers, item.ID)
	}
	return out, nil
}

func (r *Registry) SkillsByID(ids []string) []Skill {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Skill, 0, len(ids))
	for _, id := range ids {
		if item := findSkill(r.skills, id); item != nil {
			out = append(out, *item)
		}
	}
	return out
}

func (r *Registry) MCPByID(ids []string) []MCPServer {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]MCPServer, 0, len(ids))
	for _, id := range ids {
		if item := findMCP(r.mcp, id); item != nil {
			out = append(out, *item)
		}
	}
	return out
}

// SelectForTask 按任务文本做轻量匹配。自动选择只用于 Skill（纯文本）；
// MCP 会启动外部进程，必须由调用方显式指定，避免“发现即执行”。
func (r *Registry) SelectForTask(task string, maxSkills int) []string {
	if maxSkills <= 0 {
		maxSkills = 3
	}
	task = strings.ToLower(task)
	r.mu.RLock()
	defer r.mu.RUnlock()
	type scored struct {
		id    string
		score int
	}
	var candidates []scored
	for _, item := range r.skills {
		score := matchScore(task, item.Name, item.Description)
		if score > 0 {
			candidates = append(candidates, scored{id: item.ID, score: score})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].id < candidates[j].id
	})
	var out []string
	for _, item := range candidates {
		if len(out) >= maxSkills {
			break
		}
		out = append(out, item.id)
	}
	return out
}

// SelectMCPForTask 只在任务文本明确提到某个 MCP 名称时自动选择它。
// MCP 会启动外部进程，不能仅凭描述关键词猜测；显式点名是用户意图的强信号。
func (r *Registry) SelectMCPForTask(task string, max int) []string {
	if max <= 0 {
		max = 2
	}
	task = strings.ToLower(task)
	r.mu.RLock()
	defer r.mu.RUnlock()
	type scored struct {
		id    string
		score int
	}
	var candidates []scored
	for id, item := range r.mcp {
		name := strings.ToLower(strings.TrimSpace(item.Name))
		if name == "" {
			continue
		}
		aliases := []string{name}
		for _, suffix := range []string{"-studio", "-mcp", "_mcp", " mcp"} {
			if strings.HasSuffix(name, suffix) {
				aliases = append(aliases, strings.TrimSpace(strings.TrimSuffix(name, suffix)))
			}
		}
		score := 0
		for _, alias := range aliases {
			if len(alias) >= 3 && containsName(task, alias) {
				score = len(alias)
				break
			}
		}
		if score > 0 {
			candidates = append(candidates, scored{id: id, score: score})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].id < candidates[j].id
	})
	var out []string
	for _, item := range candidates {
		if len(out) >= max {
			break
		}
		out = append(out, item.id)
	}
	return out
}

func containsName(task, name string) bool {
	for start := 0; start+len(name) <= len(task); {
		index := strings.Index(task[start:], name)
		if index < 0 {
			return false
		}
		index += start
		end := index + len(name)
		beforeOK := index == 0 || !isASCIIAlnum(task[index-1])
		afterOK := end == len(task) || !isASCIIAlnum(task[end])
		if beforeOK && afterOK {
			return true
		}
		start = index + 1
	}
	return false
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func matchScore(task, name, description string) int {
	name = strings.ToLower(strings.TrimSpace(name))
	description = strings.ToLower(strings.TrimSpace(description))
	score := 0
	if name != "" && strings.Contains(task, name) {
		score += 8
	}
	for _, token := range tokenize(name + " " + description) {
		if len([]rune(token)) < 2 {
			continue
		}
		if strings.Contains(task, token) {
			score++
		}
	}
	return score
}

func tokenize(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && !(r >= 'A' && r <= 'Z') && r < 0x4e00
	})
}

func findSkill(items map[string]*Skill, key string) *Skill {
	key = strings.TrimSpace(strings.ToLower(key))
	if key == "" {
		return nil
	}
	if item, ok := items[key]; ok {
		return item
	}
	for _, item := range items {
		if strings.ToLower(item.Name) == key {
			return item
		}
	}
	return nil
}

func findMCP(items map[string]*MCPServer, key string) *MCPServer {
	key = strings.TrimSpace(strings.ToLower(key))
	if key == "" {
		return nil
	}
	if item, ok := items[key]; ok {
		return item
	}
	for _, item := range items {
		if strings.ToLower(item.Name) == key {
			return item
		}
	}
	return nil
}

func scanSkillRoot(root, source string, out map[string]*Skill, warnings *[]string) {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return
	}
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry == nil {
			return nil
		}
		if !entry.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		depth := len(strings.Split(filepath.ToSlash(rel), "/"))
		if rel != "." && depth > 3 {
			return filepath.SkipDir
		}
		skillPath := filepath.Join(path, "SKILL.md")
		raw, readErr := os.ReadFile(skillPath)
		if readErr != nil {
			return nil
		}
		meta, body := parseFrontmatter(string(raw))
		name := strings.TrimSpace(meta["name"])
		if name == "" {
			name = filepath.Base(path)
		}
		desc := strings.TrimSpace(meta["description"])
		if desc == "" {
			desc = firstParagraph(body)
		}
		if desc == "" {
			*warnings = append(*warnings, fmt.Sprintf("Skill %s 缺少说明，已跳过", skillPath))
			return filepath.SkipDir
		}
		id := slug(name)
		if id == "" {
			id = slug(filepath.Base(path))
		}
		hash := hashString(name + "\x00" + desc + "\x00" + body)
		item := &Skill{ID: id, Name: name, Description: desc, Path: skillPath, Dir: path,
			Source: source, Sources: []string{source}, Hash: hash}
		if existing, ok := out[id]; ok {
			existing.Sources = appendUnique(existing.Sources, source)
			existing.Source = strings.Join(existing.Sources, " / ")
			if existing.Hash != hash {
				existing.Conflict = true
			}
		} else {
			out[id] = item
		}
		return filepath.SkipDir
	})
}

func scanMCPFile(path, source string, out map[string]*MCPServer, warnings *[]string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		*warnings = append(*warnings, fmt.Sprintf("%s 不是有效 JSON，已跳过 MCP", path))
		return
	}
	collections := []any{root["mcpServers"], root["servers"]}
	if mcp, ok := root["mcp"].(map[string]any); ok {
		collections = append(collections, mcp)
	}
	for _, collection := range collections {
		servers, ok := collection.(map[string]any)
		if !ok {
			continue
		}
		for name, value := range servers {
			cfg, ok := value.(map[string]any)
			if !ok {
				continue
			}
			if enabled, ok := cfg["enabled"].(bool); ok && !enabled {
				continue
			}
			server, ok := mcpFromConfig(name, cfg, source)
			if !ok {
				continue
			}
			mergeMCP(out, server)
		}
	}
}

func mcpFromConfig(name string, cfg map[string]any, source string) (MCPServer, bool) {
	server := MCPServer{ID: slug(name), Name: name, Source: source, Sources: []string{source}}
	if server.ID == "" {
		server.ID = slug("mcp-" + name)
	}
	server.Description = stringValue(cfg["description"])
	if command := stringValue(cfg["command"]); command != "" {
		server.Transport = "stdio"
		server.Command = command
		server.Args = stringSlice(cfg["args"])
		server.Env = stringMap(cfg["env"])
	} else if commandList := stringSlice(cfg["command"]); len(commandList) > 0 {
		server.Transport = "stdio"
		server.Command = commandList[0]
		server.Args = commandList[1:]
		server.Env = stringMap(cfg["environment"])
	} else if url := stringValue(cfg["url"]); url != "" {
		server.Transport = "http"
		server.URL = url
		server.Headers = stringMap(cfg["headers"])
	} else {
		return MCPServer{}, false
	}
	if typ := strings.ToLower(stringValue(cfg["type"])); typ == "remote" && server.URL == "" {
		return MCPServer{}, false
	}
	if len(server.Args) == 0 {
		server.Args = stringSlice(cfg["args"])
	}
	if len(server.Env) == 0 {
		server.Env = stringMap(cfg["environment"])
	}
	server.Hash = hashString(server.Transport + "\x00" + server.Command + "\x00" + strings.Join(server.Args, "\x00") + "\x00" + server.URL)
	if server.Hash == "" || (server.Transport == "stdio" && server.Command == "") || (server.Transport == "http" && server.URL == "") {
		return MCPServer{}, false
	}
	return server, true
}

func mergeMCP(out map[string]*MCPServer, server MCPServer) {
	if existing, ok := out[server.ID]; ok {
		existing.Sources = appendUnique(existing.Sources, server.Source)
		existing.Source = strings.Join(existing.Sources, " / ")
		if existing.Hash != server.Hash {
			existing.Conflict = true
		}
		return
	}
	out[server.ID] = &server
}

func scanOhMyGame(home string, out map[string]*MCPServer, warnings *[]string) {
	roots := []string{
		filepath.Join(home, "AppData", "Roaming", "OhMyGame"),
		`D:\WebApp\OhMyGame`,
	}
	if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
		roots = append(roots, filepath.Join(appData, "OhMyGame"), filepath.Join(appData, "ohmygame"))
	}
	if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
		roots = append(roots, filepath.Join(localAppData, "Programs", "OhMyGame"))
	}
	seen := map[string]bool{}
	for _, root := range roots {
		if root == "" {
			continue
		}
		root = filepath.Clean(root)
		if seen[strings.ToLower(root)] {
			continue
		}
		seen[strings.ToLower(root)] = true
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		endpointDir := filepath.Join(root, "external-mcp")
		endpointPath := filepath.Join(endpointDir, "endpoint.json")
		if info, err := os.Stat(endpointPath); err != nil || info.IsDir() {
			endpointDir = filepath.Join(root, "data", "external-mcp")
			endpointPath = filepath.Join(endpointDir, "endpoint.json")
		}
		tools := readToolNames(filepath.Join(endpointDir, "tools.json"))
		if raw, err := os.ReadFile(endpointPath); err == nil {
			var payload struct {
				URL   string `json:"url"`
				Token string `json:"token"`
			}
			if json.Unmarshal(raw, &payload) == nil && payload.URL != "" {
				server := MCPServer{
					ID: "ohmygame-studio", Name: "ohmygame-studio",
					Description: "OhMyGame 创意/游戏制作工具：图像、视频、3D、画布、游戏试玩",
					Transport:   "http", URL: payload.URL, Tools: tools,
					Headers: map[string]string{"Authorization": "Bearer " + payload.Token},
					Source:  "OhMyGame · external-mcp", Sources: []string{"OhMyGame · external-mcp"},
				}
				server.Hash = hashString(server.Transport + "\x00" + server.URL)
				mergeMCP(out, server)
				return
			}
		}
		for _, candidate := range []string{
			filepath.Join(root, "bin", "ohmygame-mcp.exe"),
			filepath.Join(root, "bin", "ohmygame-mcp.cmd"),
			filepath.Join(root, "bin", "ohmygame-mcp"),
			filepath.Join(root, "data", "bin", "ohmygame-mcp.exe"),
			filepath.Join(root, "data", "bin", "ohmygame-mcp.cmd"),
			filepath.Join(root, "data", "bin", "ohmygame-mcp"),
		} {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				server := MCPServer{
					ID: "ohmygame-studio", Name: "ohmygame-studio",
					Description: "OhMyGame 创意/游戏制作工具：图像、视频、3D、画布、游戏试玩",
					Transport:   "stdio", Command: candidate, Tools: tools,
					Source: "OhMyGame · launcher", Sources: []string{"OhMyGame · launcher"},
				}
				server.Hash = hashString(server.Transport + "\x00" + server.Command)
				mergeMCP(out, server)
				return
			}
		}
		*warnings = append(*warnings, "OhMyGame 已安装，但 MCP Server 未启用或未找到 launcher："+root)
	}
}

// readToolNames 解析 OhMyGame external-mcp/tools.json 的公开工具名。
// 格式在版本间可能是数组或 {"tools":[...]}，这里两种都接受。
func readToolNames(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var array []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &array) == nil {
		return toolNameList(array)
	}
	var payload struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if json.Unmarshal(raw, &payload) == nil {
		return toolNameList(payload.Tools)
	}
	var mapping map[string]json.RawMessage
	if json.Unmarshal(raw, &mapping) == nil {
		var out []string
		for name := range mapping {
			out = append(out, name)
		}
		sort.Strings(out)
		return out
	}
	return nil
}

func toolNameList(items []struct {
	Name string `json:"name"`
}) []string {
	var out []string
	for _, item := range items {
		if strings.TrimSpace(item.Name) != "" {
			out = append(out, item.Name)
		}
	}
	sort.Strings(out)
	return out
}

func parseFrontmatter(raw string) (map[string]string, string) {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return map[string]string{}, text
	}
	rest := text[4:]
	index := strings.Index(rest, "\n---")
	if index < 0 {
		return map[string]string{}, text
	}
	meta := map[string]string{}
	for _, line := range strings.Split(rest[:index], "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		meta[strings.TrimSpace(strings.ToLower(key))] = strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return meta, rest[index+4:]
}

func firstParagraph(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "#"))
		if line != "" {
			return line
		}
	}
	return ""
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

func slug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r >= 0x4e00:
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func appendUnique(items []string, item string) []string {
	item = strings.TrimSpace(item)
	if item == "" {
		return items
	}
	for _, existing := range items {
		if existing == item {
			return items
		}
	}
	return append(items, item)
}

func stringValue(value any) string {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return ""
}

func stringSlice(value any) []string {
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...)
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

func stringMap(value any) map[string]string {
	out := map[string]string{}
	switch typed := value.(type) {
	case map[string]string:
		for k, v := range typed {
			out[k] = v
		}
	case map[string]any:
		for k, v := range typed {
			if text, ok := v.(string); ok {
				out[k] = text
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

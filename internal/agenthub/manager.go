// Package agenthub 统一发现、调用和记录本机及 A2A Agent。
package agenthub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"goldenfinger/agent/internal/agentsessions"
	"goldenfinger/agent/internal/agentshare"
	"goldenfinger/agent/internal/magpie"
	"goldenfinger/agent/internal/worktask"
)

type Agent struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Installed    bool     `json:"installed"`
	Running      bool     `json:"running"`
	Executable   string   `json:"executable,omitempty"`
	Endpoint     string   `json:"endpoint,omitempty"`
	Description  string   `json:"description"`
	Capabilities []string `json:"capabilities"`
	Detail       string   `json:"detail,omitempty"`
	// ProtocolVersion 是从 Agent Card 接口选出的 A2A 协议版本（0.3 / 1.0）。
	ProtocolVersion string `json:"protocol_version,omitempty"`
	// Weight 是未被显式指定目标时的派发优先级（越大越优先）。
	Weight int `json:"weight"`
	// Skills/MCPServers 是从本机其它 Agent 配置里发现、去重后的共享工具摘要。
	Skills     []string `json:"skills,omitempty"`
	MCPServers []string `json:"mcp_servers,omitempty"`
}

type Process struct {
	Name             string `json:"Name"`
	Path             string `json:"Path"`
	MainWindowHandle int64  `json:"MainWindowHandle"`
}

type Endpoint struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	URL   string `json:"url"`
	Token string `json:"token,omitempty"`
	// ProtocolVersion 在 Agent Card 未声明版本时显式指定兼容版本（0.3 / 1.0）。
	ProtocolVersion string `json:"protocol_version,omitempty"`
}

type endpointFile struct {
	A2A []Endpoint `json:"a2a"`
}

type Invocation struct {
	AgentID string `json:"agent_id"`
	Kind    string `json:"kind"`
	Output  string `json:"output"`
	TaskID  string `json:"task_id,omitempty"`
	// SessionID 是目标 Agent 的原生会话 ID（Pi/Claude/OhMyGame），
	// 与 TaskID 分开是为了不把 A2A task 与 Agent session 混为一谈。
	SessionID string `json:"session_id,omitempty"`
	// Model 是本次派发实际指定的模型（Magpie provider/model 或 Agent 原生模型名）；为空表示沿用 Agent 配置。
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	MaxContext      int    `json:"max_context,omitempty"`
	MaxOutput       int    `json:"max_output,omitempty"`
	State           string `json:"state,omitempty"`
	// Question/QuestionID/Options 仅在目标 Agent 等待用户输入时返回（BMA awaiting_clarify），
	// 让调度界面可以就地答复，而不是把整次派发耗到超时。
	Question   string             `json:"question,omitempty"`
	QuestionID string             `json:"question_id,omitempty"`
	Options    []InvocationOption `json:"options,omitempty"`
	// Artifacts 是外部 Agent 返回的文件产物；正文不进入 Output。
	Artifacts []AgentArtifact `json:"artifacts,omitempty"`
}

// AgentArtifact 是外部 Agent 返回的文件产物元数据。
type AgentArtifact struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	MediaType   string `json:"media_type"`
	Size        int64  `json:"size_bytes"`
	SHA256      string `json:"sha256,omitempty"`
	ExternalURI string `json:"external_uri,omitempty"`
	LocalPath   string `json:"local_path,omitempty"`
}

type InvocationOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type Manager struct {
	Workspace  string
	ConfigPath string
	BMAURL     string
	// BMAPath 是桌面版 app\launch.ps1 或 bma-server.exe 的完整路径；
	// BMA 未运行时据此直接拉起，不再依赖「端口是否可连」的猜测。
	BMAPath string
	// BMAToken 是安装目录 .env 里的 BMA_API_TOKEN（启用鉴权时使用）。
	BMAToken string
	// BMALaunch 是拉起实现（可注入以便测试）；为 nil 时使用系统默认实现。
	BMALaunch   func(context.Context, string) error
	HTTP        *http.Client
	LookPath    func(string) (string, error)
	ProbeCLI    func(context.Context, string, string) (string, error)
	Processes   func(context.Context) ([]Process, error)
	FindDesktop func(context.Context, catalogEntry) string
	OpenDesktop func(context.Context, Agent) (Invocation, error)
	OpenCLI     func(context.Context, Agent, string) (Invocation, error)
	// Magpie 是本机统一模型网关；nil 时只保留各 Agent 自己的配置。
	Magpie *magpie.Client
	// ModelDefaults 返回用户为某个 Agent 保存的统一模型配置；显式派发参数优先。
	ModelDefaults func(agentID string) ModelOptions
	// Shared 是 Skill/MCP 共享注册表；nil 时只做普通分派。
	Shared *agentshare.Registry
	// Sessions 读取并记住其它 Agent 的原生会话；nil 时不能按 session_id 续做。
	Sessions *agentsessions.Service
	// Tasks 用于把外部 Agent 会话登记成 WorkTask；nil 时 register_work_task 不可用。
	Tasks *worktask.Service

	// Agent 扫描较重（进程、PATH、CLI 版本探测）。列表/调用默认读缓存，
	// 只有“重新扫描”或发现目标不存在时才刷新。
	cacheMu      sync.RWMutex
	scanMu       sync.Mutex
	cachedAgents []Agent
	cacheReady   bool
}

type catalogEntry struct {
	id, name, kind, command, description string
	processNames                         []string
	args                                 []string
	paths                                []string
	output                               string
}

var catalog = []catalogEntry{
	{id: "claude-code", name: "Claude Code", kind: "cli", command: "claude", processNames: []string{"claude"}, args: []string{"--print", "--output-format", "json"}, output: "json", description: "编程主力：用 claude --print 非交互改代码、跑测试、处理仓库任务"},
	{id: "pi", name: "Pi", kind: "cli", command: "pi", processNames: []string{"pi"}, args: []string{"--print"}, description: "编程主力：用 pi --print 非交互改代码、跑测试、处理仓库任务"},
	{id: "codex", name: "Codex", kind: "cli", command: "codex", processNames: []string{"codex"}, args: []string{"exec"}, description: "OpenAI Codex 编程 Agent：非交互执行仓库任务"},
	{id: "ohmygame", name: "OhMyGame", kind: "desktop", command: "ohmygame", processNames: []string{"OhMyGame", "ohmygame"}, paths: []string{`D:\WebApp\OhMyGame\OhMyGame.exe`, `%LOCALAPPDATA%\Programs\OhMyGame\OhMyGame.exe`, `%APPDATA%\ohmygame\OhMyGame.exe`}, description: "创意/游戏制作桌面 Agent；通过 ohmygame-studio MCP 提供图像、视频、3D、画布与游戏工具"},
	{id: "chatgpt", name: "ChatGPT", kind: "desktop", processNames: []string{"ChatGPT"}, description: "桌面 Agent，可启动、唤起并通过本机窗口提交任务"},
	{id: "hermes", name: "Hermes", kind: "cli", command: "hermes", processNames: []string{"hermes"}, args: []string{"-p"}, description: "Hermes Agent 命令行"},
	{id: "deepseek-harness", name: "DeepSeek Harness", kind: "desktop", command: "deepseek", processNames: []string{"DeepSeekHarness", "DeepSeek Harness", "deepseek-harness"}, description: "DeepSeek Harness 命令行或桌面 Agent"},
	{id: "kimi-code", name: "Kimi Code", kind: "cli", command: "kimi", processNames: []string{"KimiCode", "kimi-code"}, args: []string{"-p"}, description: "Kimi Code 编程 Agent"},
	{id: "kimiwork", name: "KimiWork", kind: "desktop", processNames: []string{"Kimi"}, description: "KimiWork 桌面 Agent，可启动、唤起并通过本机窗口提交任务"},
	{id: "workbuddy", name: "WorkBuddy", kind: "desktop", processNames: []string{"WorkBuddy"}, description: "WorkBuddy 桌面 Agent，可启动、唤起并通过本机窗口提交任务"},
	{id: "qoder", name: "Qoder", kind: "desktop", command: "qoder", processNames: []string{"Qoder", "Qoder Launcher"}, description: "Qoder 桌面编程 Agent，可启动、唤起并分派任务"},
	{id: "magpie", name: "Magpie", kind: "gateway", command: "magpie", processNames: []string{"magpie", "magpie-windows-amd64"}, paths: []string{`D:\app\Magpie\magpie-windows-amd64.exe`, `%LOCALAPPDATA%\Programs\Magpie\magpie-windows-amd64.exe`}, description: "本机统一模型网关：统一管理各家订阅/API Key 模型，并把选定模型写进各 Agent"},
	{id: "bma", name: "BMA", kind: "bma", command: "bma-server", processNames: []string{"bma-server"}, description: "日常助理与真机桌面操控（打开/点击/输入/截图）；编程任务优先交给 Claude Code/Pi"},
}

func New(workspace, configPath string) *Manager {
	home, _ := os.UserHomeDir()
	installURL, installLauncher, installToken := discoverBMAInstall(home)
	bmaURL := strings.TrimSpace(os.Getenv("GFA_BMA_URL"))
	if bmaURL == "" {
		bmaURL = installURL
	}
	if bmaURL == "" {
		bmaURL = "http://127.0.0.1:10010"
	}
	bmaPath := strings.TrimSpace(os.Getenv("GFA_BMA_PATH"))
	if bmaPath == "" {
		bmaPath = installLauncher
	}
	if bmaPath == "" {
		bmaPath = defaultBMAPath(home)
	}
	bmaToken := strings.TrimSpace(os.Getenv("GFA_BMA_TOKEN"))
	if bmaToken == "" {
		bmaToken = installToken
	}
	return &Manager{
		Workspace: workspace, ConfigPath: configPath, BMAURL: bmaURL,
		BMAPath: bmaPath, BMAToken: bmaToken, BMALaunch: launchDetachedProcess,
		HTTP: &http.Client{Timeout: 120 * time.Second}, LookPath: lookCLIPath, ProbeCLI: probeCLI,
		Processes: systemProcesses, FindDesktop: findDesktopExecutable, OpenDesktop: openDesktop, OpenCLI: openCLI,
		Magpie: magpie.New(home),
	}
}

// defaultBMAPath 猜测本机 BMA 可执行文件的位置（可用 GFA_BMA_PATH 覆盖）。
func defaultBMAPath(home string) string {
	candidates := []string{
		`D:\WebApp\bma\bin\bma-server.exe`,
		filepath.Join(home, "WebApp", "bma", "bin", "bma-server.exe"),
		filepath.Join(home, "bma", "bin", "bma-server.exe"),
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return candidates[0]
}

// discoverBMAInstall 查找桌面版安装目录，读取 .env 的端口与 Token。
// 桌面版布局：<root>\app\launch.ps1 + <root>\.env。
func discoverBMAInstall(home string) (baseURL, launcher, token string) {
	roots := []string{strings.TrimSpace(os.Getenv("GFA_BMA_HOME"))}
	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		roots = append(roots, filepath.Join(local, "Programs", "BlockMemoryAgent"))
	}
	roots = append(roots,
		`D:\WebApp\BMA-Desktop`,
		`D:\WebApp\bma`,
		filepath.Join(home, "WebApp", "bma"),
		filepath.Join(home, "bma"),
	)
	for _, root := range roots {
		if root == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		envPath := filepath.Join(root, ".env")
		baseURL = normalizeBMAAddr(readEnvValue(envPath, "HTTP_ADDR"))
		token = strings.TrimSpace(readEnvValue(envPath, "BMA_API_TOKEN"))
		for _, candidate := range []string{
			filepath.Join(root, "app", "launch.ps1"),
			filepath.Join(root, "BMA-Desktop.exe"),
			filepath.Join(root, "bin", "bma-server.exe"),
		} {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				launcher = candidate
				break
			}
		}
		if launcher != "" || baseURL != "" {
			return baseURL, launcher, token
		}
	}
	return "", "", ""
}

func readEnvValue(path, key string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(name) == key {
			return strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	return ""
}

func normalizeBMAAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		addr = "http://" + addr
	}
	return strings.TrimRight(addr, "/")
}

func (m *Manager) endpoints() ([]Endpoint, error) {
	if m.ConfigPath == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(m.ConfigPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file endpointFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("解析 Agent 配置：%w", err)
	}
	return file.A2A, nil
}

func (m *Manager) RegisterA2A(endpoint Endpoint) (Agent, error) {
	endpoint.ID = strings.TrimSpace(endpoint.ID)
	endpoint.Name = strings.TrimSpace(endpoint.Name)
	endpoint.URL = strings.TrimRight(strings.TrimSpace(endpoint.URL), "/")
	if endpoint.URL == "" || (!strings.HasPrefix(endpoint.URL, "http://") && !strings.HasPrefix(endpoint.URL, "https://")) {
		return Agent{}, errors.New("A2A URL 必须是 http 或 https 地址")
	}
	if endpoint.ID == "" {
		endpoint.ID = "a2a-" + fmt.Sprintf("%x", time.Now().UnixNano())
	}
	if endpoint.Name == "" {
		endpoint.Name = endpoint.ID
	}
	items, err := m.endpoints()
	if err != nil {
		return Agent{}, err
	}
	replaced := false
	for i := range items {
		if items[i].ID == endpoint.ID {
			items[i], replaced = endpoint, true
			break
		}
	}
	if !replaced {
		items = append(items, endpoint)
	}
	raw, _ := json.MarshalIndent(endpointFile{A2A: items}, "", "  ")
	if err := os.MkdirAll(filepath.Dir(m.ConfigPath), 0o700); err != nil {
		return Agent{}, err
	}
	tmp := m.ConfigPath + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return Agent{}, err
	}
	if err := os.Rename(tmp, m.ConfigPath); err != nil {
		return Agent{}, err
	}
	m.InvalidateCache()
	return m.discoverA2A(context.Background(), endpoint), nil
}

// Scan 返回缓存的 Agent 列表；首次或缓存失效时才真正扫描。
func (m *Manager) Scan(ctx context.Context) []Agent {
	m.cacheMu.RLock()
	if m.cacheReady {
		out := append([]Agent(nil), m.cachedAgents...)
		m.cacheMu.RUnlock()
		return out
	}
	m.cacheMu.RUnlock()
	return m.Refresh(ctx)
}

// Refresh 强制重新扫描并替换缓存。只有显式“重新扫描”或目标不存在时调用。
func (m *Manager) Refresh(ctx context.Context) []Agent {
	m.scanMu.Lock()
	defer m.scanMu.Unlock()
	agents := m.scan(ctx)
	m.cacheMu.Lock()
	m.cachedAgents = agents
	m.cacheReady = true
	m.cacheMu.Unlock()
	return append([]Agent(nil), agents...)
}

func (m *Manager) InvalidateCache() {
	m.cacheMu.Lock()
	m.cacheReady = false
	m.cachedAgents = nil
	m.cacheMu.Unlock()
}

func (m *Manager) scan(ctx context.Context) []Agent {
	processes, processErr := m.Processes(ctx)
	endpoints, endpointErr := m.endpoints()
	agents := make([]Agent, 0, len(catalog)+len(endpoints))
	for _, entry := range catalog {
		agent := Agent{ID: entry.id, Name: entry.name, Kind: entry.kind, Description: entry.description, Capabilities: []string{"scan"}}
		cliConflict := false
		cliProbeError := ""
		cliVersion := ""
		if entry.command != "" {
			if path, err := m.LookPath(entry.command); err == nil {
				if entry.kind != "cli" || usableCLIPath(entry, path, processes) {
					agent.Installed = true
					if entry.kind == "cli" && m.ProbeCLI != nil {
						version, probeErr := m.ProbeCLI(ctx, path, m.Workspace)
						if probeErr != nil {
							cliProbeError = probeErr.Error()
						} else {
							agent.Executable, cliVersion = path, version
						}
					} else {
						agent.Executable = path
					}
				} else {
					cliConflict = true
				}
			}
		}
		for _, process := range processes {
			if !matchesProcess(process.Name, entry.processNames) {
				continue
			}
			agent.Running, agent.Installed = true, true
			if process.Path != "" {
				agent.Executable = process.Path
			}
			break
		}
		if entry.kind == "desktop" && agent.Executable == "" {
			if path := firstExistingPath(entry.paths); path != "" {
				agent.Installed, agent.Executable = true, path
			} else if m.FindDesktop != nil {
				if path := m.FindDesktop(ctx, entry); path != "" {
					agent.Installed, agent.Executable = true, path
				}
			}
		}
		switch entry.kind {
		case "cli":
			if cliProbeError != "" {
				agent.Executable = ""
				agent.Detail = "CLI 文件已找到，但命令执行探测失败：" + cliProbeError
			} else if agent.Executable != "" {
				agent.Capabilities = append(agent.Capabilities, "open", "delegate")
				agent.Detail = "命令执行探测通过"
				if cliVersion != "" {
					agent.Detail += "（" + strings.Split(cliVersion, "\n")[0] + "）"
				}
				agent.Detail += "；可启动终端或分派任务"
			} else if cliConflict {
				agent.Detail = "检测到同名桌面软件，但未发现独立 CLI 命令"
			} else {
				agent.Detail = "PATH 与 npm/pnpm 目录均未发现命令入口"
			}
		case "desktop":
			if agent.Executable != "" {
				agent.Capabilities = append(agent.Capabilities, "open")
			}
			if agent.Running {
				agent.Capabilities = append(agent.Capabilities, "desktop_delegate")
				agent.Detail = "桌面已运行，可唤起或分派任务"
			} else if agent.Installed {
				agent.Detail = "已安装，可打开桌面版后分派任务"
			} else {
				agent.Detail = "未发现桌面入口"
			}
		case "bma":
			if fileExists(filepath.Join(m.Workspace, ".bma", "PROJECT.md")) {
				agent.Installed = true
			}
			agent.Capabilities = append(agent.Capabilities, "project")
			agent.Detail = "已识别 BMA 项目；正在检查原生 API"
			agent = m.discoverBMA(ctx, agent)
			// BMA 是本机专属 Agent：默认派发优先级最高。
			agent.Weight = 100
		case "gateway":
			if m.Magpie != nil {
				status := m.Magpie.Status(ctx)
				if status.Available {
					agent.Installed, agent.Running = true, true
					agent.Capabilities = append(agent.Capabilities, "providers", "quota", "models", "configure_agent")
					agent.Detail = "Magpie 网关 " + status.BaseURL + "（" + status.Version + "），可统一选择模型并写入各 Agent"
				} else if status.CLI != "" {
					agent.Installed = true
					agent.Detail = "Magpie 已安装，但网关未运行；启动 Magpie 后可用"
				} else {
					agent.Detail = "未找到 Magpie 网关或命令行入口"
				}
			}
		}
		agents = append(agents, agent)
	}
	for _, endpoint := range endpoints {
		agents = append(agents, m.discoverA2A(ctx, endpoint))
	}
	if processErr != nil && len(agents) > 0 {
		agents[0].Detail = "进程扫描受限：" + processErr.Error()
	}
	if endpointErr != nil {
		agents = append(agents, Agent{ID: "config-error", Name: "Agent 配置", Kind: "error", Description: endpointErr.Error()})
	}
	m.attachSharedTools(&agents)
	sort.SliceStable(agents, func(i, j int) bool {
		if agents[i].Running != agents[j].Running {
			return agents[i].Running
		}
		if agents[i].Installed != agents[j].Installed {
			return agents[i].Installed
		}
		return agents[i].Name < agents[j].Name
	})
	return agents
}

func matchesProcess(name string, candidates []string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, candidate := range candidates {
		if name == strings.ToLower(candidate) {
			return true
		}
	}
	return false
}

func fileExists(path string) bool { info, err := os.Stat(path); return err == nil && !info.IsDir() }

func (m *Manager) Delegate(ctx context.Context, agentID, task string) (Invocation, error) {
	return m.DelegateAt(ctx, agentID, task, "")
}

// DelegateAuto 在调用方没有指定 agent_id 时，按权重挑选可派发的 Agent。
// BMA 权重最高；同权重时按扫描顺序（稳定），并跳过不可派发的目标。
func (m *Manager) DelegateAuto(ctx context.Context, task, workDir string) (Invocation, error) {
	return m.DelegateAutoWithShare(ctx, task, workDir, agentshare.Selection{})
}

// DelegateAutoWithShare 在自动选目标时保留显式选择的共享资源。
func (m *Manager) DelegateAutoWithShare(ctx context.Context, task, workDir string, selection agentshare.Selection) (Invocation, error) {
	pick := func(agents []Agent) (Agent, bool) {
		best := Agent{}
		found := false
		for _, candidate := range agents {
			if !candidate.Running {
				continue
			}
			if !hasCapability(candidate, "delegate") && candidate.Kind != "bma" {
				continue
			}
			// 显式要求未指定：按权重挑最大的。
			if !found || candidate.Weight > best.Weight {
				best, found = candidate, true
			}
		}
		return best, found
	}
	best, found := pick(m.Scan(ctx))
	if !found {
		best, found = pick(m.Refresh(ctx))
	}
	if !found {
		return Invocation{}, fmt.Errorf("没有可派发的 Agent（请先确认 BMA 等目标已安装并在运行）")
	}
	return m.DelegateAtWithShare(ctx, best.ID, task, workDir, selection)
}

func hasCapability(a Agent, name string) bool {
	for _, capability := range a.Capabilities {
		if capability == name {
			return true
		}
	}
	return false
}

func (m *Manager) resolveWorkDir(requested string) (string, error) {
	workDir := strings.TrimSpace(requested)
	if workDir == "" {
		workDir = m.Workspace
	}
	absolute, err := filepath.Abs(workDir)
	if err != nil {
		return "", fmt.Errorf("工作目录无效：%w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return "", fmt.Errorf("工作目录不可访问：%w", err)
	}
	if !info.IsDir() {
		return "", errors.New("工作目录必须是文件夹，不能是文件")
	}
	return absolute, nil
}

func taskWithWorkDir(task, workDir string) string {
	return "工作目录：" + workDir + "\n请在这个目录内完成工作；如需修改其他位置，先说明。\n\n" + task
}

func (m *Manager) DelegateAt(ctx context.Context, agentID, task, requestedWorkDir string) (Invocation, error) {
	return m.DelegateAtWithShare(ctx, agentID, task, requestedWorkDir, agentshare.Selection{})
}

// DelegateAtWithShare 允许调用方显式选择共享 Skill/MCP。
// 未显式选择时，只对 Pi/Claude Code 自动挑选与任务相关的 Skill；MCP 必须显式指定。
func (m *Manager) DelegateAtWithShare(ctx context.Context, agentID, task, requestedWorkDir string, selection agentshare.Selection) (Invocation, error) {
	return m.DelegateAtWithSession(ctx, agentID, task, requestedWorkDir, "", selection)
}

// DelegateAtWithSession 在 DelegateAtWithShare 基础上指定外部 Agent 原生会话。
// CLI Agent 会补 --session-id/--resume；桌面 Agent 会把会话上下文写进任务并
// 尽量使用会话所属项目作为工作目录。
func (m *Manager) DelegateAtWithSession(ctx context.Context, agentID, task, requestedWorkDir, sessionID string, selection agentshare.Selection) (Invocation, error) {
	return m.DelegateAtWithSessionModel(ctx, agentID, task, requestedWorkDir, sessionID, "", selection)
}

// DelegateAtWithSessionModel 在指定外部 Agent 会话的基础上，再指定本次使用的模型。
// 模型只对支持 --model/-m 的 CLI 生效；桌面 Agent 仍使用自己配置里的模型。
func (m *Manager) DelegateAtWithSessionModel(ctx context.Context, agentID, task, requestedWorkDir, sessionID, model string, selection agentshare.Selection) (Invocation, error) {
	return m.DelegateAtWithOptions(ctx, agentID, task, requestedWorkDir, sessionID, ModelOptions{Model: model}, selection)
}

// DelegateAtWithOptions 在指定会话的基础上，把统一模型/思考强度/上下文
// 作为本次派发参数；只在 Agent 明确支持时生效，不修改其全局配置。
func (m *Manager) DelegateAtWithOptions(ctx context.Context, agentID, task, requestedWorkDir, sessionID string, opts ModelOptions, selection agentshare.Selection) (Invocation, error) {
	task = strings.TrimSpace(task)
	if task == "" {
		return Invocation{}, errors.New("任务不能为空")
	}
	if len(task) > 12000 {
		return Invocation{}, errors.New("任务不能超过 12000 字符")
	}
	sessionID = strings.TrimSpace(sessionID)
	var session *agentsessions.Session
	if sessionID != "" && m.Sessions != nil {
		if found, findErr := m.Sessions.Get(ctx, "", agentID, sessionID); findErr == nil {
			session = found
			if strings.TrimSpace(agentID) == "" {
				agentID = found.AgentID
			}
			if strings.TrimSpace(requestedWorkDir) == "" {
				requestedWorkDir = agentsessions.WorkspaceOf(found)
			}
		}
	}
	if session != nil && session.Kind == "desktop" {
		task = desktopSessionTask(task, session)
	}
	workDir, err := m.resolveWorkDir(requestedWorkDir)
	if err != nil {
		return Invocation{}, err
	}
	selection, err = m.resolveShare(agentID, task, selection)
	if err != nil {
		return Invocation{}, err
	}
	opts = m.modelOptions(agentID, opts)
	endpoints, err := m.endpoints()
	if err != nil {
		return Invocation{}, err
	}
	for _, endpoint := range endpoints {
		if endpoint.ID != agentID {
			continue
		}
		agent := m.discoverA2A(ctx, endpoint)
		if !agent.Running {
			return Invocation{}, fmt.Errorf("%s 的 A2A 服务不可用：%s", agent.Name, agent.Detail)
		}
		return m.invokeA2A(ctx, agent, taskWithWorkDir(m.taskWithShare(task, selection), workDir))
	}
	// BMA 是已保存的原生端点：直接调用，不再为一次分派重扫全部 Agent。
	if agentID == "bma" {
		base := strings.TrimRight(strings.TrimSpace(m.BMAURL), "/")
		if base == "" {
			return Invocation{}, errors.New("未配置 BMA 地址")
		}
		agent := Agent{
			ID: "bma", Name: "BMA", Kind: "bma", Installed: true,
			Endpoint: base + "/api", Capabilities: []string{"delegate"},
		}
		inv, err := m.invokeBMA(ctx, agent, m.taskWithShare(task, selection), workDir)
		if err != nil {
			return inv, err
		}
		// BMA 的计划确认是执行前的流程门；GFA 已获得用户的分派授权，
		// 这里自动批准计划并继续等待，避免任务停在 BMA 界面等一次点击。
		return m.autoApproveBMAPlan(ctx, inv)
	}
	invoke := func(agents []Agent) (Invocation, error, bool) {
		for _, agent := range agents {
			if agent.ID != agentID {
				continue
			}
			if agent.Kind == "a2a" {
				inv, err := m.invokeA2A(ctx, agent, taskWithWorkDir(m.taskWithShare(task, selection), workDir))
				return inv, err, true
			}
			for _, entry := range catalog {
				if entry.id != agentID {
					continue
				}
				if entry.kind == "cli" && agent.Executable != "" {
					inv, err := m.invokeCLIWithOptions(ctx, agent, entry, task, workDir, sessionID, opts, selection)
					return inv, err, true
				}
				if entry.kind == "desktop" && agent.Running {
					inv, err := m.invokeDesktop(ctx, agent, taskWithWorkDir(m.taskWithShare(task, selection), workDir))
					return inv, err, true
				}
			}
			return Invocation{}, fmt.Errorf("%s 当前没有可用的任务调用通道", agent.Name), true
		}
		return Invocation{}, nil, false
	}
	if inv, err, found := invoke(m.Scan(ctx)); found {
		return inv, err
	}
	// 缓存里没有这个 Agent：可能是刚安装的，刷新一次后再找。
	if inv, err, found := invoke(m.Refresh(ctx)); found {
		return inv, err
	}
	return Invocation{}, errors.New("未找到该 Agent")
}

func (m *Manager) Open(ctx context.Context, agentID string) (Invocation, error) {
	open := func(agents []Agent) (Invocation, error, bool) {
		for _, agent := range agents {
			if agent.ID != agentID || agent.Executable == "" {
				continue
			}
			switch agent.Kind {
			case "desktop":
				if m.OpenDesktop == nil {
					return Invocation{}, errors.New("当前系统不支持桌面启动"), true
				}
				inv, err := m.OpenDesktop(ctx, agent)
				return inv, err, true
			case "cli":
				if m.OpenCLI == nil {
					return Invocation{}, errors.New("当前系统不支持 CLI 终端启动"), true
				}
				workDir, err := m.resolveWorkDir("")
				if err != nil {
					return Invocation{}, err, true
				}
				inv, err := m.OpenCLI(ctx, agent, workDir)
				return inv, err, true
			}
		}
		return Invocation{}, nil, false
	}
	if inv, err, found := open(m.Scan(ctx)); found {
		return inv, err
	}
	if inv, err, found := open(m.Refresh(ctx)); found {
		return inv, err
	}
	return Invocation{}, errors.New("未找到可启动的 Agent；请确认桌面软件或独立 CLI 已安装")
}

// OpenSession 打开/唤起目标 Agent 的已有会话。
// CLI 会直接带上 resume 参数进入；桌面 Agent 只能先唤起窗口，并告知会话标题。
func (m *Manager) OpenSession(ctx context.Context, agentID, sessionID string) (Invocation, error) {
	if m.Sessions == nil {
		return Invocation{}, errors.New("会话索引未启用")
	}
	session, err := m.Sessions.Get(ctx, "", agentID, sessionID)
	if err != nil {
		return Invocation{}, err
	}
	if strings.TrimSpace(agentID) == "" {
		agentID = session.AgentID
	}
	if !agentsessions.Available(session) {
		return Invocation{}, errors.New("会话文件已不存在，只有本地记忆")
	}
	find := func(agents []Agent) (Agent, bool) {
		for _, agent := range agents {
			if agent.ID == agentID {
				return agent, true
			}
		}
		return Agent{}, false
	}
	agent, ok := find(m.Scan(ctx))
	if !ok || agent.Executable == "" {
		agent, ok = find(m.Refresh(ctx))
	}
	if !ok || agent.Executable == "" {
		return Invocation{}, errors.New("未找到该 Agent 的可执行入口")
	}
	workDir := agentsessions.WorkspaceOf(session)
	if workDir == "" {
		workDir, _ = m.resolveWorkDir("")
	}
	if session.Kind == agentsessions.KindCLI {
		args := agentsessions.ResumeArgs(session.AgentID, session.SessionID)
		if len(args) == 0 {
			return Invocation{}, errors.New("该 CLI 不支持按会话 ID 恢复")
		}
		inv, err := openCLIWithArgs(ctx, agent, workDir, args)
		if err != nil {
			return inv, err
		}
		inv.SessionID = session.SessionID
		inv.Output = "已在项目目录进入 " + session.AgentName + " 会话「" + session.Title + "」"
		return inv, nil
	}
	if m.OpenDesktop == nil {
		return Invocation{}, errors.New("当前系统不支持桌面启动")
	}
	inv, err := m.OpenDesktop(ctx, agent)
	if err != nil {
		return inv, err
	}
	inv.SessionID = session.SessionID
	inv.Output = "已唤起 " + session.AgentName + "；会话「" + session.Title + "」需要在该应用中切换"
	return inv, nil
}

func cliCommandArgs(entry catalogEntry, task string) []string {
	return append(append([]string(nil), entry.args...), task)
}

func parseCLIOutput(agent Agent, raw string, format string) Invocation {
	result := Invocation{AgentID: agent.ID, Kind: agent.Kind, Output: strings.TrimSpace(raw), State: "completed"}
	if format == "json" && agent.ID == "claude-code" {
		var payload struct {
			Result    string `json:"result"`
			SessionID string `json:"session_id"`
			IsError   bool   `json:"is_error"`
		}
		if err := json.Unmarshal([]byte(raw), &payload); err == nil {
			result.Output = strings.TrimSpace(payload.Result)
			result.TaskID = payload.SessionID
			result.SessionID = payload.SessionID
			if payload.IsError {
				result.State = "error"
			}
		}
	}
	if len(result.Output) > 50000 {
		result.Output = result.Output[:50000] + "…"
	}
	return result
}

func desktopSessionTask(task string, session *agentsessions.Session) string {
	if session == nil {
		return task
	}
	context := "继续 " + session.AgentName + " 会话「" + session.Title + "」"
	if session.SessionID != "" {
		context += "（session_id: " + session.SessionID + "）"
	}
	if session.Workspace != "" {
		context += "，项目：" + session.Workspace
	}
	return context + "。如果当前窗口不在这个会话，请先切换到该会话，再执行下面的任务。" + "\n\n" + task
}

func (m *Manager) invokeCLI(ctx context.Context, agent Agent, entry catalogEntry, task, workDir string) (Invocation, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	output, err := executeCLI(ctx, agent.Executable, cliCommandArgs(entry, task), workDir)
	raw := strings.TrimSpace(string(output))
	if err != nil {
		return Invocation{}, fmt.Errorf("%s 命令执行失败：%w：%s", agent.Name, err, truncateText(raw, 5000))
	}
	result := parseCLIOutput(agent, raw, entry.output)
	if result.State == "error" {
		return Invocation{}, fmt.Errorf("%s 返回错误：%s", agent.Name, result.Output)
	}
	return result, nil
}

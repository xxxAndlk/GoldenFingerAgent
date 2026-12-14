// Package agentsessions 读取并记住其它 Agent 的原生会话。
//
// 桌面 Agent（OhMyGame）和 CLI Agent（Pi / Claude Code）都把对话存在各自的
// JSONL 文件里。这里只做只读解析：列表阶段读文件头，正文阶段读文件尾，
// 不复制完整对话，也不修改目标 Agent 的存储。
package agentsessions

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	AgentPi        = "pi"
	AgentClaude    = "claude-code"
	AgentCodex     = "codex"
	AgentOhMyGame  = "ohmygame"
	KindCLI        = "cli"
	KindDesktop    = "desktop"
	defaultMaxRead = 50
)

type Session struct {
	ID            string    `json:"id"`
	AgentID       string    `json:"agent_id"`
	AgentName     string    `json:"agent_name"`
	Kind          string    `json:"kind"`
	SessionID     string    `json:"session_id"`
	FilePath      string    `json:"file_path,omitempty"`
	Workspace     string    `json:"workspace,omitempty"`
	Title         string    `json:"title"`
	Preview       string    `json:"preview,omitempty"`
	ResumeArgs    []string  `json:"resume_args,omitempty"`
	ResumeCommand string    `json:"resume_command,omitempty"`
	Messages      int       `json:"-"` // 不做全文件统计，避免把头部采样数误当总数
	LastActiveAt  time.Time `json:"last_active_at"`
	Available     bool      `json:"available"`
	// Worker 只表示该会话已被金手指登记为 WorkTask（或由金手指创建）。
	// Agent 自己的历史会话即使被扫描到，也只是候选，不是 Worker。
	Worker bool `json:"worker"`
}

type Message struct {
	Role      string    `json:"role"`
	Text      string    `json:"text"`
	Timestamp time.Time `json:"timestamp,omitempty"`
}

type Discoverer struct {
	Home    string
	AppData string
}

func NewDiscoverer(home, appData string) *Discoverer {
	return &Discoverer{Home: home, AppData: appData}
}

type root struct {
	path, agentID, kind, source string
}

func (d *Discoverer) roots() []root {
	home := strings.TrimSpace(d.Home)
	appData := strings.TrimSpace(d.AppData)
	var out []root
	if home != "" {
		out = append(out,
			root{filepath.Join(home, ".pi", "agent", "sessions"), AgentPi, KindCLI, "Pi"},
			root{filepath.Join(home, ".claude", "projects"), AgentClaude, KindCLI, "Claude Code"},
			root{filepath.Join(home, ".codex", "sessions"), AgentCodex, KindCLI, "Codex"},
		)
	}
	if appData != "" {
		out = append(out, root{filepath.Join(appData, "ohmygame", "data", "projects"), AgentOhMyGame, KindDesktop, "OhMyGame"})
	}
	return out
}

// Discover 扫描已知 Agent 目录；workspace 非空时只返回该项目的会话。
func (d *Discoverer) Discover(agentID, workspace string) ([]Session, error) {
	want := strings.TrimSpace(agentID)
	byID := map[string]Session{}
	var firstErr error
	for _, item := range d.roots() {
		if want != "" && item.agentID != want {
			continue
		}
		info, err := os.Stat(item.path)
		if err != nil || !info.IsDir() {
			continue
		}
		root := item
		err = filepath.WalkDir(root.path, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				if firstErr == nil {
					firstErr = walkErr
				}
				return nil
			}
			if entry.IsDir() {
				name := strings.ToLower(entry.Name())
				if name == "node_modules" || name == ".git" || name == "cache" || name == "request-image-previews" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
				return nil
			}
			session, err := parseSessionHead(path, root.agentID, root.kind, root.source, workspace)
			if err != nil || session == nil {
				return nil
			}
			if workspace != "" && !samePath(session.Workspace, workspace) {
				return nil
			}
			if existing, ok := byID[session.ID]; !ok || session.LastActiveAt.After(existing.LastActiveAt) {
				byID[session.ID] = *session
			}
			return nil
		})
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	out := make([]Session, 0, len(byID))
	for _, item := range byID {
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].LastActiveAt.Equal(out[j].LastActiveAt) {
			return out[i].LastActiveAt.After(out[j].LastActiveAt)
		}
		return out[i].Title > out[j].Title
	})
	return out, firstErr
}

func samePath(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

type headMeta struct {
	SessionID  string
	Workspace  string
	Title      string
	FirstUser  string
	Messages   int
	OccurredAt time.Time
}

func parseSessionHead(path, agentID, kind, source, projectWorkspace string) (*Session, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	meta := headMeta{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for line := 0; line < 400 && scanner.Scan(); line++ {
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}
		switch agentID {
		case AgentPi, AgentOhMyGame:
			parsePiHead(raw, &meta)
		case AgentClaude:
			parseClaudeHead(raw, &meta)
		case AgentCodex:
			parseGenericHead(raw, &meta)
		}
	}
	// 扫描器遇到超长 system prompt 会停止；已经拿到的头部元数据仍然有效。
	if meta.SessionID == "" {
		meta.SessionID = sessionIDFromFilename(path)
	}
	if meta.SessionID == "" {
		return nil, errors.New("session id not found")
	}
	if meta.Workspace == "" {
		meta.Workspace = projectWorkspace
	}
	if meta.Title == "" {
		meta.Title = firstLine(meta.FirstUser, 80)
	}
	if meta.Title == "" {
		meta.Title = filepath.Base(meta.Workspace)
	}
	if meta.Title == "" || meta.Title == "." {
		meta.Title = "未命名会话"
	}
	stat, _ := file.Stat()
	lastActive := meta.OccurredAt
	if stat != nil && stat.ModTime().After(lastActive) {
		lastActive = stat.ModTime()
	}
	if lastActive.IsZero() {
		lastActive = time.Now()
	}
	return &Session{
		ID: agentID + ":" + meta.SessionID, AgentID: agentID, AgentName: source, Kind: kind,
		SessionID: meta.SessionID, FilePath: path, Workspace: meta.Workspace,
		Title: truncate(meta.Title, 120), Preview: truncate(meta.FirstUser, 400),
		ResumeArgs: ResumeArgs(agentID, meta.SessionID), ResumeCommand: ResumeCommand(agentID, meta.SessionID),
		Messages: 0, LastActiveAt: lastActive, Available: true,
	}, nil
}

func parsePiHead(raw string, meta *headMeta) {
	var line struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		Timestamp string `json:"timestamp"`
		Cwd       string `json:"cwd"`
		Name      string `json:"name"`
		Message   struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		CustomType string `json:"customType"`
		Data       struct {
			Prompt string `json:"prompt"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(raw), &line) != nil {
		return
	}
	if line.Type == "session" {
		if line.ID != "" {
			meta.SessionID = line.ID
		}
		if line.Cwd != "" {
			meta.Workspace = line.Cwd
		}
		if at, err := time.Parse(time.RFC3339Nano, line.Timestamp); err == nil {
			meta.OccurredAt = at
		}
	}
	if line.Type == "session_info" && line.Name != "" {
		meta.Title = line.Name
	}
	if line.Type == "custom" && line.CustomType == "ohmygame-user-prompt" && line.Data.Prompt != "" && meta.FirstUser == "" {
		meta.FirstUser = line.Data.Prompt
	}
	if line.Type == "message" {
		role := strings.ToLower(line.Message.Role)
		if role == "user" || role == "assistant" {
			meta.Messages++
		}
		if role == "user" && meta.FirstUser == "" {
			meta.FirstUser = contentText(line.Message.Content)
		}
	}
}

func parseClaudeHead(raw string, meta *headMeta) {
	var line struct {
		Type      string `json:"type"`
		SessionID string `json:"sessionId"`
		Cwd       string `json:"cwd"`
		Summary   string `json:"summary"`
		Timestamp string `json:"timestamp"`
		Message   struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(raw), &line) != nil {
		return
	}
	if line.SessionID != "" {
		meta.SessionID = line.SessionID
	}
	if line.Cwd != "" {
		meta.Workspace = line.Cwd
	}
	if line.Summary != "" && meta.Title == "" {
		meta.Title = line.Summary
	}
	if at, err := time.Parse(time.RFC3339Nano, line.Timestamp); err == nil && meta.OccurredAt.IsZero() {
		meta.OccurredAt = at
	}
	role := strings.ToLower(line.Message.Role)
	if role == "" {
		role = strings.ToLower(line.Type)
	}
	if role == "user" || role == "assistant" {
		meta.Messages++
	}
	if role == "user" && meta.FirstUser == "" {
		meta.FirstUser = contentText(line.Message.Content)
	}
}

func parseGenericHead(raw string, meta *headMeta) {
	var line struct {
		SessionID string `json:"session_id"`
		ThreadID  string `json:"thread_id"`
		ID        string `json:"id"`
		Cwd       string `json:"cwd"`
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal([]byte(raw), &line) != nil {
		return
	}
	if meta.SessionID == "" {
		meta.SessionID = line.SessionID
		if meta.SessionID == "" {
			meta.SessionID = line.ThreadID
		}
	}
	if meta.Workspace == "" {
		meta.Workspace = line.Cwd
	}
	if at, err := time.Parse(time.RFC3339Nano, line.Timestamp); err == nil && meta.OccurredAt.IsZero() {
		meta.OccurredAt = at
	}
}

func sessionIDFromFilename(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if index := strings.LastIndex(base, "_"); index >= 0 {
		base = base[index+1:]
	}
	return strings.TrimSpace(base)
}

// ReadMessages 只读文件尾，避免 OhMyGame 的百 MB 级会话被整文件加载。
func ReadMessages(path, agentID string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > defaultMaxRead {
		limit = defaultMaxRead
	}
	stat, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	size := stat.Size()
	var lastErr error
	for _, window := range []int64{4 << 20, 12 << 20, 32 << 20, 64 << 20} {
		messages, err := readTailMessages(path, agentID, limit, size, window)
		if err != nil {
			lastErr = err
			continue
		}
		if len(messages) >= limit || window >= size {
			return messages, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return []Message{}, nil
}

func readTailMessages(path, agentID string, limit int, size, window int64) ([]Message, error) {
	start := int64(0)
	if size > window {
		start = size - window
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, size-start))
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(raw), "\n")
	if start > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	var out []Message
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		message, ok := parseMessageLine(line, agentID)
		if !ok || strings.TrimSpace(message.Text) == "" {
			continue
		}
		out = append(out, message)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func parseMessageLine(raw, agentID string) (Message, bool) {
	switch agentID {
	case AgentPi, AgentOhMyGame:
		var line struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Message   struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(raw), &line) != nil || line.Type != "message" {
			return Message{}, false
		}
		role := strings.ToLower(line.Message.Role)
		if role != "user" && role != "assistant" {
			return Message{}, false
		}
		text := contentText(line.Message.Content)
		if strings.TrimSpace(text) == "" {
			return Message{}, false
		}
		at, _ := time.Parse(time.RFC3339Nano, line.Timestamp)
		return Message{Role: role, Text: truncate(text, 4000), Timestamp: at}, true
	case AgentClaude:
		var line struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Message   struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(raw), &line) != nil {
			return Message{}, false
		}
		role := strings.ToLower(line.Message.Role)
		if role == "" {
			role = strings.ToLower(line.Type)
		}
		if role != "user" && role != "assistant" {
			return Message{}, false
		}
		text := contentText(line.Message.Content)
		if strings.TrimSpace(text) == "" {
			return Message{}, false
		}
		at, _ := time.Parse(time.RFC3339Nano, line.Timestamp)
		return Message{Role: role, Text: truncate(text, 4000), Timestamp: at}, true
	default:
		var line struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			Timestamp string          `json:"timestamp"`
		}
		if json.Unmarshal([]byte(raw), &line) != nil {
			return Message{}, false
		}
		role := strings.ToLower(line.Role)
		if role != "user" && role != "assistant" {
			return Message{}, false
		}
		text := contentText(line.Content)
		at, _ := time.Parse(time.RFC3339Nano, line.Timestamp)
		return Message{Role: role, Text: truncate(text, 4000), Timestamp: at}, strings.TrimSpace(text) != ""
	}
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return collectText(value, 0)
}

func collectText(value any, depth int) string {
	if depth > 6 || value == nil {
		return ""
	}
	switch item := value.(type) {
	case string:
		return item
	case []any:
		var parts []string
		for _, child := range item {
			if text := collectText(child, depth+1); strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		if kind, _ := item["type"].(string); kind == "thinking" || kind == "toolCall" || kind == "toolResult" {
			return ""
		}
		if text, _ := item["text"].(string); text != "" {
			return text
		}
		if text, _ := item["content"].(string); text != "" {
			return text
		}
		if content, ok := item["content"]; ok {
			return collectText(content, depth+1)
		}
	}
	return ""
}

func ResumeArgs(agentID, sessionID string) []string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	switch agentID {
	case AgentPi:
		return []string{"--session-id", sessionID}
	case AgentClaude:
		return []string{"--resume", sessionID}
	default:
		return nil
	}
}

func NewSessionArgs(agentID, sessionID string) []string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	switch agentID {
	case AgentPi, AgentClaude:
		return []string{"--session-id", sessionID}
	default:
		return nil
	}
}

func SupportsSession(agentID string) bool {
	return agentID == AgentPi || agentID == AgentClaude
}

func ResumeCommand(agentID, sessionID string) string {
	if !SupportsSession(agentID) || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	command := "pi"
	if agentID == AgentClaude {
		command = "claude"
	}
	return command + " " + strings.Join(ResumeArgs(agentID, sessionID), " ")
}

func truncate(text string, max int) string {
	text = strings.TrimSpace(text)
	if max <= 0 || utf8.RuneCountInString(text) <= max {
		return text
	}
	runes := []rune(text)
	return string(runes[:max]) + "…"
}

func firstLine(text string, max int) string {
	text = strings.TrimSpace(text)
	if index := strings.IndexAny(text, "\r\n"); index >= 0 {
		text = text[:index]
	}
	return truncate(text, max)
}

func Available(session *Session) bool {
	if session == nil {
		return false
	}
	return session.FilePath != "" && fileExists(session.FilePath)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func (s *Session) Validate() error {
	if s == nil || strings.TrimSpace(s.AgentID) == "" || strings.TrimSpace(s.SessionID) == "" {
		return fmt.Errorf("session: agent_id/session_id required")
	}
	return nil
}

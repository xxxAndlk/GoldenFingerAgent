// Package magpie 读取并控制本机的 Magpie 模型网关。
//
// Magpie 把用户已有的订阅、API Key 和本地模型统一到一个本地网关：
//   - 网关默认监听 127.0.0.1:3425
//   - OpenAI 兼容入口 /v1，Anthropic 入口 /v1/messages
//   - 模型 ID 形如 provider/model
//
// 本包只读 Magpie 的配置和网关，不读取供应商密钥；只有用户明确确认时
// 才调用 magpie CLI 把某个 Agent 配置到选定模型。
package magpie

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultPort 是 Magpie 未在 settings.json 指定端口时的默认值。
	DefaultPort = 3425
	// DefaultKey 是本机网关使用的标识键；Magpie 本机接受任意键。
	DefaultKey = "magpie-goldenfinger"
)

// Model 是网关 /v1/models 返回的一个可用模型。
type Model struct {
	ID            string `json:"id"`
	OwnedBy       string `json:"owned_by"`
	DisplayName   string `json:"display_name"`
	ContextWindow int    `json:"context_window"`
	MaxOutput     int    `json:"max_output_tokens"`
	Reasoning     bool   `json:"reasoning"`
}

// Status 是网关与 CLI 的可用状态。
type Status struct {
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	BaseURL   string `json:"base_url"`
	CLI       string `json:"cli,omitempty"`
	Port      int    `json:"port"`
	Error     string `json:"error,omitempty"`
}

// Client 访问 Magpie 本地网关和 CLI。
type Client struct {
	BaseURL string
	Key     string
	CLI     string
	HTTP    *http.Client
	// Exec 仅用于测试注入；为空时执行真实 CLI。
	Exec func(ctx context.Context, executable string, args ...string) ([]byte, error)
}

// New 按当前用户配置创建客户端。
func New(home string) *Client {
	if strings.TrimSpace(home) == "" {
		home, _ = os.UserHomeDir()
	}
	port := configuredPort(home)
	base := strings.TrimSpace(os.Getenv("GFA_MAGPIE_URL"))
	if base == "" {
		base = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	base = strings.TrimRight(base, "/")
	key := strings.TrimSpace(os.Getenv("GFA_MAGPIE_KEY"))
	if key == "" {
		key = DefaultKey
	}
	return &Client{
		BaseURL: base, Key: key, CLI: findCLI(home),
		HTTP: &http.Client{Timeout: 8 * time.Second},
	}
}

func configuredPort(home string) int {
	root := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if root == "" {
		root = filepath.Join(home, ".config")
	}
	raw, err := os.ReadFile(filepath.Join(root, "magpie", "settings.json"))
	if err != nil {
		return DefaultPort
	}
	var payload struct {
		Port any `json:"port"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.Port == nil {
		return DefaultPort
	}
	switch value := payload.Port.(type) {
	case float64:
		if value >= 1 && value <= 65535 {
			return int(value)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && n >= 1 && n <= 65535 {
			return n
		}
	}
	return DefaultPort
}

func findCLI(home string) string {
	if path := strings.TrimSpace(os.Getenv("GFA_MAGPIE_CLI")); path != "" {
		return path
	}
	candidates := []string{
		`D:\app\Magpie\magpie-windows-amd64.exe`,
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Magpie", "magpie-windows-amd64.exe"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Magpie", "magpie-windows-amd64.exe"),
		filepath.Join(home, "AppData", "Local", "Programs", "Magpie", "magpie-windows-amd64.exe"),
	}
	for _, path := range candidates {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	if path, err := exec.LookPath("magpie"); err == nil {
		return path
	}
	return ""
}

// Status 探测网关；Magpie 未运行时返回 Available=false，而不是让上层把
// “未运行”误判成“没有配置模型”。
func (c *Client) Status(ctx context.Context) Status {
	status := Status{BaseURL: c.BaseURL, CLI: c.CLI, Port: portOf(c.BaseURL)}
	raw, err := c.get(ctx, "/api/hello")
	if err != nil {
		status.Error = err.Error()
		return status
	}
	var payload struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || !strings.EqualFold(payload.Name, "magpie") {
		status.Error = "该地址不是 Magpie 网关"
		return status
	}
	status.Available = true
	status.Version = payload.Version
	return status
}

func portOf(base string) int {
	index := strings.LastIndex(base, ":")
	if index < 0 {
		return 0
	}
	port, err := strconv.Atoi(strings.TrimRight(base[index+1:], "/"))
	if err != nil {
		return 0
	}
	return port
}

// Models 返回网关当前启用的模型。Magpie 只暴露用户在 Magpie 中选择启用的
// provider/model，而不是供应商的全部模型。
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	raw, err := c.get(ctx, "/v1/models")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []Model `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("Magpie 模型列表不是有效 JSON：%w", err)
	}
	if payload.Data == nil {
		payload.Data = []Model{}
	}
	return payload.Data, nil
}

// Quotas 返回订阅/API Key 的额度摘要。保留原始 JSON，避免把 Magpie 新增
// 的窗口字段在转发时丢掉。
func (c *Client) Quotas(ctx context.Context) (json.RawMessage, error) {
	return c.get(ctx, "/v1/magpie/quotas")
}

// Usage 返回网关用量摘要。
func (c *Client) Usage(ctx context.Context) (json.RawMessage, error) {
	return c.get(ctx, "/v1/magpie/usage")
}

func (c *Client) get(ctx context.Context, path string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Magpie 网关不可用（%s）：%w", c.BaseURL, err)
	}
	defer resp.Body.Close()
	var body json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("Magpie 返回不是 JSON：%w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Magpie HTTP %d：%s", resp.StatusCode, truncate(string(body), 300))
	}
	return body, nil
}

// SetAgentModel 调用 magpie CLI，把某个 Agent 配置到指定模型。
// 这是会修改目标 Agent 配置的显式操作，调用方必须先取得用户确认。
func (c *Client) SetAgentModel(ctx context.Context, agentID, model string) (string, error) {
	agentID = canonicalAgentID(strings.TrimSpace(agentID))
	model = strings.TrimSpace(model)
	if !validAgentID(agentID) {
		return "", fmt.Errorf("不支持的 Agent：%s（可用 claude、codex、pi 等 Magpie Agent ID）", agentID)
	}
	if model == "" || strings.HasPrefix(model, "-") || strings.ContainsAny(model, " \t\r\n") ||
		!strings.Contains(model, "/") {
		return "", errors.New("模型 ID 无效；应为 provider/model")
	}
	// 网关在运行时先核对模型确实已启用，避免把一个不存在的模型写进 Agent 配置。
	if c.CLI != "" && strings.TrimSpace(c.BaseURL) != "" {
		if status := c.Status(ctx); status.Available {
			models, err := c.Models(ctx)
			if err == nil {
				found := false
				for _, item := range models {
					if item.ID == model {
						found = true
						break
					}
				}
				if !found {
					return "", fmt.Errorf("Magpie 当前没有启用模型 %s；请先在 Magpie 中启用，或从 list_agent_models 重新选择", model)
				}
			}
		}
	}
	if c.CLI == "" {
		return "", errors.New("未找到 magpie 命令行入口")
	}
	run := c.Exec
	if run == nil {
		run = func(ctx context.Context, executable string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, executable, args...)
			cmd.Env = append(os.Environ(), "NO_COLOR=1")
			return cmd.CombinedOutput()
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	output, err := run(ctx, c.CLI, agentID, model)
	text := strings.TrimSpace(string(output))
	if err != nil {
		return text, fmt.Errorf("magpie %s %s 失败：%w：%s", agentID, model, err, truncate(text, 500))
	}
	return text, nil
}

// canonicalAgentID 接受金手指自己的 Agent ID，也接受 Magpie CLI 的简写。
func canonicalAgentID(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "claude-code", "claude_code":
		return "claude"
	case "kimi-code", "kimi_code":
		return "kimi"
	case "deepseek-harness", "deepseek_harness":
		return "dsh"
	default:
		return strings.TrimSpace(value)
	}
}

func validAgentID(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func truncate(text string, max int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max]) + "…"
}

// WaitReady 在启动 magpie serve 后等待网关就绪；仅用于进程内自检。
func (c *Client) WaitReady(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if status := c.Status(ctx); status.Available {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Magpie 网关 %s 未就绪", c.BaseURL)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// TCPReachable 是轻量探测，不要求网关已经返回 JSON。
func (c *Client) TCPReachable(ctx context.Context) bool {
	target := strings.TrimPrefix(strings.TrimPrefix(c.BaseURL, "http://"), "https://")
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

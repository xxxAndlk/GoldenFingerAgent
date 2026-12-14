// Package agentmodels 汇总本机其它 Agent 已经配置好的模型与密钥。
// 只读其它 Agent 的配置文件，不修改它们；返回结果用于设置页展示与一键导入。
package agentmodels

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"goldenfinger/agent/internal/llm"
	"goldenfinger/agent/internal/magpie"
)

// Candidate 是一条来自其它 Agent 的可用模型配置。
// APIKey 不会被 JSON 序列化；HTTP 层只返回掩码。
type Candidate struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	BaseURL       string   `json:"base_url"`
	Model         string   `json:"model"`
	APIKey        string   `json:"-"`
	Protocol      string   `json:"protocol"`
	Source        string   `json:"source"`
	Sources       []string `json:"sources,omitempty"`
	ContextWindow int      `json:"max_context,omitempty"`
	MaxOutput     int      `json:"max_output,omitempty"`
}

func (c Candidate) HasKey() bool { return strings.TrimSpace(c.APIKey) != "" }

// Options 指定扫描位置；零值使用当前用户目录与当前工作目录。
type Options struct {
	Home      string
	Workspace string
	// MagpieURL 仅用于测试或非默认端口；为空时读取 Magpie settings.json。
	MagpieURL string
}

// Discover 返回去重后的模型候选与读取失败的配置说明。
func Discover(ctx context.Context, opts Options) ([]Candidate, []string) {
	home := strings.TrimSpace(opts.Home)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	workspace := strings.TrimSpace(opts.Workspace)
	if workspace == "" {
		workspace, _ = os.Getwd()
	}
	var out []Candidate
	var warnings []string
	index := map[string]int{}
	add := func(c Candidate) {
		c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
		c.Model = strings.TrimSpace(c.Model)
		c.Protocol = normalizeProtocol(c.Protocol, c.BaseURL)
		if c.BaseURL == "" || c.Model == "" {
			return
		}
		if c.Name == "" {
			c.Name = c.Model
		}
		if c.Source == "" {
			c.Source = "未知来源"
		}
		key := strings.ToLower(c.BaseURL) + "\x00" + c.Model + "\x00" + c.Protocol
		if i, ok := index[key]; ok {
			existing := &out[i]
			if existing.APIKey == "" && c.APIKey != "" {
				existing.APIKey = c.APIKey
			}
			if existing.ContextWindow == 0 {
				existing.ContextWindow = c.ContextWindow
			}
			if existing.MaxOutput == 0 {
				existing.MaxOutput = c.MaxOutput
			}
			existing.Sources = appendUnique(existing.Sources, c.Source)
			existing.Source = strings.Join(existing.Sources, " / ")
			return
		}
		c.Sources = appendUnique(c.Sources, c.Source)
		c.Source = strings.Join(c.Sources, " / ")
		c.ID = candidateID(c)
		index[key] = len(out)
		out = append(out, c)
	}

	discoverClaudeSettings(home, add, &warnings)
	if strings.TrimSpace(opts.MagpieURL) != "" || magpieConfigured(home) {
		discoverMagpie(ctx, home, opts.MagpieURL, add, &warnings)
	}
	discoverPiModels(home, add, &warnings)
	discoverOhMyGamePiModels(home, add, &warnings)
	discoverEnvironment(add)
	_ = workspace

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		return out[i].BaseURL < out[j].BaseURL
	})
	return out, warnings
}

func normalizeProtocol(protocol, baseURL string) string {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case llm.ProtocolAnthropicMessages, "anthropic", "claude":
		return llm.ProtocolAnthropicMessages
	case "responses", "openai-responses", "openai_responses":
		return "responses"
	case "chat_completions", "openai-completions", "openai_completions", "chat":
		return "chat_completions"
	}
	base := strings.ToLower(baseURL)
	if strings.Contains(base, "anthropic") || strings.Contains(base, "claude") || strings.Contains(base, "/anthropic") {
		return llm.ProtocolAnthropicMessages
	}
	return "chat_completions"
}

// anthropicModel 去掉 Claude Code 的 [1m] 上下文别名：它是客户端标记，
// 不是供应商真实模型名（例如 MiniMax-M3.1-Flash[1M] → MiniMax-M3.1-Flash）。
func anthropicModel(raw string) (string, int) {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 4 && strings.EqualFold(raw[len(raw)-4:], "[1m]") {
		return strings.TrimSpace(raw[:len(raw)-4]), 1_000_000
	}
	return raw, 0
}

func candidateID(c Candidate) string {
	sum := sha256.Sum256([]byte(strings.ToLower(c.BaseURL) + "\x00" + c.Model + "\x00" + c.Protocol + "\x00" + c.Source))
	return "am_" + hex.EncodeToString(sum[:])[:12]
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

func discoverClaudeSettings(home string, add func(Candidate), warnings *[]string) {
	path := filepath.Join(home, ".claude", "settings.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		*warnings = append(*warnings, "Claude Code 配置读取失败："+err.Error())
		return
	}
	var payload struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		*warnings = append(*warnings, "Claude Code settings.json 不是有效 JSON")
		return
	}
	env := payload.Env
	base := strings.TrimSpace(env["ANTHROPIC_BASE_URL"])
	key := firstNonEmpty(env["ANTHROPIC_API_KEY"], env["ANTHROPIC_AUTH_TOKEN"])
	if base == "" || key == "" {
		return
	}
	models := []string{
		env["ANTHROPIC_MODEL"],
		env["ANTHROPIC_DEFAULT_OPUS_MODEL"],
		env["ANTHROPIC_DEFAULT_SONNET_MODEL"],
		env["ANTHROPIC_DEFAULT_HAIKU_MODEL"],
	}
	for _, rawModel := range models {
		rawModel = strings.TrimSpace(rawModel)
		if rawModel == "" {
			continue
		}
		model, contextWindow := anthropicModel(rawModel)
		add(Candidate{
			Name: rawModel, BaseURL: base, Model: model, APIKey: key,
			Protocol: llm.ProtocolAnthropicMessages, ContextWindow: contextWindow,
			Source: "Claude Code · ~/.claude/settings.json",
		})
	}
}

func magpieConfigured(home string) bool {
	root := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if root == "" {
		root = filepath.Join(home, ".config")
	}
	for _, name := range []string{"settings.json", "providers.json"} {
		if info, err := os.Stat(filepath.Join(root, "magpie", name)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// discoverMagpie 读取 Magpie 本地网关当前启用的模型。Magpie 的模型 ID
// 已经是 provider/model，直接用 gateway 的 /v1 作为 OpenAI 兼容入口。
// 网关未运行时退回 providers.json 中已选择的模型，避免“没启动 Magpie”
// 被误判成“没有模型”。
func discoverMagpie(ctx context.Context, home, overrideURL string, add func(Candidate), warnings *[]string) {
	client := magpie.New(home)
	if strings.TrimSpace(overrideURL) != "" {
		client.BaseURL = strings.TrimRight(strings.TrimSpace(overrideURL), "/")
	}
	status := client.Status(ctx)
	if status.Available {
		models, err := client.Models(ctx)
		if err != nil {
			*warnings = append(*warnings, "Magpie 模型读取失败："+err.Error())
		}
		for _, model := range models {
			if strings.TrimSpace(model.ID) == "" {
				continue
			}
			name := firstNonEmpty(model.DisplayName, model.ID)
			add(Candidate{
				Name: name, BaseURL: client.BaseURL + "/v1", Model: model.ID,
				APIKey: client.Key, Protocol: "chat_completions",
				Source:        "Magpie · " + firstNonEmpty(model.OwnedBy, "网关"),
				ContextWindow: model.ContextWindow, MaxOutput: model.MaxOutput,
			})
		}
		return
	}
	*warnings = append(*warnings, "Magpie 网关未运行（"+client.BaseURL+"）；下面显示的是 Magpie 配置里已选择的模型，启动 magpie 后才可调用")
	discoverMagpieConfig(home, client.BaseURL, add, warnings)
}

// discoverMagpieConfig 只读 ~/.config/magpie/providers.json，列出未关闭
// provider 的已选模型。它不读取密钥，也不修改 Magpie。
func discoverMagpieConfig(home, baseURL string, add func(Candidate), warnings *[]string) {
	root := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if root == "" {
		root = filepath.Join(home, ".config")
	}
	raw, err := os.ReadFile(filepath.Join(root, "magpie", "providers.json"))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		*warnings = append(*warnings, "Magpie providers.json 读取失败："+err.Error())
		return
	}
	var payload struct {
		Providers []struct {
			ID     string   `json:"id"`
			Name   string   `json:"name"`
			Models []string `json:"models"`
			Off    bool     `json:"off"`
		} `json:"providers"`
		PluginLeft []struct {
			Provider struct {
				ID     string   `json:"id"`
				Models []string `json:"models"`
				Off    bool     `json:"off"`
			} `json:"provider"`
		} `json:"pluginLeft"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		*warnings = append(*warnings, "Magpie providers.json 不是有效 JSON")
		return
	}
	appendModels := func(id, name string, off bool, models []string) {
		if off {
			return
		}
		for _, model := range models {
			model = strings.TrimSpace(model)
			if model == "" {
				continue
			}
			modelID := model
			if !strings.Contains(modelID, "/") {
				modelID = id + "/" + modelID
			}
			add(Candidate{
				Name: model, BaseURL: baseURL + "/v1", Model: modelID,
				APIKey: magpie.DefaultKey, Protocol: "chat_completions",
				Source: "Magpie 配置 · " + firstNonEmpty(name, id),
			})
		}
	}
	for _, provider := range payload.Providers {
		appendModels(provider.ID, provider.Name, provider.Off, provider.Models)
	}
	for _, item := range payload.PluginLeft {
		appendModels(item.Provider.ID, item.Provider.ID, item.Provider.Off, item.Provider.Models)
	}
}

func discoverPiModels(home string, add func(Candidate), warnings *[]string) {
	root := filepath.Join(home, ".pi", "agent")
	discoverPiModelsFile(filepath.Join(root, "models.json"), "Pi", nil, add, warnings)
}

func discoverOhMyGamePiModels(home string, add func(Candidate), warnings *[]string) {
	roots := []string{
		filepath.Join(home, "AppData", "Roaming", "ohmygame", "pi-agent"),
	}
	if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
		roots = append(roots,
			filepath.Join(appData, "ohmygame", "pi-agent"),
			filepath.Join(appData, "OhMyGame", "pi-agent"))
	}
	seen := map[string]bool{}
	for _, root := range roots {
		root = filepath.Clean(root)
		if root == "." || seen[strings.ToLower(root)] {
			continue
		}
		seen[strings.ToLower(root)] = true
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		auth := readPiAuth(filepath.Join(root, "auth.json"))
		discoverPiModelsFile(filepath.Join(root, "models.json"), "OhMyGame · Pi", auth, add, warnings)
		discoverPiStore(filepath.Join(root, "models-store.json"), "OhMyGame", auth, add, warnings)
	}
}

func readPiAuth(path string) map[string]string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var payload map[string]struct {
		Type string `json:"type"`
		Key  string `json:"key"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	out := map[string]string{}
	for id, item := range payload {
		if strings.TrimSpace(item.Key) != "" {
			out[id] = item.Key
		}
	}
	return out
}

func discoverPiModelsFile(path, sourcePrefix string, auth map[string]string, add func(Candidate), warnings *[]string) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		*warnings = append(*warnings, filepath.Base(path)+" 读取失败："+err.Error())
		return
	}
	var payload struct {
		Providers map[string]struct {
			Name    string `json:"name"`
			BaseURL string `json:"baseUrl"`
			API     string `json:"api"`
			APIKey  string `json:"apiKey"`
			Models  []struct {
				ID            string `json:"id"`
				Name          string `json:"name"`
				ContextWindow int    `json:"contextWindow"`
				MaxTokens     int    `json:"maxTokens"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		*warnings = append(*warnings, filepath.Base(path)+" 不是有效 JSON")
		return
	}
	for key, provider := range payload.Providers {
		name := firstNonEmpty(provider.Name, key)
		apiKey := provider.APIKey
		if apiKey == "" {
			apiKey = auth[key]
		}
		for _, model := range provider.Models {
			if strings.TrimSpace(provider.BaseURL) == "" || strings.TrimSpace(model.ID) == "" {
				continue
			}
			add(Candidate{
				Name: firstNonEmpty(model.Name, model.ID), BaseURL: provider.BaseURL,
				Model: model.ID, APIKey: apiKey,
				Protocol:      normalizeProtocol(provider.API, provider.BaseURL),
				Source:        sourcePrefix + " · " + name,
				ContextWindow: model.ContextWindow, MaxOutput: model.MaxTokens,
			})
		}
	}
}

// discoverPiStore 解析 OhMyGame 内嵌 Pi 的 models-store.json：
// 顶层是 provider ID，模型自带 baseUrl/api，Key 在同目录 auth.json。
func discoverPiStore(path, sourcePrefix string, auth map[string]string, add func(Candidate), warnings *[]string) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		*warnings = append(*warnings, filepath.Base(path)+" 读取失败："+err.Error())
		return
	}
	var payload map[string]struct {
		Models []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			API           string `json:"api"`
			BaseURL       string `json:"baseUrl"`
			Provider      string `json:"provider"`
			ContextWindow int    `json:"contextWindow"`
			MaxTokens     int    `json:"maxTokens"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		*warnings = append(*warnings, filepath.Base(path)+" 不是有效 JSON")
		return
	}
	for providerID, provider := range payload {
		apiKey := auth[providerID]
		for _, model := range provider.Models {
			if strings.TrimSpace(model.BaseURL) == "" || strings.TrimSpace(model.ID) == "" {
				continue
			}
			name := firstNonEmpty(model.Provider, providerID)
			add(Candidate{
				Name: firstNonEmpty(model.Name, model.ID), BaseURL: model.BaseURL,
				Model: model.ID, APIKey: apiKey,
				Protocol:      normalizeProtocol(model.API, model.BaseURL),
				Source:        sourcePrefix + " · " + name,
				ContextWindow: model.ContextWindow, MaxOutput: model.MaxTokens,
			})
		}
	}
}

func discoverEnvironment(add func(Candidate)) {
	if base := strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL")); base != "" {
		key := firstNonEmpty(os.Getenv("ANTHROPIC_API_KEY"), os.Getenv("ANTHROPIC_AUTH_TOKEN"))
		model := strings.TrimSpace(os.Getenv("ANTHROPIC_MODEL"))
		if key != "" && model != "" {
			add(Candidate{Name: model, BaseURL: base, Model: model, APIKey: key,
				Protocol: llm.ProtocolAnthropicMessages, Source: "环境变量 ANTHROPIC_*"})
		}
	}
	if base := firstNonEmpty(os.Getenv("OPENAI_BASE_URL"), os.Getenv("OPENAI_API_BASE")); base != "" {
		key := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
		model := strings.TrimSpace(os.Getenv("OPENAI_MODEL"))
		if key != "" && model != "" {
			add(Candidate{Name: model, BaseURL: base, Model: model, APIKey: key,
				Protocol: "responses", Source: "环境变量 OPENAI_*"})
		}
	}
	if base := strings.TrimSpace(os.Getenv("DEEPSEEK_BASE_URL")); base != "" {
		key := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY"))
		model := strings.TrimSpace(os.Getenv("DEEPSEEK_MODEL"))
		if key != "" && model != "" {
			add(Candidate{Name: model, BaseURL: base, Model: model, APIKey: key,
				Protocol: "chat_completions", Source: "环境变量 DEEPSEEK_*"})
		}
	}
}

func stringMap(value any) map[string]string {
	out := map[string]string{}
	switch typed := value.(type) {
	case map[string]any:
		for k, v := range typed {
			if text, ok := v.(string); ok {
				out[k] = text
			}
		}
	case map[string]string:
		out = typed
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

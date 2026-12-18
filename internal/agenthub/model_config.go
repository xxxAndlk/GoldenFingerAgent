package agenthub

import (
	"encoding/json"
	"strconv"
	"strings"
)

// ModelOptions 是金手指派发任务时对某个 Agent 的统一模型覆盖。
// 它是“本次执行”的参数，不修改目标 Agent 的全局配置。
type ModelOptions struct {
	Model           string
	ReasoningEffort string
	MaxContext      int
	MaxOutput       int
}

// AgentModelSupport 描述某个 Agent 能接受哪些统一配置。
// 不支持的项仍可保存用于任务展示，但不会伪造 CLI 参数。
type AgentModelSupport struct {
	Model           bool `json:"model"`
	ReasoningEffort bool `json:"reasoning_effort"`
	MaxContext      bool `json:"max_context"`
	MaxOutput       bool `json:"max_output"`
}

func ModelSupport(agentID string) AgentModelSupport {
	switch canonicalCLIAgentID(agentID) {
	case "claude-code":
		return AgentModelSupport{Model: true, ReasoningEffort: true, MaxOutput: true}
	case "pi":
		return AgentModelSupport{Model: true, ReasoningEffort: true}
	case "codex":
		return AgentModelSupport{Model: true, ReasoningEffort: true, MaxContext: true, MaxOutput: true}
	default:
		return AgentModelSupport{}
	}
}

func canonicalCLIAgentID(agentID string) string {
	switch strings.ToLower(strings.TrimSpace(agentID)) {
	case "claude", "claude_code":
		return "claude-code"
	case "pi":
		return "pi"
	case "codex":
		return "codex"
	default:
		return strings.ToLower(strings.TrimSpace(agentID))
	}
}

// modelOptions 返回调用方显式参数与统一配置合并后的结果；显式 model 优先。
func (m *Manager) modelOptions(agentID string, explicit ModelOptions) ModelOptions {
	out := explicit
	if m != nil && m.ModelDefaults != nil {
		defaults := m.ModelDefaults(agentID)
		if strings.TrimSpace(out.Model) == "" {
			out.Model = defaults.Model
		}
		if strings.TrimSpace(out.ReasoningEffort) == "" {
			out.ReasoningEffort = defaults.ReasoningEffort
		}
		if out.MaxContext <= 0 {
			out.MaxContext = defaults.MaxContext
		}
		if out.MaxOutput <= 0 {
			out.MaxOutput = defaults.MaxOutput
		}
	}
	out.Model = strings.TrimSpace(out.Model)
	out.ReasoningEffort = normalizeAgentEffort(agentID, out.ReasoningEffort)
	return out
}

func normalizeAgentEffort(agentID, value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch canonicalCLIAgentID(agentID) {
	case "claude-code", "pi":
		switch value {
		case "low", "high", "max":
			return value
		}
	case "codex":
		switch value {
		case "low", "high":
			return value
		case "max":
			// Codex 的档位通常到 xhigh；max 映射到它支持的最高档。
			return "xhigh"
		}
	}
	return ""
}

// modelArgs 只给确认支持的 CLI 追加参数，绝不猜测未知 Agent 的接口。
func modelArgs(entry catalogEntry, args []string, opts ModelOptions) []string {
	switch entry.id {
	case "claude-code":
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		env := map[string]string{}
		if effort := normalizeAgentEffort(entry.id, opts.ReasoningEffort); effort != "" {
			args = append(args, "--effort", effort)
			// 第三方/Magpie 模型不在 Claude Code 内置能力表里；显式告诉它
			// 仍要发送 effort，否则 --effort 可能被静默忽略。
			env["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"] = "1"
		}
		if opts.MaxOutput > 0 {
			// Claude Code 从 --settings 的 env 读取输出上限；只影响本次派发。
			env["CLAUDE_CODE_MAX_OUTPUT_TOKENS"] = strconv.Itoa(opts.MaxOutput)
		}
		if len(env) > 0 {
			raw, _ := json.Marshal(map[string]any{"env": env})
			args = append(args, "--settings", string(raw))
		}
	case "pi":
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		if effort := normalizeAgentEffort(entry.id, opts.ReasoningEffort); effort != "" {
			args = append(args, "--thinking", effort)
		}
	case "codex":
		if opts.Model != "" {
			args = append(args, "-m", opts.Model)
		}
		if effort := normalizeAgentEffort(entry.id, opts.ReasoningEffort); effort != "" {
			args = append(args, "-c", "model_reasoning_effort="+effort)
		}
		if opts.MaxContext > 0 {
			args = append(args, "-c", "model_context_window="+itoa(opts.MaxContext))
		}
		if opts.MaxOutput > 0 {
			args = append(args, "-c", "model_max_output_tokens="+itoa(opts.MaxOutput))
		}
	}
	return args
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for value > 0 {
		i--
		buf[i] = byte('0' + value%10)
		value /= 10
	}
	return string(buf[i:])
}

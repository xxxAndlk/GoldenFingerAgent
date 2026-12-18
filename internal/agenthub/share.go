package agenthub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"goldenfinger/agent/internal/agentsessions"
	"goldenfinger/agent/internal/agentshare"
)

// resolveShare 把调用方给出的 Skill/MCP 引用解析成稳定 ID。
// 自动选择只对 Pi/Claude Code/Codex 的 Skill 生效；MCP 会启动外部进程，
// 必须由 Router/Worker 或用户显式指定。
func (m *Manager) resolveShare(agentID, task string, selection agentshare.Selection) (agentshare.Selection, error) {
	if m.Shared == nil {
		if len(selection.Skills) > 0 || len(selection.MCPServers) > 0 {
			return agentshare.Selection{}, fmt.Errorf("共享 Skill/MCP 注册表未启用")
		}
		return selection, nil
	}
	if len(selection.Skills) == 0 {
		switch agentID {
		case "pi", "claude-code", "codex":
			selection.Skills = m.Shared.SelectForTask(task, 3)
		}
	}
	if len(selection.MCPServers) == 0 {
		switch agentID {
		case "pi", "claude-code":
			// 只有任务明确点名 MCP（例如“用 OhMyGame 生成…”）才自动启用；
			// 不在描述里猜，避免模型被网页内容诱导启动未知进程。
			selection.MCPServers = m.Shared.SelectMCPForTask(task, 2)
		}
	}
	return m.Shared.Resolve(selection)
}

// taskWithShare 用于不能原生加载 Skill 的 Agent（BMA/A2A/桌面软件）：
// 把所选 Skill 的正文附在任务文本末尾。CLI 走原生 --skill/系统提示注入。
func (m *Manager) taskWithShare(task string, selection agentshare.Selection) string {
	if m.Shared == nil || len(selection.Skills) == 0 {
		return task
	}
	return task + agentshare.SkillPrompt(m.Shared.SkillsByID(selection.Skills), 30000)
}

func (m *Manager) invokeCLIWithShare(ctx context.Context, agent Agent, entry catalogEntry, task, workDir, sessionID, model string, selection agentshare.Selection) (Invocation, error) {
	return m.invokeCLIWithOptions(ctx, agent, entry, task, workDir, sessionID, ModelOptions{Model: model}, selection)
}

func (m *Manager) invokeCLIWithOptions(ctx context.Context, agent Agent, entry catalogEntry, task, workDir, sessionID string, opts ModelOptions, selection agentshare.Selection) (Invocation, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	args, cleanup, err := m.prepareCLIArgsWithOptions(entry, task, selection, opts)
	if err != nil {
		return Invocation{}, err
	}
	if cleanup != nil {
		defer cleanup()
	}
	resume := strings.TrimSpace(sessionID) != ""
	if !resume && agentsessions.SupportsSession(entry.id) {
		// 新建会话也显式给 ID：Pi 的文本输出不带 session_id，只有预先指定才能记住。
		sessionID = uuid.NewString()
	}
	if resume && len(agentsessions.ResumeArgs(entry.id, sessionID)) == 0 {
		return Invocation{}, fmt.Errorf("%s 不支持按会话 ID 恢复", agent.Name)
	}
	args = sessionCLIArgs(entry.id, sessionID, resume, args)
	output, err := executeCLI(ctx, agent.Executable, args, workDir)
	raw := strings.TrimSpace(string(output))
	if err != nil {
		return Invocation{}, fmt.Errorf("%s 命令执行失败：%w：%s", agent.Name, err, truncateText(raw, 5000))
	}
	result := parseCLIOutput(agent, raw, entry.output)
	if result.State == "error" {
		return Invocation{}, fmt.Errorf("%s 返回错误：%s", agent.Name, result.Output)
	}
	if result.SessionID == "" {
		result.SessionID = strings.TrimSpace(sessionID)
	}
	if result.TaskID == "" {
		result.TaskID = result.SessionID
	}
	result.Model = opts.Model
	result.ReasoningEffort = opts.ReasoningEffort
	result.MaxContext = opts.MaxContext
	result.MaxOutput = opts.MaxOutput
	return result, nil
}

// prepareCLIArgs 生成目标 CLI 的参数，并把需要传输的 Skill/MCP 写到一次性临时目录。
// 临时文件权限 0600，命令结束立即删除；不写入目标项目的 .claude/.pi 配置。
func sessionCLIArgs(agentID, sessionID string, resume bool, args []string) []string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return args
	}
	base := agentsessions.NewSessionArgs(agentID, sessionID)
	if resume {
		base = agentsessions.ResumeArgs(agentID, sessionID)
	}
	if len(base) == 0 {
		return args
	}
	return append(base, args...)
}

func (m *Manager) prepareCLIArgs(entry catalogEntry, task string, selection agentshare.Selection, model string) ([]string, func(), error) {
	return m.prepareCLIArgsWithOptions(entry, task, selection, ModelOptions{Model: model})
}

func (m *Manager) prepareCLIArgsWithOptions(entry catalogEntry, task string, selection agentshare.Selection, opts ModelOptions) ([]string, func(), error) {
	var skills []agentshare.Skill
	var servers []agentshare.MCPServer
	if m.Shared != nil {
		skills = m.Shared.SkillsByID(selection.Skills)
		servers = m.Shared.MCPByID(selection.MCPServers)
	}
	if len(skills) == 0 && len(servers) == 0 {
		return modelArgs(entry, cliCommandArgs(entry, task), opts), nil, nil
	}
	dir, err := os.MkdirTemp("", "gfa-agent-share-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	fail := func(err error) ([]string, func(), error) {
		cleanup()
		return nil, nil, err
	}

	base := append([]string(nil), entry.args...)
	var extra []string
	switch entry.id {
	case "pi":
		for _, skill := range skills {
			if skill.Dir != "" {
				extra = append(extra, "--skill", skill.Dir)
			}
		}
		// Pi 原生 --skill 会只把名称/描述放进系统提示，正文按需读取；
		// 不再额外把全文塞进 --append-system-prompt，避免破坏按需加载。
		if len(servers) > 0 {
			content, err := agentshare.PiExtension(servers)
			if err != nil {
				return fail(err)
			}
			path := filepath.Join(dir, "shared-mcp.ts")
			if err := writeTemp(path, content); err != nil {
				return fail(err)
			}
			extra = append(extra, "--extension", path)
		}
	case "claude-code":
		if len(servers) > 0 {
			content, err := agentshare.ClaudeMCPConfig(servers)
			if err != nil {
				return fail(err)
			}
			path := filepath.Join(dir, "mcp.json")
			if err := writeTemp(path, string(content)); err != nil {
				return fail(err)
			}
			extra = append(extra, "--mcp-config", path)
			if allowed := agentshare.ClaudeAllowedTools(servers); len(allowed) > 0 {
				extra = append(extra, "--allowedTools")
				extra = append(extra, allowed...)
			}
		}
		if len(skills) > 0 {
			path := filepath.Join(dir, "skills.md")
			if err := writeTemp(path, agentshare.SkillPrompt(skills, 50000)); err != nil {
				return fail(err)
			}
			// Claude Code 支持 --append-system-prompt-file，避免超长命令行。
			extra = append(extra, "--append-system-prompt-file", path)
		}
	default:
		// 其它 CLI 没有通用的 Skill/MCP 注入参数：Skill 作为任务补充文本，
		// MCP 不做静默注入，避免把未知 server 启动到不支持它的 Agent。
		if len(skills) > 0 {
			task += agentshare.SkillPrompt(skills, 30000)
		}
		if len(servers) > 0 {
			task += "\n\n【共享 MCP】目标 Agent 不支持自动注入，未启动：" + mcpNames(servers)
		}
		return cliCommandArgs(entry, task), cleanup, nil
	}
	args := append([]string{}, base...)
	args = append(args, extra...)
	args = modelArgs(entry, args, opts)
	args = append(args, task)
	return args, cleanup, nil
}

// cliModelArgs 只给支持按次指定模型的 CLI 加参数；未知 Agent 不猜参数，
// 保留它自己的配置，避免把某个模型的参数误传给不兼容的命令。
func cliModelArgs(entry catalogEntry, args []string, model string) []string {
	return modelArgs(entry, args, ModelOptions{Model: model})
}

func writeTemp(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

func mcpNames(servers []agentshare.MCPServer) string {
	names := make([]string, 0, len(servers))
	for _, server := range servers {
		names = append(names, server.Name)
	}
	return strings.Join(names, "、")
}

// attachSharedTools 把共享注册表里的 Skill/MCP 名称挂到对应 Agent，
// 让 /api/agents 能直接展示“这个 Agent 有哪些可共享工具”。
func (m *Manager) attachSharedTools(agents *[]Agent) {
	if m.Shared == nil || agents == nil {
		return
	}
	snapshot := m.Shared.Snapshot()
	for i := range *agents {
		agent := &(*agents)[i]
		for _, skill := range snapshot.Skills {
			if sharedSourceMatches(agent, skill.Source) {
				agent.Skills = append(agent.Skills, skill.Name)
			}
		}
		for _, server := range snapshot.MCPServers {
			if server.ID == "ohmygame-studio" && agent.ID == "ohmygame" {
				agent.MCPServers = append(agent.MCPServers, server.Name)
				continue
			}
			if sharedSourceMatches(agent, server.Source) {
				agent.MCPServers = append(agent.MCPServers, server.Name)
			}
		}
	}
}

func sharedSourceMatches(agent *Agent, source string) bool {
	source = strings.ToLower(source)
	switch agent.ID {
	case "claude-code":
		return strings.Contains(source, "claude")
	case "pi":
		return strings.Contains(source, "pi")
	case "ohmygame":
		return strings.Contains(source, "ohmygame")
	case "codex":
		return strings.Contains(source, "codex") || strings.Contains(source, "agent skills")
	default:
		return false
	}
}

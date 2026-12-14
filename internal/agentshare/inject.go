package agentshare

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// PiExtension 生成一个只注册本次任务所选 MCP 的 Pi 扩展。
// Pi 会把它与用户自己的 mcp.json 一起加载；注册名使用稳定 slug。
func PiExtension(servers []MCPServer) (string, error) {
	configs := map[string]any{}
	for _, server := range servers {
		name := piServerName(server)
		switch server.Transport {
		case "stdio":
			cfg := map[string]any{"command": server.Command, "exposure": "direct"}
			if len(server.Args) > 0 {
				cfg["args"] = server.Args
			}
			if len(server.Env) > 0 {
				cfg["env"] = server.Env
			}
			if server.Description != "" {
				cfg["description"] = server.Description
			}
			configs[name] = cfg
		case "http":
			cfg := map[string]any{"url": server.URL, "exposure": "direct"}
			if len(server.Headers) > 0 {
				cfg["headers"] = server.Headers
			}
			if server.Description != "" {
				cfg["description"] = server.Description
			}
			configs[name] = cfg
		}
	}
	if len(configs) == 0 {
		return "", nil
	}
	raw, err := json.MarshalIndent(configs, "", "  ")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`// 由金手指管家按本次任务生成；只注册用户选择的 MCP，不写入 Pi 的全局配置。
export default function (pi) {
  const servers = %s;
  for (const [name, config] of Object.entries(servers)) {
    pi.registerMcpServer(name, config);
  }
}
`, string(raw)), nil
}

// ClaudeMCPConfig 生成 Claude Code 的 --mcp-config JSON。
func ClaudeMCPConfig(servers []MCPServer) ([]byte, error) {
	configs := map[string]any{}
	for _, server := range servers {
		switch server.Transport {
		case "stdio":
			cfg := map[string]any{"command": server.Command}
			if len(server.Args) > 0 {
				cfg["args"] = server.Args
			}
			if len(server.Env) > 0 {
				cfg["env"] = server.Env
			}
			configs[claudeServerName(server)] = cfg
		case "http":
			cfg := map[string]any{"url": server.URL}
			if len(server.Headers) > 0 {
				cfg["headers"] = server.Headers
			}
			configs[claudeServerName(server)] = cfg
		}
	}
	if len(configs) == 0 {
		return nil, nil
	}
	return json.MarshalIndent(map[string]any{"mcpServers": configs}, "", "  ")
}

// SkillPrompt 把所选 Skill 的正文整理成一次性系统提示片段。
// Skill 正文属于用户安装的指令，只在本次目标 Agent 进程中生效。
func SkillPrompt(skills []Skill, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 60000
	}
	var b strings.Builder
	b.WriteString("\n\n## 本次任务共享的 Skill\n")
	b.WriteString("以下技能来自本机已安装的其它 Agent，由金手指管家按任务选择；只用于本次任务。\n")
	remaining := maxChars
	for _, skill := range skills {
		header := fmt.Sprintf("\n### %s（来源：%s）\n%s\n", skill.Name, skill.Source, skill.Description)
		if len(header) >= remaining {
			break
		}
		b.WriteString(header)
		remaining -= len(header)
		body, err := readSkillBody(skill.Path)
		if err != nil || strings.TrimSpace(body) == "" {
			continue
		}
		if len(body) > remaining {
			body = body[:remaining] + "\n…（Skill 正文已截断）"
		}
		b.WriteString(body)
		if !strings.HasSuffix(body, "\n") {
			b.WriteByte('\n')
		}
		remaining -= len(body)
		if remaining <= 0 {
			break
		}
	}
	return b.String()
}

func readSkillBody(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if strings.HasPrefix(text, "---\n") {
		if index := strings.Index(text[4:], "\n---"); index >= 0 {
			text = text[4+index+4:]
		}
	}
	return strings.TrimSpace(text), nil
}

// PiSkillArgs 返回 Pi 的 --skill 参数（每个 Skill 目录一个）。
func PiSkillArgs(skills []Skill) []string {
	var args []string
	for _, skill := range skills {
		if strings.TrimSpace(skill.Dir) != "" {
			args = append(args, "--skill", skill.Dir)
		}
	}
	return args
}

// ClaudeAllowedTools 让 Claude Code 在非交互模式下允许本次显式选择的 MCP 工具。
func ClaudeAllowedTools(servers []MCPServer) []string {
	var tools []string
	for _, server := range servers {
		if name := claudeServerName(server); name != "" {
			tools = append(tools, "mcp__"+name+"__*")
		}
	}
	sort.Strings(tools)
	return tools
}

func piServerName(server MCPServer) string {
	name := strings.TrimSpace(server.Name)
	if name == "" {
		name = server.ID
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	name = strings.Trim(b.String(), "_")
	if name == "" {
		name = "shared"
	}
	return name
}

func claudeServerName(server MCPServer) string {
	name := strings.TrimSpace(server.Name)
	if name == "" {
		name = server.ID
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

package agenthub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goldenfinger/agent/internal/agentshare"
)

func TestPrepareCLIArgsInjectsPiSkillsAndMCP(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	writeShareTestFile(t, filepath.Join(home, ".claude", "skills", "review", "SKILL.md"), `---
name: review
description: 代码审查
---
# Review
检查边界`)
	writeShareTestFile(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"docs":{"command":"npx","args":["-y","docs-mcp"]}}}`)
	reg := agentshare.New()
	reg.Refresh(workspace, home)
	resolved, err := reg.Resolve(agentshare.Selection{Skills: []string{"review"}, MCPServers: []string{"docs"}})
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{Shared: reg}
	args, cleanup, err := m.prepareCLIArgs(catalogForTest(t, "pi"), "测试任务", resolved, "")
	if err != nil {
		t.Fatal(err)
	}
	if cleanup == nil {
		t.Fatal("expected cleanup")
	}
	defer cleanup()
	joined := strings.Join(args, " ")
	for _, want := range []string{"--print", "--skill", "--extension", "测试任务"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args missing %q: %v", want, args)
		}
	}
	if args[len(args)-1] != "测试任务" {
		t.Fatalf("task must be last: %v", args)
	}
	ext := ""
	for i, arg := range args {
		if arg == "--extension" && i+1 < len(args) {
			ext = args[i+1]
		}
	}
	raw, err := os.ReadFile(ext)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "registerMcpServer") || !strings.Contains(string(raw), "docs") {
		t.Fatalf("extension=%s", raw)
	}
}

func TestPrepareCLIArgsInjectsClaudeSkillsAndMCP(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	writeShareTestFile(t, filepath.Join(home, ".claude", "skills", "review", "SKILL.md"), `---
name: review
description: 代码审查
---
# Review
检查边界`)
	writeShareTestFile(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"docs":{"command":"npx","args":["-y","docs-mcp"]}}}`)
	reg := agentshare.New()
	reg.Refresh(workspace, home)
	resolved, err := reg.Resolve(agentshare.Selection{Skills: []string{"review"}, MCPServers: []string{"docs"}})
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{Shared: reg}
	args, cleanup, err := m.prepareCLIArgs(catalogForTest(t, "claude-code"), "测试任务", resolved, "")
	if err != nil {
		t.Fatal(err)
	}
	if cleanup == nil {
		t.Fatal("expected cleanup")
	}
	defer cleanup()
	joined := strings.Join(args, " ")
	for _, want := range []string{"--print", "--output-format", "json", "--mcp-config", "--allowedTools", "mcp__docs__*", "--append-system-prompt-file", "测试任务"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args missing %q: %v", want, args)
		}
	}
}

func writeShareTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSessionCLIArgsResumeAndNew(t *testing.T) {
	base := []string{"--print", "任务"}
	if got := sessionCLIArgs("pi", "sess-1", false, base); len(got) != 4 || got[0] != "--session-id" || got[1] != "sess-1" {
		t.Fatalf("pi new=%v", got)
	}
	if got := sessionCLIArgs("claude-code", "sess-2", true, base); len(got) != 4 || got[0] != "--resume" || got[1] != "sess-2" {
		t.Fatalf("claude resume=%v", got)
	}
	if got := sessionCLIArgs("codex", "sess-3", true, base); len(got) != 2 || got[0] != "--print" {
		t.Fatalf("codex unchanged=%v", got)
	}
}

func TestPrepareCLIArgsAppliesExplicitModel(t *testing.T) {
	m := &Manager{}
	cases := []struct {
		agent string
		flag  string
	}{
		{"claude-code", "--model"},
		{"pi", "--model"},
		{"codex", "-m"},
	}
	for _, item := range cases {
		args, cleanup, err := m.prepareCLIArgs(catalogForTest(t, item.agent), "任务", agentshare.Selection{}, "opendesign/deepseek-v4.1-flash")
		if cleanup != nil {
			cleanup()
		}
		if err != nil {
			t.Fatalf("%s: %v", item.agent, err)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, item.flag+" opendesign/deepseek-v4.1-flash") {
			t.Fatalf("%s args missing model: %v", item.agent, args)
		}
	}
	plain, cleanup, err := m.prepareCLIArgs(catalogForTest(t, "pi"), "任务", agentshare.Selection{}, "")
	if cleanup != nil {
		cleanup()
	}
	if err != nil || strings.Contains(strings.Join(plain, " "), "--model") {
		t.Fatalf("empty model must not add flag: %v %v", plain, err)
	}
}

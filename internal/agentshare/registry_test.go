package agentshare

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistryDeduplicatesSkillsAndMCP(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))

	writeTestFile(t, filepath.Join(workspace, "skills", "bma", "SKILL.md"), `---
name: bma
description: BMA 桌面自动化
---
# BMA
正文`)
	writeTestFile(t, filepath.Join(home, ".claude", "skills", "review", "SKILL.md"), `---
name: review
description: 代码审查流程
---
# Review
检查边界`)
	writeTestFile(t, filepath.Join(home, ".pi", "agent", "skills", "review", "SKILL.md"), `---
name: review
description: 代码审查流程
---
# Review
检查边界`)
	writeTestFile(t, filepath.Join(home, ".pi", "agent", "mcp.json"), `{
		"mcpServers": {
			"docs": {"command":"npx","args":["-y","docs-mcp"],"env":{"TOKEN":"secret"}},
			"remote": {"url":"https://example.test/mcp","headers":{"Authorization":"Bearer secret"}}
		}
	}`)
	writeTestFile(t, filepath.Join(home, ".claude.json"), `{
		"mcpServers": {"docs": {"command":"npx","args":["-y","docs-mcp"],"env":{"TOKEN":"secret"}}}
	}`)
	writeTestFile(t, filepath.Join(home, "AppData", "Roaming", "ohmygame", "data", "external-mcp", "endpoint.json"),
		`{"url":"http://127.0.0.1:9999/external-mcp","token":"omg-token"}`)
	writeTestFile(t, filepath.Join(home, "AppData", "Roaming", "ohmygame", "data", "external-mcp", "tools.json"),
		`{"tools":[{"name":"generate_image"},{"name":"game_use"}]}`)

	reg := New()
	reg.Refresh(workspace, home)
	snap := reg.Snapshot()
	if len(snap.Skills) != 2 {
		t.Fatalf("skills=%+v", snap.Skills)
	}
	review := findSkillByID(snap.Skills, "review")
	if review == nil || len(review.Sources) != 2 || review.Conflict {
		t.Fatalf("review=%+v", review)
	}
	if findSkillByID(snap.Skills, "bma") == nil {
		t.Fatalf("missing bma: %+v", snap.Skills)
	}
	if len(snap.MCPServers) != 3 {
		t.Fatalf("mcp=%+v", snap.MCPServers)
	}
	docs := findMCPByID(snap.MCPServers, "docs")
	if docs == nil || len(docs.Sources) != 2 || !docs.HasSecrets {
		t.Fatalf("docs=%+v", docs)
	}
	if strings.Contains(strings.Join(docs.EnvKeys, ","), "secret") {
		t.Fatal("view leaked secret value")
	}
	ohmy := findMCPByID(snap.MCPServers, "ohmygame-studio")
	if ohmy == nil || ohmy.Transport != "http" || !ohmy.HasSecrets || len(ohmy.Tools) != 2 || ohmy.Tools[0] != "game_use" {
		t.Fatalf("ohmygame=%+v", ohmy)
	}
	if got := reg.SelectMCPForTask("用 OhMyGame 生成一张图", 2); len(got) != 1 || got[0] != "ohmygame-studio" {
		t.Fatalf("ohmygame mcp selection=%v", got)
	}
}

func TestRegistrySelectAndInject(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	writeTestFile(t, filepath.Join(home, ".claude", "skills", "review", "SKILL.md"), `---
name: review
description: 代码审查流程与边界检查
---
# Review
检查边界`)
	writeTestFile(t, filepath.Join(home, ".claude.json"), `{
		"mcpServers": {"docs": {"command":"npx","args":["-y","docs-mcp"]}}
	}`)
	reg := New()
	reg.Refresh(workspace, home)

	if got := reg.SelectForTask("请 review 这个 Go 项目的代码", 3); len(got) != 1 || got[0] != "review" {
		t.Fatalf("selection=%v", got)
	}
	if got := reg.SelectMCPForTask("用 docs 查一下资料", 2); len(got) != 1 || got[0] != "docs" {
		t.Fatalf("mcp selection=%v", got)
	}
	if got := reg.SelectMCPForTask("帮我写代码", 2); len(got) != 0 {
		t.Fatalf("mcp should not auto-select without name: %v", got)
	}
	resolved, err := reg.Resolve(Selection{Skills: []string{"review"}, MCPServers: []string{"docs"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved.Skills) != 1 || len(resolved.MCPServers) != 1 {
		t.Fatalf("resolved=%+v", resolved)
	}
	if _, err := reg.Resolve(Selection{MCPServers: []string{"missing"}}); err == nil {
		t.Fatal("unknown MCP should fail")
	}
	servers := reg.MCPByID(resolved.MCPServers)
	pi, err := PiExtension(servers)
	if err != nil || !strings.Contains(pi, "registerMcpServer") || !strings.Contains(pi, "docs") {
		t.Fatalf("pi extension=%q err=%v", pi, err)
	}
	claude, err := ClaudeMCPConfig(servers)
	if err != nil || !strings.Contains(string(claude), `"mcpServers"`) || !strings.Contains(string(claude), `"docs"`) {
		t.Fatalf("claude config=%s err=%v", claude, err)
	}
	prompt := SkillPrompt(reg.SkillsByID(resolved.Skills), 10000)
	if !strings.Contains(prompt, "检查边界") || !strings.Contains(prompt, "Claude Code") {
		t.Fatalf("prompt=%s", prompt)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func findSkillByID(items []Skill, id string) *Skill {
	for i := range items {
		if items[i].ID == id {
			return &items[i]
		}
	}
	return nil
}

func findMCPByID(items []MCPView, id string) *MCPView {
	for i := range items {
		if items[i].ID == id {
			return &items[i]
		}
	}
	return nil
}

package agenthub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goldenfinger/agent/internal/agent"
	"goldenfinger/agent/internal/agentsessions"
	"goldenfinger/agent/internal/store"
	"goldenfinger/agent/internal/worktask"
)

func TestRegisterWorkTaskFromExternalSession(t *testing.T) {
	ctx := context.Background()
	db, err := store.Connect(ctx, filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	repos := store.NewRepos(db)
	user := &store.User{UserType: store.UserGeneral, Name: "测试", TZ: "Asia/Shanghai"}
	if err := repos.Users.Create(ctx, user); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	appData := filepath.Join(home, "AppData", "Roaming")
	workspace := `D:\WebData\demo\moyingshanhai`
	sessionFile := filepath.Join(appData, "ohmygame", "data", "projects", "p1", "session", "sess-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(sessionFile), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"session","id":"sess-1","cwd":"D:\\WebData\\demo\\moyingshanhai","timestamp":"2026-12-13T12:50:00+08:00"}`,
		`{"type":"session_info","name":"水墨山海：塔防玩法定稿"}`,
		`{"type":"custom","customType":"ohmygame-user-prompt","data":{"prompt":"帮我继续完善塔防玩法"}}`,
	}
	if err := os.WriteFile(sessionFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tasks := worktask.New(db)
	sessions := agentsessions.NewService(repos.ExternalSessions, home, appData, workspace)
	manager := &Manager{Tasks: tasks, Sessions: sessions}
	tool := registerWorkTaskTool(manager)
	args, _ := json.Marshal(map[string]any{
		"session_ids": []string{"sess-1"},
		"goal":        "整理这个会话的下一步",
	})
	res, err := tool.Execute(ctx, args, &agent.ToolContext{Session: &agent.Session{UserID: user.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != agent.StatusOK {
		t.Fatalf("status=%s data=%+v", res.Status, res.Data)
	}
	list, err := tasks.List(ctx, user.ID, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("tasks=%d", len(list))
	}
	got := list[0]
	if got.Status != store.WorkTaskDraft {
		t.Fatalf("must default to draft, got %s", got.Status)
	}
	if got.ExternalAgentID != "ohmygame" || got.ExternalSessionID != "sess-1" ||
		got.CurrentSessionID != "" || !strings.Contains(got.Goal, "sess-1") ||
		!strings.Contains(got.Goal, workspace) || !strings.Contains(got.Goal, "只读") ||
		got.PromptBrief != "整理这个会话的下一步" || !strings.Contains(got.Title, "水墨山海") {
		t.Fatalf("task not bound to external session: %+v", got)
	}

	// 相同输入重试必须复用同一条任务，不能重复登记。
	res, err = tool.Execute(ctx, args, &agent.ToolContext{Session: &agent.Session{UserID: user.ID}})
	if err != nil || res.Status != agent.StatusOK {
		t.Fatalf("retry failed: %v %+v", err, res)
	}
	list, err = tasks.List(ctx, user.ID, "", 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("idempotency broken: %d %v", len(list), err)
	}
	// 同一会话换一种目标描述仍然应复用任务，而不是重复注册。
	args2, _ := json.Marshal(map[string]any{
		"session_ids": []string{"sess-1"},
		"goal":        "换个说法继续这个会话",
	})
	res, err = tool.Execute(ctx, args2, &agent.ToolContext{Session: &agent.Session{UserID: user.ID}})
	if err != nil || res.Status != agent.StatusOK {
		t.Fatalf("re-register failed: %v %+v", err, res)
	}
	list, err = tasks.List(ctx, user.ID, "", 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("session registration duplicated: %d %v", len(list), err)
	}
}

func TestStartWorkTaskFromDraft(t *testing.T) {
	ctx := context.Background()
	db, err := store.Connect(ctx, filepath.Join(t.TempDir(), "start.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	repos := store.NewRepos(db)
	user := &store.User{UserType: store.UserGeneral, Name: "测试", TZ: "Asia/Shanghai"}
	if err := repos.Users.Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	tasks := worktask.New(db)
	task, err := tasks.Create(ctx, worktask.CreateInput{
		OwnerID: user.ID, Title: "只登记的任务", Goal: "读取会话", Status: store.WorkTaskDraft,
	})
	if err != nil {
		t.Fatal(err)
	}
	tool := startWorkTaskTool(&Manager{Tasks: tasks})
	args, _ := json.Marshal(map[string]string{"task_id": task.ID})
	res, err := tool.Execute(ctx, args, &agent.ToolContext{Session: &agent.Session{UserID: user.ID}})
	if err != nil || res.Status != agent.StatusOK {
		t.Fatalf("start failed: %v %+v", err, res)
	}
	detail, err := tasks.Get(ctx, user.ID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Task.Status != store.WorkTaskQueued {
		t.Fatalf("status=%s, want queued", detail.Task.Status)
	}
}

package agentsessions

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goldenfinger/agent/internal/store"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverPiAndOhMyGameSessionsAndReadTail(t *testing.T) {
	home := t.TempDir()
	appData := t.TempDir()
	piFile := filepath.Join(home, ".pi", "agent", "sessions", "--D--proj--", "2026-01-01T00-00-00-000Z_sess-pi.jsonl")
	write(t, piFile, strings.Join([]string{
		`{"type":"session","id":"sess-pi","timestamp":"2026-01-01T00:00:00Z","cwd":"D:\\proj"}`,
		`{"type":"session_info","name":"Pi 会话标题"}`,
		`{"type":"message","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"第一问"}]}}`,
		`{"type":"message","timestamp":"2026-01-01T00:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"第一答"}]}}`,
	}, "\n"))
	omgFile := filepath.Join(appData, "ohmygame", "data", "projects", "p1", "session", "2026-01-02T00-00-00-000Z_omg-1.jsonl")
	write(t, omgFile, strings.Join([]string{
		`{"type":"session","id":"omg-1","timestamp":"2026-01-02T00:00:00Z","cwd":"D:\\WebData\\demo\ChaseGame"}`,
		`{"type":"session_info","name":"追逃游戏设计"}`,
		`{"type":"custom","customType":"ohmygame-user-prompt","data":{"prompt":"设计一个追逃游戏"}}`,
		`{"type":"message","timestamp":"2026-01-02T00:00:01Z","message":{"role":"user","content":"设计一个追逃游戏"}}`,
		`{"type":"message","timestamp":"2026-01-02T00:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"好的，先定规则。"}]}}`,
	}, "\n"))

	sessions, err := NewDiscoverer(home, appData).Discover("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("sessions=%+v", sessions)
	}
	var pi, omg *Session
	for i := range sessions {
		switch sessions[i].AgentID {
		case AgentPi:
			pi = &sessions[i]
		case AgentOhMyGame:
			omg = &sessions[i]
		}
	}
	if pi == nil || pi.Title != "Pi 会话标题" || pi.Workspace != `D:\proj` || len(pi.ResumeArgs) == 0 {
		t.Fatalf("pi=%+v", pi)
	}
	if omg == nil || omg.Title != "追逃游戏设计" || omg.Kind != KindDesktop || omg.SessionID != "omg-1" {
		t.Fatalf("omg=%+v", omg)
	}
	messages, err := ReadMessages(omg.FilePath, AgentOhMyGame, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || messages[0].Role != "user" || messages[1].Text != "好的，先定规则。" {
		t.Fatalf("messages=%+v", messages)
	}
	filtered, err := NewDiscoverer(home, appData).Discover(AgentOhMyGame, `D:\WebData\\demo\ChaseGame`)
	if err != nil || len(filtered) != 1 || filtered[0].SessionID != "omg-1" {
		t.Fatalf("filtered=%+v err=%v", filtered, err)
	}
}

func TestClaudeSessionAndResumeArgs(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, ".claude", "projects", "D--proj", "claude-1.jsonl")
	write(t, file, strings.Join([]string{
		`{"type":"user","sessionId":"claude-1","cwd":"D:\\proj","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"修复测试"}}`,
		`{"type":"assistant","sessionId":"claude-1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"已修复"}]}}`,
	}, "\n"))
	sessions, err := NewDiscoverer(home, "").Discover(AgentClaude, "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions=%+v err=%v", sessions, err)
	}
	if got := sessions[0].ResumeArgs; len(got) != 2 || got[0] != "--resume" || got[1] != "claude-1" {
		t.Fatalf("resume_args=%v", got)
	}
	if ResumeCommand(AgentPi, "sess-pi") != "pi --session-id sess-pi" {
		t.Fatalf("pi command=%q", ResumeCommand(AgentPi, "sess-pi"))
	}
	if NewSessionArgs(AgentPi, "sess-pi")[0] != "--session-id" {
		t.Fatalf("new session args")
	}
}

func TestServiceMarksOnlyWorkTaskSessionsAsWorker(t *testing.T) {
	home := t.TempDir()
	appData := t.TempDir()
	file := filepath.Join(home, ".pi", "agent", "sessions", "--D--proj--", "2026-01-01T00-00-00-000Z_sess-worker.jsonl")
	write(t, file, strings.Join([]string{
		`{"type":"session","id":"sess-worker","timestamp":"2026-01-01T00:00:00Z","cwd":"D:\proj"}`,
		`{"type":"session_info","name":"候选会话"}`,
		`{"type":"message","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"你好"}]}}`,
	}, "\n"))
	ctx := context.Background()
	db, err := store.Connect(ctx, filepath.Join(home, "worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	repos := store.NewRepos(db)
	user := &store.User{UserType: store.UserGeneral, Name: "worker-test", TZ: "Asia/Shanghai"}
	if err := repos.Users.Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	svc := NewService(repos.ExternalSessions, home, appData, "")
	svc.Tasks = repos.WorkTasks
	items, err := svc.List(ctx, user.ID, AgentPi, "", 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	if items[0].Worker {
		t.Fatal("external historical session must not be a Worker before registration")
	}
	if err := repos.WorkTasks.Create(ctx, &store.WorkTask{
		OwnerUserID: user.ID, Title: "登记后的 Worker", Goal: "读取会话",
		Status: store.WorkTaskDraft, Profile: store.WorkTaskProfileRead,
		CurrentSessionID: "sess-worker", IdempotencyKey: "worker-session-test",
	}); err != nil {
		t.Fatal(err)
	}
	items, err = svc.List(ctx, user.ID, AgentPi, "", 10)
	if err != nil || len(items) != 1 || !items[0].Worker {
		t.Fatalf("registered session must be a Worker: %+v err=%v", items, err)
	}
}

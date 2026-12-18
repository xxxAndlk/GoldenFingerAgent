package worktask

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"goldenfinger/agent/internal/store"
)

func TestSetModelPersistsAndCopiesToExecutionSegment(t *testing.T) {
	ctx := context.Background()
	db, err := store.Connect(ctx, filepath.Join(t.TempDir(), "model.db"))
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
	svc := New(db)
	task, err := svc.Create(ctx, CreateInput{
		OwnerID: user.ID, Title: "换模型", Goal: "先整理，再继续实现",
		PromptBrief: "先整理再实现", Start: true,
		Model: "magpie/first", ReasoningEffort: "low", MaxContext: 64000, MaxOutput: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.Model != "magpie/first" || task.ReasoningEffort != "low" ||
		task.MaxContext != 64000 || task.MaxOutput != 4096 || task.PromptBrief != "先整理再实现" {
		t.Fatalf("task model fields not persisted: %+v", task)
	}
	detail, err := svc.Get(ctx, user.ID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Jobs) != 1 || detail.Jobs[0].Model != "magpie/first" ||
		detail.Jobs[0].ReasoningEffort != "low" || detail.Jobs[0].MaxContext != 64000 {
		t.Fatalf("execution segment did not inherit task model: %+v", detail.Jobs)
	}

	version := task.Version
	updated, err := svc.SetModel(ctx, user.ID, task.ID, &version, "magpie/second", "max", 128000, 8192)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Model != "magpie/second" || updated.ReasoningEffort != "max" ||
		updated.MaxContext != 128000 || updated.MaxOutput != 8192 || updated.Version != version+1 {
		t.Fatalf("model switch not persisted: %+v", updated)
	}
	if _, err := svc.SetModel(ctx, user.ID, task.ID, &version, "magpie/stale", "", 0, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale model switch must conflict, got %v", err)
	}
	detail, err = svc.Get(ctx, user.ID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Jobs[0].Model != "magpie/second" || detail.Jobs[0].MaxOutput != 8192 {
		t.Fatalf("queued segment not updated: %+v", detail.Jobs[0])
	}
}

func TestPromptBriefDefaultsFromGoal(t *testing.T) {
	ctx := context.Background()
	db, err := store.Connect(ctx, filepath.Join(t.TempDir(), "brief.db"))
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
	task, err := New(db).Create(ctx, CreateInput{
		OwnerID: user.ID, Title: "标题", Goal: "把这段提示词压缩成简介", Profile: store.WorkTaskProfileRead,
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.PromptBrief != "把这段提示词压缩成简介" {
		t.Fatalf("prompt brief=%q", task.PromptBrief)
	}
}

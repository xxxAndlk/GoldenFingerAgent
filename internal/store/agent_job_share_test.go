package store_test

import (
	"context"
	"testing"
	"time"

	"goldenfinger/agent/internal/store"
)

func TestAgentJobShareRoundTripAndOwnerScope(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	repos := store.NewRepos(db)
	u := superAgentUser(t, repos, "share-user")
	other := superAgentUser(t, repos, "other-user")
	now := time.Now()
	job := &store.AgentJob{
		ID: "job-share", OwnerUserID: u.ID, AgentID: "pi", Task: "task",
		Model:  "opendesign/deepseek-v4.1-flash",
		Status: store.AgentJobQueued, IdempotencyKey: "share-1", CreatedAt: now, UpdatedAt: now,
	}
	if err := repos.AgentJobs.Create(ctx, job); err != nil {
		t.Fatal(err)
	}
	want := store.AgentJobShare{Skills: []string{"review"}, MCPServers: []string{"docs"}}
	if err := repos.AgentJobs.SetShare(ctx, u.ID, job.ID, want, now); err != nil {
		t.Fatal(err)
	}
	got, err := repos.AgentJobs.GetShare(ctx, u.ID, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Skills) != 1 || got.Skills[0] != "review" || len(got.MCPServers) != 1 || got.MCPServers[0] != "docs" {
		t.Fatalf("got=%+v", got)
	}
	if otherGot, err := repos.AgentJobs.GetShare(ctx, other.ID, job.ID); err != nil || !otherGot.Empty() {
		t.Fatalf("cross-owner share leaked: %+v err=%v", otherGot, err)
	}
	stored, err := repos.AgentJobs.Get(ctx, u.ID, job.ID)
	if err != nil || stored.Model != "opendesign/deepseek-v4.1-flash" {
		t.Fatalf("model not persisted: %+v err=%v", stored, err)
	}
}

func TestAgentJobExternalSessionRoundTripAndPreservesShare(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	repos := store.NewRepos(db)
	u := superAgentUser(t, repos, "session-user")
	now := time.Now()
	job := &store.AgentJob{
		ID: "job-session", OwnerUserID: u.ID, AgentID: "pi", Task: "task",
		Status: store.AgentJobQueued, IdempotencyKey: "session-1", CreatedAt: now, UpdatedAt: now,
	}
	if err := repos.AgentJobs.Create(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := repos.AgentJobs.SetShare(ctx, u.ID, job.ID, store.AgentJobShare{Skills: []string{"review"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := repos.AgentJobs.SetExternalSession(ctx, u.ID, job.ID, "sess-1", now); err != nil {
		t.Fatal(err)
	}
	got, err := repos.AgentJobs.GetExternalSession(ctx, u.ID, job.ID)
	if err != nil || got != "sess-1" {
		t.Fatalf("session=%q err=%v", got, err)
	}
	share, err := repos.AgentJobs.GetShare(ctx, u.ID, job.ID)
	if err != nil || len(share.Skills) != 1 || share.Skills[0] != "review" {
		t.Fatalf("share lost: %+v err=%v", share, err)
	}
	if got, err := repos.AgentJobs.GetExternalSession(ctx, "other", job.ID); err != nil || got != "" {
		t.Fatalf("cross-owner session leaked: %q err=%v", got, err)
	}
}

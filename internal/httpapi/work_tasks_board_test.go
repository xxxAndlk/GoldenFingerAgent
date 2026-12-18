package httpapi

import (
	"testing"

	"goldenfinger/agent/internal/settings"
	"goldenfinger/agent/internal/store"
)

func TestBoardWorkStateUsesWaitingAndJobStatus(t *testing.T) {
	cases := map[string]string{
		store.WorkTaskActive:        "执行中",
		store.WorkTaskQueued:        "排队中",
		store.WorkTaskWaitingUser:   "等待你补充",
		store.WorkTaskPendingAccept: "待验收",
		store.WorkTaskPaused:        "已暂停",
	}
	for status, want := range cases {
		if got := boardWorkState(status, store.AgentJobRunning, store.WaitingNone); got != want {
			t.Fatalf("boardWorkState(%s)=%s want %s", status, got, want)
		}
	}
	if got := boardWorkState(store.WorkTaskActive, store.AgentJobRunning, store.WaitingUser); got != "等待处理" {
		t.Fatalf("waiting state=%s", got)
	}
}

func TestPickBoardJobPrefersRunningExternalAgent(t *testing.T) {
	task := store.WorkTask{CurrentJobID: "primary"}
	jobs := []store.AgentJob{
		{ID: "primary", AgentID: store.AgentIDSuperAgent, Status: store.AgentJobRunning},
		{ID: "external", AgentID: "claude-code", Status: store.AgentJobRunning},
	}
	got := pickBoardJob(task, jobs)
	if got == nil || got.ID != "external" {
		t.Fatalf("picked=%+v", got)
	}
}

func TestBoardAgentSessionDistinguishesWorkerAndExternal(t *testing.T) {
	task := store.WorkTask{CurrentSessionID: "worker-session", ExternalAgentID: "claude-code", ExternalSessionID: "ext-session"}
	job := &store.AgentJob{AgentID: "claude-code", SessionID: "ext-session"}
	agentID, sessionID, kind := boardAgentSession(task, job)
	if agentID != "claude-code" || sessionID != "ext-session" || kind != "external" {
		t.Fatalf("external=%s/%s/%s", agentID, sessionID, kind)
	}
	agentID, sessionID, kind = boardAgentSession(task, &store.AgentJob{AgentID: store.AgentIDSuperAgent})
	if agentID != store.AgentIDSuperAgent || sessionID != "worker-session" || kind != "worker" {
		t.Fatalf("worker=%s/%s/%s", agentID, sessionID, kind)
	}
}

func TestBoardModelOptionsPrefersTaskOverride(t *testing.T) {
	s := &Server{}
	task := store.WorkTask{
		Model: "magpie/next", ReasoningEffort: "max",
		MaxContext: 128000, MaxOutput: 8192,
	}
	job := &store.AgentJob{Model: "magpie/old", ReasoningEffort: "low", MaxContext: 64000}
	model, effort, context, output := s.boardModelOptions(store.AgentIDSuperAgent, task, job,
		settings.LLM{Model: "magpie/global", ReasoningEffort: "high", MaxContext: 32000, MaxOutput: 4096})
	if model != "magpie/next" || effort != "max" || context != 128000 || output != 8192 {
		t.Fatalf("task override not used: %s/%s/%d/%d", model, effort, context, output)
	}
	// 未设置任务级模型时，Super-agent 仍沿用金手指当前配置。
	model, effort, context, output = s.boardModelOptions(store.AgentIDSuperAgent, store.WorkTask{}, nil,
		settings.LLM{Model: "magpie/global", ReasoningEffort: "high", MaxContext: 32000, MaxOutput: 4096})
	if model != "magpie/global" || effort != "high" || context != 32000 || output != 4096 {
		t.Fatalf("global fallback broken: %s/%s/%d/%d", model, effort, context, output)
	}
}

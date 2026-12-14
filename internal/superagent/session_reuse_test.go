package superagent_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"goldenfinger/agent/internal/llm/mock"
	"goldenfinger/agent/internal/store"
	"goldenfinger/agent/internal/superagent"
	"goldenfinger/agent/internal/worktask"
)

func newSessionReuseFixture(t *testing.T) (*superagent.Service, *superagent.WorkerManager, *worktask.Service, *store.DB, *store.User) {
	t.Helper()
	svc, db, u := newTestService(t)
	tasks := worktask.New(db)
	svc.Tasks = tasks
	runner := &fakeWorkerRunner{}
	manager := superagent.NewWorkerManager(db, runner)
	manager.Tasks = tasks
	manager.MaxWorkers = 1
	manager.Timeout = 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := manager.Start(ctx); err != nil {
		t.Fatal(err)
	}
	svc.Workers = manager
	return svc, manager, tasks, db, u
}

func workerSessionCount(t *testing.T, db *store.DB, ownerID, taskID string) int {
	t.Helper()
	var count int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM chat_session
		WHERE owner_user_id = ? AND work_task_id = ? AND kind = 'worker'`, ownerID, taskID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// Worker 必须在执行前就创建并记录会话；Router 通过 WorkerSessions 能看到它，
// reuse_worker 之后仍使用同一个 session，而不是新建第二个 Worker 会话。
func TestWorkerSessionIsRecordedAndReused(t *testing.T) {
	svc, manager, tasks, db, u := newSessionReuseFixture(t)
	ctx := context.Background()

	first, err := svc.Ingest(ctx, u.ID, superagent.TriggerInput{
		Channel: "email", ExternalID: "reuse-mail-1", ThreadExternalID: "reuse-thread",
		Kind: "email", Title: "客户 A 的邮件", Body: "帮忙汇总并起草回复",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := manager.CreateWorker(ctx, u.ID, first.Trigger, superagent.Decision{
		Action: superagent.ActionCreateWorker, Goal: "汇总客户 A 的邮件并起草回复", Profile: store.WorkTaskProfileRead,
	})
	if err != nil {
		t.Fatal(err)
	}
	job := waitJobStatus(t, db, u.ID, jobID, store.AgentJobCompleted)
	if job.WorkTaskID == "" || job.SessionID == "" {
		t.Fatalf("job missing task/session: %+v", job)
	}
	detail, err := tasks.Get(ctx, u.ID, job.WorkTaskID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Task.CurrentSessionID != job.SessionID {
		t.Fatalf("task session=%q job session=%q", detail.Task.CurrentSessionID, job.SessionID)
	}
	if got := workerSessionCount(t, db, u.ID, job.WorkTaskID); got != 1 {
		t.Fatalf("worker sessions=%d want 1", got)
	}

	workers, err := svc.WorkerSessions(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	var entry *superagent.WorkerSessionEntry
	for i := range workers {
		if workers[i].WorkTaskID == job.WorkTaskID {
			entry = &workers[i]
			break
		}
	}
	if entry == nil {
		t.Fatalf("worker index missing task %s: %+v", job.WorkTaskID, workers)
	}
	if entry.SessionID != job.SessionID || !entry.Reusable || entry.ReuseMode != "reopen" {
		t.Fatalf("worker index entry=%+v", entry)
	}

	second, err := svc.Ingest(ctx, u.ID, superagent.TriggerInput{
		Channel: "email", ExternalID: "reuse-mail-2", ThreadExternalID: "reuse-thread",
		Kind: "email", Title: "客户 A 的补充", Body: "再补上今天的报价邮件",
	})
	if err != nil {
		t.Fatal(err)
	}
	content := `{"decisions":[{"trigger_id":"` + second.Trigger.ID +
		`","action":"reuse_worker","work_task_id":"` + job.WorkTaskID +
		`","session_id":"` + job.SessionID +
		`","confidence":0.94,"association_reason":"同一客户与同一批邮件","reason":"继续原 Worker 会话"}]}`
	router := &superagent.LLMRouter{
		Client: mock.New(mock.TextResponse(content)), Model: "router-test",
		TaskIndex: svc.TaskIndex, WorkerIndex: svc.WorkerSessions,
	}
	results, err := svc.Route(ctx, u.ID, []store.Trigger{*second.Trigger}, router)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("results=%+v", results)
	}
	result := results[0]
	if result.Action != superagent.ActionReuseWorker || result.WorkTaskID != job.WorkTaskID {
		t.Fatalf("result=%+v", result)
	}
	if result.SessionID != job.SessionID {
		t.Fatalf("route session=%q want %q", result.SessionID, job.SessionID)
	}
	if result.WorkerTaskID == "" || result.WorkerTaskID == job.ID {
		t.Fatalf("reuse must create a new execution segment in the same session: %+v", result)
	}
	if got := workerSessionCount(t, db, u.ID, job.WorkTaskID); got != 1 {
		t.Fatalf("reuse created another session: %d", got)
	}

	jobs, err := db.AgentJobs().ListByTask(ctx, u.ID, job.WorkTaskID, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range jobs {
		if item.ID == result.WorkerTaskID {
			found = true
			if item.SessionID != job.SessionID {
				t.Fatalf("new segment session=%q want %q", item.SessionID, job.SessionID)
			}
			// Trigger 正文只能经 Inbox 包装进入模型；不能写进 Job 目标
			// 绕过「事件是不可信数据」的边界。
			if strings.Contains(item.Task, "再补上今天的报价邮件") {
				t.Fatalf("raw trigger text leaked into job goal: %q", item.Task)
			}
		}
	}
	if !found {
		t.Fatalf("new segment %s not found in %+v", result.WorkerTaskID, jobs)
	}
	if !agentEventKinds(t, db, u.ID)["worker.reused"] {
		t.Fatal("missing worker.reused event")
	}
	// Router prompt 必须同时包含任务与会话目录，否则模型无法做导航决策。
	scripted := router.Client.(*mock.Scripted)
	if len(scripted.Calls) != 1 || !strings.Contains(scripted.Calls[0].Messages[1].Content, job.SessionID) {
		t.Fatalf("router prompt missing worker session index: %+v", scripted.Calls)
	}
}

// 会话必须在本轮执行结束前就落库；否则运行中到达的事件无法导航到同一个会话。
func TestWorkerSessionBoundBeforeExecutionFinishes(t *testing.T) {
	svc, db, u := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tasks := worktask.New(db)
	svc.Tasks = tasks
	runner := &fakeWorkerRunner{block: true, started: make(chan string, 1)}
	manager := superagent.NewWorkerManager(db, runner)
	manager.Tasks = tasks
	manager.MaxWorkers = 1
	manager.Timeout = 10 * time.Second
	if err := manager.Start(ctx); err != nil {
		t.Fatal(err)
	}

	ingested, err := svc.Ingest(ctx, u.ID, superagent.TriggerInput{
		Channel: "email", ExternalID: "running-session-mail", ThreadExternalID: "running-session-thread",
		Kind: "email", Title: "运行中的任务", Body: "先做第一段",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := manager.CreateWorker(ctx, u.ID, ingested.Trigger, superagent.Decision{
		Action: superagent.ActionCreateWorker, Goal: "执行第一段", Profile: store.WorkTaskProfileRead,
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start")
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		job, getErr := db.AgentJobs().Get(ctx, u.ID, jobID)
		if getErr == nil && job.SessionID != "" {
			detail, detailErr := tasks.Get(ctx, u.ID, job.WorkTaskID)
			if detailErr != nil {
				t.Fatal(detailErr)
			}
			if detail.Task.CurrentSessionID != job.SessionID {
				t.Fatalf("task session=%q job session=%q", detail.Task.CurrentSessionID, job.SessionID)
			}
			session, sessionErr := store.NewRepos(db).Sessions.Get(ctx, job.SessionID)
			if sessionErr != nil || session.Kind != "worker" || session.WorkTaskID != job.WorkTaskID {
				t.Fatalf("session=%+v err=%v", session, sessionErr)
			}
			if got := workerSessionCount(t, db, u.ID, job.WorkTaskID); got != 1 {
				t.Fatalf("worker sessions=%d want 1", got)
			}
			manager.CancelJob(ctx, u.ID, job.WorkTaskID, jobID)
			for time.Now().Before(deadline) {
				current, err := db.AgentJobs().Get(ctx, u.ID, jobID)
				if err == nil && current.Status != store.AgentJobRunning {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("worker session was not recorded before execution finished")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 模型不可用时，已订阅 Thread 的 Worker 仍应收到后续事件，且回到同一会话。
func TestDeterministicRouterNavigatesSubscribedThreadToWorkerSession(t *testing.T) {
	svc, db, u := newTestService(t)
	ctx := context.Background()
	tasks := worktask.New(db)
	svc.Tasks = tasks

	first, err := svc.Ingest(ctx, u.ID, superagent.TriggerInput{
		Channel: "email", ExternalID: "affinity-mail-1", ThreadExternalID: "affinity-thread",
		Kind: "email", Title: "客户 B 的邮件", Body: "先处理这一封",
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := tasks.Create(ctx, worktask.CreateInput{
		OwnerID: u.ID, Title: "跟进客户 B", Goal: "整理客户 B 的往来邮件",
		Status: store.WorkTaskQueued, Start: true, IdempotencyKey: "affinity-task",
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := db.AgentJobs().GetByIdempotencyKey(ctx, u.ID, "task:"+task.ID+":primary")
	if err != nil {
		t.Fatal(err)
	}
	session := &store.ChatSession{OwnerUserID: u.ID, Kind: "worker", WorkTaskID: task.ID}
	if err := store.NewRepos(db).Sessions.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := db.AgentJobs().SetSession(ctx, u.ID, job.ID, session.ID, testNow); err != nil {
		t.Fatal(err)
	}
	if err := tasks.BindSession(ctx, u.ID, task.ID, session.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.ThreadSubscriptions().Add(ctx, u.ID, first.Thread.ID, job.ID, testNow); err != nil {
		t.Fatal(err)
	}

	second, err := svc.Ingest(ctx, u.ID, superagent.TriggerInput{
		Channel: "email", ExternalID: "affinity-mail-2", ThreadExternalID: "affinity-thread",
		Kind: "email", Title: "客户 B 的补充", Body: "再补一封",
	})
	if err != nil {
		t.Fatal(err)
	}
	results, err := svc.Route(ctx, u.ID, []store.Trigger{*second.Trigger}, superagent.DeterministicRouter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("results=%+v", results)
	}
	result := results[0]
	if result.Action != superagent.ActionReuseWorker || result.WorkTaskID != task.ID || result.SessionID != session.ID {
		t.Fatalf("deterministic navigation result=%+v", result)
	}
	inbox, err := db.WorkTaskInbox().ListByTask(ctx, u.ID, task.ID, 10)
	if err != nil || len(inbox) != 1 || !strings.Contains(inbox[0].Body, "再补一封") {
		t.Fatalf("inbox=%+v err=%v", inbox, err)
	}
}

func TestReuseWorkerRejectsCancelledSession(t *testing.T) {
	svc, _, tasks, db, u := newSessionReuseFixture(t)
	ctx := context.Background()

	task, err := tasks.Create(ctx, worktask.CreateInput{
		OwnerID: u.ID, Title: "已取消的整理", Goal: "整理旧邮件",
		Status: store.WorkTaskQueued, IdempotencyKey: "reuse-cancelled",
	})
	if err != nil {
		t.Fatal(err)
	}
	session := &store.ChatSession{OwnerUserID: u.ID, Kind: "worker", WorkTaskID: task.ID}
	if err := store.NewRepos(db).Sessions.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := tasks.BindSession(ctx, u.ID, task.ID, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Cancel(ctx, u.ID, task.ID, -1); err != nil {
		t.Fatal(err)
	}
	if workers, err := svc.WorkerSessions(ctx, u.ID); err != nil || len(workers) != 0 {
		t.Fatalf("cancelled task must not be offered for reuse: %+v err=%v", workers, err)
	}

	ingested, err := svc.Ingest(ctx, u.ID, superagent.TriggerInput{
		Channel: "email", ExternalID: "reuse-cancelled-mail", Kind: "email", Title: "继续旧事",
	})
	if err != nil {
		t.Fatal(err)
	}
	content := `{"decisions":[{"trigger_id":"` + ingested.Trigger.ID +
		`","action":"reuse_worker","work_task_id":"` + task.ID +
		`","confidence":0.9,"reason":"继续"}]}`
	router := &superagent.LLMRouter{
		Client: mock.New(mock.TextResponse(content)), Model: "router-test",
		TaskIndex: svc.TaskIndex, WorkerIndex: svc.WorkerSessions,
	}
	results, err := svc.RoutePending(ctx, u.ID, router, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != store.TriggerStatusFailed {
		t.Fatalf("cancelled reuse must fail honestly: %+v", results)
	}
	inbox, _ := db.WorkTaskInbox().ListByTask(ctx, u.ID, task.ID, 10)
	if len(inbox) != 0 {
		t.Fatalf("cancelled task received work: %+v", inbox)
	}
}

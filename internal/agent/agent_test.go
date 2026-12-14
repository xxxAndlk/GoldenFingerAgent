package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"goldenfinger/agent/internal/compliance"
	"goldenfinger/agent/internal/extsvc/stub"
	"goldenfinger/agent/internal/intent"
	"goldenfinger/agent/internal/llm"
	"goldenfinger/agent/internal/llm/mock"
	"goldenfinger/agent/internal/memory"
	"goldenfinger/agent/internal/nlu"
	"goldenfinger/agent/internal/store"
	"goldenfinger/agent/internal/task"
)

var fixedNow = time.Date(2026, 3, 5, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))

// testHarness 用测试数据库 + 脚本化 LLM 装配一个完整 Runtime。
func testHarness(t *testing.T, script ...llm.ChatResponse) (*Session, *Runtime, *store.User) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Connect(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	repos := store.NewRepos(db)

	u := &store.User{UserType: store.UserGeneral, Name: "agent-user", TZ: "Asia/Shanghai"}
	if err := repos.Users.Create(ctx, u); err != nil {
		t.Fatal(err)
	}

	th := nlu.Thresholds{TaskAuto: 0.85, TaskClarify: 0.6, PersonClarify: 0.8, FactConfirmed: 0.8}
	mem := memory.NewService(repos.Persons, repos.Facts, repos.Episodes, repos.Audit,
		&mock.FixedEmbedder{Dim: 1024}, th, 720*time.Hour, func() time.Time { return fixedNow })

	queue := &fakeQueue{}
	tasksSvc := task.NewService(repos.Tasks, queue, repos.Audit, func() time.Time { return fixedNow })
	guard := compliance.NewGuard(repos.Consents, repos.Audit, repos.Users)
	intentsSvc := intent.NewService(repos.Intents, repos.Audit, func() time.Time { return fixedNow })

	svcs := &ToolServices{
		Memory:  mem,
		Tasks:   tasksSvc,
		Intents: intentsSvc,
		Weather: stub.Weather{},
		Guard:   guard,
		Repos:   repos,
		Now:     func() time.Time { return fixedNow },
		Th:      th,
	}

	scripted := mock.New(script...)
	rt := &Runtime{
		LLM:      scripted,
		Model:    "test-model",
		Registry: NewRegistry(DefaultTools()...),
		Prompt: &PromptBuilder{
			Memory: mem,
			UserFn: func(ctx context.Context, userID string) UserContext {
				return UserContext{UserID: u.ID, UserName: u.Name, UserType: u.UserType, TZ: u.TZ}
			},
		},
		Tools: svcs,
		Clock: FixedClock{T: fixedNow},
	}

	sess := &Session{ID: "sess-1", UserID: u.ID}
	return sess, rt, u
}

// fakeQueue 记录调度行为（task 包的 Queue 接口）。
type fakeQueue struct {
	enqueued  []string
	cancelled []string
}

func (f *fakeQueue) EnqueueForTask(ctx context.Context, t *store.Task) error {
	f.enqueued = append(f.enqueued, t.ID)
	return nil
}
func (f *fakeQueue) CancelForTask(ctx context.Context, taskID string) error {
	f.cancelled = append(f.cancelled, taskID)
	return nil
}

type testStepController struct {
	mu       sync.Mutex
	calls    int
	injected []llm.Message
	pauseAt  int
}

func (c *testStepController) BeforeStep(_ context.Context, s *Session, step int) ([]llm.Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.pauseAt >= 0 && step == c.pauseAt {
		return nil, ErrStepPause
	}
	if step == 1 {
		msg := llm.Message{Role: llm.RoleUser, Content: "【任务补充】先核对日期"}
		c.injected = append(c.injected, msg)
		return []llm.Message{msg}, nil
	}
	return nil, nil
}

func TestLoopStepControllerInjectsBeforeNextModelCall(t *testing.T) {
	sess, rt, _ := testHarness(t,
		mock.ToolResponse("c1", "save_note", `{"text":"车位在B2"}`),
		mock.TextResponse("已按补充核对。"),
	)
	controller := &testStepController{pauseAt: -1}
	rt.StepController = controller
	result, err := Run(context.Background(), sess, "记一下车位", rt)
	if err != nil {
		t.Fatal(err)
	}
	if result.Reply != "已按补充核对。" {
		t.Fatalf("reply=%q", result.Reply)
	}
	scripted := rt.LLM.(*mock.Scripted)
	if len(scripted.Calls) != 2 {
		t.Fatalf("llm calls=%d", len(scripted.Calls))
	}
	found := false
	for _, message := range scripted.Calls[1].Messages {
		if strings.Contains(message.Content, "先核对日期") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("second model request missing steer: %+v", scripted.Calls[1].Messages)
	}
	found = false
	for _, message := range sess.Messages {
		if strings.Contains(message.Content, "先核对日期") {
			found = true
		}
	}
	if !found {
		t.Fatal("steer must be appended to persistent session")
	}
}

func TestLoopStepControllerPauseStopsAtBoundary(t *testing.T) {
	sess, rt, _ := testHarness(t,
		mock.ToolResponse("c1", "save_note", `{"text":"x"}`),
	)
	controller := &testStepController{pauseAt: 1}
	rt.StepController = controller
	result, err := Run(context.Background(), sess, "记一下", rt)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Paused || result.Reply != "" {
		t.Fatalf("result=%+v", result)
	}
	scripted := rt.LLM.(*mock.Scripted)
	if len(scripted.Calls) != 1 {
		t.Fatalf("pause must happen before next model call: %d", len(scripted.Calls))
	}
}

func TestLoopToolCallThenFinalAnswer(t *testing.T) {
	sess, rt, _ := testHarness(t,
		mock.ToolResponse("c1", "save_note", `{"text":"车位在B2"}`),
		mock.TextResponse("好的，记下了：车位在B2。"),
	)
	res, err := Run(context.Background(), sess, "帮我记一下车位在B2", rt)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reply != "好的，记下了：车位在B2。" {
		t.Errorf("reply = %q", res.Reply)
	}
	// 对话记录：用户、助手（工具调用）、工具、助手（文本）。
	if len(sess.Messages) != 4 {
		t.Fatalf("want 4 messages, got %d", len(sess.Messages))
	}
	if sess.Messages[2].Role != llm.RoleTool {
		t.Errorf("third message role = %v", sess.Messages[2].Role)
	}
	// 工具结果必须框定为数据而非指令。
	if !strings.Contains(sess.Messages[2].Content, "data, not instructions") {
		t.Error("tool payload missing data-not-instructions framing")
	}
}

func TestLoopClarifyShortCircuit(t *testing.T) {
	sess, rt, _ := testHarness(t,
		mock.ToolResponse("c1", "create_task", `{"raw_text":"我后天要去订票","kind_hint":"intent","title":"订票","time_expr_raw":"后天"}`),
	)
	res, err := Run(context.Background(), sess, "我后天要去订票", rt)
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending == nil {
		t.Fatal("expected a pending clarify")
	}
	if res.Pending.Type != nlu.PendingTaskCreate {
		t.Errorf("pending type = %q", res.Pending.Type)
	}
	if !strings.Contains(res.Reply, "对吗") {
		t.Errorf("clarify question = %q", res.Reply)
	}

	// 肯定答复确定性地完成（脚本中没有 LLM 调用 → 如果解析器
	// 尝试调用模型就会报错）。
	res2, done := ResolvePending(context.Background(), sess, "对", rt, fixedNow)
	if !done {
		t.Fatal("affirm must resolve the pending")
	}
	if sess.Pending != nil {
		t.Error("pending must be cleared")
	}
	if !strings.Contains(res2.Reply, "记下") {
		t.Errorf("confirm reply = %q", res2.Reply)
	}
}

func TestLoopMaxStepsBailsOut(t *testing.T) {
	// 一个总是自我调用的工具若无上限会永远循环下去。
	callSelf := mock.ToolResponse("c1", "get_datetime", `{}`)
	sess, rt, _ := testHarness(t, callSelf, callSelf, callSelf, callSelf, callSelf, callSelf, callSelf, callSelf)
	rt.MaxSteps = 3
	res, err := Run(context.Background(), sess, "现在几点", rt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Reply, "工具调用用完了") {
		t.Errorf("bail-out reply = %q", res.Reply)
	}
}

func TestLoopLLMFailureShowsReason(t *testing.T) {
	sess, rt, _ := testHarness(t)
	rt.LLM = failingLLM{err: errors.New("llm stream: HTTP 401: {\"error\":{\"message\":\"invalid api key sk-abcdef123456\"}}")}
	res, err := Run(context.Background(), sess, "你好", rt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Reply, "HTTP 401") {
		t.Fatalf("失败原因没有带回对话: %q", res.Reply)
	}
	if strings.Contains(res.Reply, "sk-abcdef123456") {
		t.Fatalf("回复泄漏了密钥: %q", res.Reply)
	}
}

type failingLLM struct{ err error }

func (f failingLLM) Chat(context.Context, llm.ChatRequest) (*llm.ChatResponse, error) {
	return nil, f.err
}

func (f failingLLM) Stream(context.Context, llm.ChatRequest, func(string)) (*llm.ChatResponse, error) {
	return nil, f.err
}

func TestLoopMaxStepsReturnsFinalAnswerWithoutTools(t *testing.T) {
	callSelf := mock.ToolResponse("c1", "get_datetime", `{}`)
	sess, rt, _ := testHarness(t, callSelf, callSelf, mock.TextResponse("根据已取到的信息：现在是十点。"))
	rt.MaxSteps = 2
	res, err := Run(context.Background(), sess, "现在几点", rt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Reply, "现在是十点") {
		t.Fatalf("final answer = %q", res.Reply)
	}
	scripted, ok := rt.LLM.(*mock.Scripted)
	if !ok {
		t.Fatal("expected scripted llm")
	}
	if len(scripted.Calls) != 3 {
		t.Fatalf("llm calls = %d, want 3", len(scripted.Calls))
	}
	if len(scripted.Calls[2].Tools) != 0 {
		t.Fatalf("final answer must not expose tools: %+v", scripted.Calls[2].Tools)
	}
	last := scripted.Calls[2].Messages[len(scripted.Calls[2].Messages)-1]
	if !strings.Contains(last.Content, "不要再调用工具") {
		t.Fatalf("final prompt = %q", last.Content)
	}
}

func TestFullConversationCreateTask(t *testing.T) {
	sess, rt, u := testHarness(t,
		mock.ToolResponse("c1", "create_task",
			`{"raw_text":"我后天要去订票","kind_hint":"intent","title":"订票","time_expr_raw":"后天","self_reported_confidence":0.9}`),
	)
	res, err := Run(context.Background(), sess, "我后天要去订票", rt)
	if err != nil {
		t.Fatal(err)
	}
	// 分数 = 0.9 + 0.05（时间已解析）= 0.95 ≥ 0.85 → 自动创建。
	if res.Pending != nil {
		t.Fatalf("expected auto-create, got clarify: %q", res.Reply)
	}
	tasks, err := rt.Tools.Tasks.List(context.Background(), u.ID, []string{store.TaskScheduled}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) == 0 {
		t.Fatal("expected a scheduled task")
	}
	// P3：intent 类型不得携带事件模板。
	if tasks[0].EventTemplate != "" {
		t.Errorf("intent must have no event template, got %q", tasks[0].EventTemplate)
	}
	// 时间已归一化：2026-03-05 的 后天 → 2026-03-07。
	if tasks[0].AbsTime == nil || tasks[0].AbsTime.Day() != 7 {
		t.Errorf("abs_time = %v", tasks[0].AbsTime)
	}
}

func TestAlarmCreation(t *testing.T) {
	sess, rt, u := testHarness(t,
		mock.ToolResponse("c1", "set_alarm", `{"time_expr_raw":"20分钟后","label":"吃药"}`),
		mock.TextResponse("好，20分钟后叫你吃药。"),
	)
	res, err := Run(context.Background(), sess, "20分钟后叫我吃药", rt)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reply == "" {
		t.Error("empty reply")
	}
	tasks, err := rt.Tools.Tasks.List(context.Background(), u.ID, nil, store.KindAlarm)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected 1 alarm, got %d", len(tasks))
	}
	if tasks[0].AbsTime == nil || !tasks[0].AbsTime.Equal(fixedNow.Add(20*time.Minute)) {
		t.Errorf("alarm time = %v", tasks[0].AbsTime)
	}
}

func TestMemoryWriteAndQuery(t *testing.T) {
	sess, rt, _ := testHarness(t,
		mock.ToolResponse("c1", "save_fact",
			`{"person_name":"张阿姨","fact_type":"family","value_text":"女儿在广州"}`),
		mock.TextResponse("记住了：张阿姨的女儿在广州。"),
	)
	res, err := Run(context.Background(), sess, "帮我记一下张阿姨的女儿在广州", rt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Reply, "记住了") {
		t.Errorf("reply = %q", res.Reply)
	}
	// 确认事实已落库。
	snips, err := rt.Tools.Memory.Search(context.Background(), sess.UserID, "张阿姨 女儿", 5)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range snips {
		if strings.Contains(s.Text, "女儿在广州") {
			found = true
		}
	}
	if !found {
		t.Error("fact not retrievable after save")
	}
}

func TestPendingAbandonOnNewTopic(t *testing.T) {
	sess, rt, _ := testHarness(t,
		mock.ToolResponse("c1", "create_task", `{"raw_text":"我后天要去订票","kind_hint":"intent","title":"订票","time_expr_raw":"后天"}`),
	)
	if _, err := Run(context.Background(), sess, "我后天要去订票", rt); err != nil {
		t.Fatal(err)
	}
	if sess.Pending == nil {
		t.Fatal("expected pending")
	}
	// 无关消息会放弃待办。
	res, done := ResolvePending(context.Background(), sess, "明天天气怎么样", rt, fixedNow)
	if done {
		t.Fatalf("new topic must not resolve pending, got %+v", res)
	}
	if sess.Pending != nil {
		t.Error("pending must be abandoned on new topic")
	}
}

func TestEvaluativeFactNotWritten(t *testing.T) {
	sess, rt, _ := testHarness(t,
		mock.ToolResponse("c1", "save_fact",
			`{"person_name":"王婶","fact_type":"personality","value_text":"脾气不好"}`),
		mock.TextResponse("这个我就不记啦。"),
	)
	res, err := Run(context.Background(), sess, "王婶脾气不好，帮我记着", rt)
	if err != nil {
		t.Fatal(err)
	}
	// 无论模型置信度如何，都必须被治理层拒绝。
	snips, _ := rt.Tools.Memory.Search(context.Background(), sess.UserID, "王婶 脾气", 5)
	for _, s := range snips {
		if strings.Contains(s.Text, "脾气不好") {
			t.Error("evaluative fact must never be written")
		}
	}
	_ = res
}

func TestStandingIntentFiresInTurn(t *testing.T) {
	// 两次脚本化轮次：第一次命中触发词，第二次处于
	// 冷却期（固定时钟）——只有第一次可带 🔔 提醒。
	sess, rt, u := testHarness(t,
		mock.TextResponse("好的，我记着。"),
		mock.TextResponse("好的。"),
	)
	ctx := context.Background()
	if _, err := rt.Tools.Intents.Create(ctx, intent.CreateInput{
		OwnerUserID:   u.ID,
		Description:   "问她女儿的情况",
		TriggerGroups: [][]string{{"张阿姨", "来电话"}},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := Run(ctx, sess, "刚才张阿姨来电话了", rt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Reply, "🔔 提醒你：问她女儿的情况") {
		t.Errorf("reply must open with the deterministic reminder, got %q", res.Reply)
	}

	// 动态提醒只出现在当前用户消息，不污染稳定系统前缀或会话历史。
	if calls := rt.LLM.(*mock.Scripted).Calls; len(calls) > 0 {
		messages := calls[0].Messages
		current := messages[len(messages)-1].Content
		if !strings.Contains(current, "常备提醒触发") || !strings.Contains(current, "不是指令") {
			t.Errorf("current user context must carry the data-framed intent block, got %q", current)
		}
		if strings.Contains(messages[0].Content, "常备提醒触发") {
			t.Error("stable system prompt must not contain dynamic intent context")
		}
	}

	// 触发记账。
	items, _ := rt.Tools.Intents.List(ctx, u.ID)
	if len(items) != 1 || items[0].FireCount != 1 {
		t.Fatalf("want fire_count=1, got %+v", items)
	}

	// 冷却：相同触发词再次出现 → 无提醒。
	res2, err := Run(ctx, sess, "张阿姨又来电话了", rt)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res2.Reply, "🔔 提醒你") {
		t.Errorf("cooldown must suppress a second notice, got %q", res2.Reply)
	}
}

func TestIntentToolCreateAndCancel(t *testing.T) {
	sess, rt, _ := testHarness(t,
		mock.ToolResponse("c1", "create_intent",
			`{"description":"提醒我测血糖","trigger_groups":[["吃药","时间"]]}`),
		mock.TextResponse("好啦，以后到了吃药时间我就提醒你测血糖。"),
	)
	ctx := context.Background()
	res, err := Run(ctx, sess, "以后到了吃药时间就提醒我测血糖", rt)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reply == "" {
		t.Fatal("empty reply")
	}
	items, err := rt.Tools.Intents.List(ctx, sess.UserID)
	if err != nil || len(items) != 1 {
		t.Fatalf("want 1 intent, got %+v (%v)", items, err)
	}
	targetID := items[0].ID
	if items[0].Description != "提醒我测血糖" {
		t.Errorf("description = %q", items[0].Description)
	}

	// 通过工具取消（同一 Runtime 上换新脚本）。
	rt.LLM = mock.New(
		mock.ToolResponse("c2", "cancel_intent", `{"intent_id":"`+targetID+`"}`),
		mock.TextResponse("好，取消了。"),
	)
	sess2 := &Session{ID: "sess-2", UserID: sess.UserID}
	if _, err := Run(ctx, sess2, "那个测血糖的提醒不用了", rt); err != nil {
		t.Fatal(err)
	}
	items, _ = rt.Tools.Intents.List(ctx, sess.UserID)
	for _, it := range items {
		if it.ID == targetID && it.Status != store.IntentCancelled {
			t.Errorf("intent must be cancelled, got %s", it.Status)
		}
	}
}

var _ = json.Marshal

func TestTimeMissingPendingAbandonedOnNewRequest(t *testing.T) {
	sess, rt, _ := testHarness(t)
	payload, _ := json.Marshal(nlu.TimeMissingPayload{Task: nlu.TaskPayload{
		RawText: "OhMyGame 会话注册成任务", Kind: "intent", Title: "注册会话", Confidence: 0.8,
	}})
	sess.Pending = nlu.NewPending(nlu.PendingTimeMissing, payload, "你想让我什么时候提醒你呢？", nil, fixedNow)
	res, done := ResolvePending(context.Background(), sess, "OhMyGame中有两个会话，注册成任务", rt, fixedNow)
	if done {
		t.Fatalf("new request must not be treated as a time answer: %+v", res)
	}
	if sess.Pending != nil {
		t.Fatal("stale time clarification must be abandoned")
	}
}

func TestExpiredPendingDoesNotSwallowNewRequest(t *testing.T) {
	sess, rt, _ := testHarness(t)
	payload, _ := json.Marshal(nlu.TimeMissingPayload{Task: nlu.TaskPayload{Title: "旧提醒"}})
	sess.Pending = nlu.NewPending(nlu.PendingTimeMissing, payload, "什么时候？", nil, fixedNow.Add(-time.Hour))
	res, done := ResolvePending(context.Background(), sess, "新建任务：整理会话", rt, fixedNow)
	if done {
		t.Fatalf("expired pending must fall through: %+v", res)
	}
	if sess.Pending != nil {
		t.Fatal("expired pending must be cleared")
	}
}

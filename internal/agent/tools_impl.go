package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"goldenfinger/agent/internal/device"
	"goldenfinger/agent/internal/intent"
	"goldenfinger/agent/internal/llm"
	"goldenfinger/agent/internal/memory"
	"goldenfinger/agent/internal/nlu"
	"goldenfinger/agent/internal/nlu/timecn"
	"goldenfinger/agent/internal/store"
	"goldenfinger/agent/internal/task"
)

// ---- 共享辅助函数 ----

func toolSpec(name, desc string, props map[string]any, required ...string) llm.ToolSpec {
	params := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		params["required"] = required
	}
	raw, _ := json.Marshal(params)
	return llm.ToolSpec{Name: name, Description: desc, Parameters: raw}
}

func decodeArgs(args json.RawMessage, v any) error {
	if len(args) == 0 {
		return fmt.Errorf("empty arguments")
	}
	return json.Unmarshal(args, v)
}

// parseTime 先走规则解析器，再走 LLM 回退（带硬校验）。
func parseTime(tc *ToolContext, rawExpr string, now time.Time, loc *time.Location) (timecn.TimeResult, bool) {
	if res, ok := timecn.Parse(rawExpr, now, loc); ok {
		return res, true
	}
	rt := tc.Runtime
	if rt == nil || rt.LLM == nil {
		return timecn.TimeResult{}, false
	}
	return nlu.LLMTimeFallback(context.Background(), rt.LLM, rt.Model, rawExpr, now, loc)
}

func userOf(tc *ToolContext) (*store.User, error) {
	if tc.Runtime == nil || tc.Runtime.Tools == nil {
		return nil, fmt.Errorf("runtime not wired")
	}
	return tc.Runtime.Tools.Repos.Users.Get(context.Background(), tc.Session.UserID)
}

// ---- get_datetime ----

type getDateTimeTool struct{}

func (getDateTimeTool) Spec() llm.ToolSpec {
	return toolSpec("get_datetime", "获取当前日期和时间。当用户问今天几号、现在几点，或需要确认日期时使用。", map[string]any{})
}

func (getDateTimeTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	loc := loadLocation(u.TZ)
	now := tc.Runtime.Tools.Now().In(loc)
	return ToolResult{Status: StatusOK, Data: map[string]string{
		"now":     now.Format("2006-01-02 15:04:05"),
		"weekday": now.Format("Monday"),
		"tz":      u.TZ,
	}}, nil
}

// ---- create_task ----

type createTaskArgs struct {
	RawText     string  `json:"raw_text"`
	KindHint    string  `json:"kind_hint"` // intent|fact|alarm|note
	Title       string  `json:"title"`
	TimeExprRaw string  `json:"time_expr_raw"`
	PersonName  string  `json:"person_name"`
	Confidence  float64 `json:"self_reported_confidence"` // 模型自报置信度 0~1
}

type createTaskTool struct{}

func (createTaskTool) Spec() llm.ToolSpec {
	return toolSpec("create_task", `把用户的话语变成一条个人待办/提醒/备忘，不是长期工作任务（WorkTask）。kind_hint: intent=打算做但还没做（只提醒别忘了）; fact=已经发生/已订好（会安排行程类提醒）; note=随手记。time_expr_raw 用用户原话（如"后天"）。无法确定时间时也要调用，系统会自动追问。用户说“注册成任务/交给 Worker/把某个 Agent 会话建成任务”时不要用这个工具，改用 register_work_task。`,
		map[string]any{
			"raw_text":                 map[string]any{"type": "string", "description": "用户原话"},
			"kind_hint":                map[string]any{"type": "string", "enum": []string{"intent", "fact", "alarm", "note"}},
			"title":                    map[string]any{"type": "string", "description": "简短的事项标题"},
			"time_expr_raw":            map[string]any{"type": "string", "description": "用户说的时间原话，如\"后天\"\"明早7点\""},
			"person_name":              map[string]any{"type": "string", "description": "涉及的人名，可为空"},
			"self_reported_confidence": map[string]any{"type": "number", "description": "你对这次抽取的把握，0~1"},
		}, "raw_text", "kind_hint", "title")
}

func (createTaskTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a createTaskArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	return createTaskFlow(ctx, tc, nlu.TaskPayload{
		RawText:     a.RawText,
		Kind:        a.KindHint,
		Title:       a.Title,
		TimeExprRaw: a.TimeExprRaw,
		PersonName:  a.PersonName,
		Confidence:  a.Confidence,
	}, nil)
}

// createTaskFlow 由 create_task / set_alarm 及澄清解析器共享。
// 置信度门控在此（领域术语）：≥0.85 自动（可撤销），
// 0.6–0.85 澄清，<0.6 丢弃。
func createTaskFlow(ctx context.Context, tc *ToolContext, p nlu.TaskPayload, sourceMsgID *string) (ToolResult, error) {
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	now := svcs.Now()
	loc := loadLocation(u.TZ)

	in := nlu.ScoreInput{
		LLMSelfReported: p.Confidence,
		TimeRequired:    true,
	}
	if in.LLMSelfReported == 0 {
		in.LLMSelfReported = 0.75 // 模型未自报置信度；中性基线
	}

	// 人物消歧。
	personID := ""
	if p.PersonName != "" {
		res, err := svcs.Memory.ResolvePerson(ctx, u.ID, p.PersonName)
		if err != nil {
			return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
		}
		switch {
		case res.Ambiguous:
			// 人物澄清（按策略 < person_clarify → 反问）。
			cands := make([]nlu.PersonCandidate, 0, len(res.Candidates))
			opts := make([]nlu.Option, 0, len(res.Candidates)+1)
			for _, c := range res.Candidates {
				cands = append(cands, nlu.PersonCandidate{ID: c.ID, Name: c.CanonicalName})
				opts = append(opts, nlu.Option{Label: c.CanonicalName, Ref: "person:" + c.ID})
			}
			opts = append(opts, nlu.Option{Label: "都不是", Ref: "none"})
			payload, _ := json.Marshal(nlu.PersonDisambigPayload{
				NextAction: "task_create", Task: &p, Candidates: cands,
			})
			pending := nlu.NewPending(nlu.PendingPersonDisambig, payload,
				fmt.Sprintf("你说的是哪位%s呢？", p.PersonName), opts, now)
			return ToolResult{
				Status: StatusClarify, Question: pending.Question, Pending: pending,
				Trace: fmt.Sprintf("create_task %q → person_disambig (%d 位候选)", p.Title, len(res.Candidates)),
			}, nil
		case res.NotFound:
			person, err := svcs.Memory.EnsurePerson(ctx, u.ID, p.PersonName, "")
			if err != nil {
				return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
			}
			personID = person.ID
		default:
			personID = res.Person.ID
			in.PersonResolved = true
		}
	}

	// 时间归一化（规则 → LLM 回退 → 澄清）。
	var absTime *time.Time
	timeNote := "无时间"
	if p.TimeExprRaw != "" {
		tr, ok := parseTime(tc, p.TimeExprRaw, now, loc)
		if ok {
			at := tr.Abs
			absTime = &at
			in.TimeParsed = true
			timeNote = fmt.Sprintf("%q→%s[%s]", p.TimeExprRaw, tr.Abs.In(loc).Format("01-02 15:04"), tr.Method)
			if tr.Recurrence != "" {
				p.Recurrence = tr.Recurrence // timecn 已解析出 daily@/weekly@ 周期
			}
		} else {
			timeNote = fmt.Sprintf("%q→解析失败", p.TimeExprRaw)
		}
	}
	if absTime == nil {
		// 时间缺失/无法解析 → 澄清（冻结假设）。
		payload, _ := json.Marshal(nlu.TimeMissingPayload{Task: p})
		pending := nlu.NewPending(nlu.PendingTimeMissing, payload,
			"你想让我什么时候提醒你呢？", nil, now)
		return ToolResult{
			Status: StatusClarify, Question: pending.Question, Pending: pending,
			Trace: fmt.Sprintf("create_task %q → time_missing (%s)", p.Title, timeNote),
		}, nil
	}

	score := nlu.Score(in)
	action := nlu.GateTask(score, svcs.Th)
	switch action {
	case nlu.ActionDiscard:
		owner := u.ID
		_ = svcs.Guard.Audit(ctx, &owner, "agent", "task_discard", p.Title, map[string]any{"score": score})
		return ToolResult{
			Status: StatusDiscard,
			Data:   map[string]any{"note": "信息不够确定，未创建任务。可以换个说法再试。"},
			Trace:  fmt.Sprintf("create_task %q → discarded (score %.2f < %.2f, %s)", p.Title, score, svcs.Th.TaskClarify, timeNote),
		}, nil

	case nlu.ActionClarify:
		payload, _ := json.Marshal(nlu.TaskPayload{
			RawText: p.RawText, Kind: p.Kind, Title: p.Title,
			TimeExprRaw: p.TimeExprRaw, PersonName: p.PersonName, PersonID: personID,
			Recurrence: p.Recurrence,
			Confidence: score,
		})
		abs := absTime.Format("2006-01-02 15:04")
		q := fmt.Sprintf("要记下「%s」，时间是 %s，对吗？", p.Title, abs)
		pending := nlu.NewPending(nlu.PendingTaskCreate, payload, q, nil, now)
		return ToolResult{
			Status: StatusClarify, Question: q, Pending: pending,
			Trace: fmt.Sprintf("create_task %q → clarify (score %.2f, %s)", p.Title, score, timeNote),
		}, nil

	default: // ActionAutoCreate
		return scheduleTask(ctx, tc, u, p, personID, absTime, score, sourceMsgID, true)
	}
}

// scheduleTask 持久化任务并入队（自动路径或确认路径）。
func scheduleTask(ctx context.Context, tc *ToolContext, u *store.User, p nlu.TaskPayload,
	personID string, absTime *time.Time, score float64, sourceMsgID *string, auto bool) (ToolResult, error) {
	svcs := tc.Runtime.Tools
	kind := p.Kind
	if kind == "" {
		kind = store.KindIntent
	}
	in := task.CreateInput{
		OwnerUserID: u.ID,
		Kind:        kind,
		Title:       p.Title,
		TimeExprRaw: p.TimeExprRaw,
		AbsTime:     absTime,
		Confidence:  score,
		SourceMsgID: sourceMsgID,
		Recurrence:  p.Recurrence,
		AutoAccept:  auto,
	}
	if personID != "" {
		in.LinkedPersonID = &personID
	}
	if kind == store.KindFact {
		in.EventTemplate = inferEventTemplate(p.RawText + " " + p.Title)
	}
	t, err := svcs.Tasks.Create(ctx, in)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}

	abs := ""
	if t.AbsTime != nil {
		abs = t.AbsTime.In(loadLocation(u.TZ)).Format("1月2日 15:04")
	}
	reply := fmt.Sprintf("好的，记下了：%s", p.Title)
	if abs != "" {
		reply += "，到 " + abs + " 我提醒你。"
	}
	if auto {
		reply += "（说「撤销」就可以取消）"
	}
	return ToolResult{
		Status: StatusOK,
		Data: map[string]any{
			"task_id": t.ID, "status": t.Status, "abs_time": abs, "title": p.Title,
			"reply": reply,
		},
		Cards: []Card{{
			Type: "task", Title: p.Title, Body: abs, RefID: t.ID,
			Actions: []CardAction{{Label: "完成", Verb: "done"}, {Label: "推迟", Verb: "snooze"}, {Label: "取消", Verb: "cancel"}},
		}},
		Trace: fmt.Sprintf("create_task %q → %s (score %.2f, abs=%s)", p.Title, t.Status, score, abs),
	}, nil
}

// inferEventTemplate 是廉价的关键词映射（出行/预约/服药）。
func inferEventTemplate(text string) string {
	switch {
	case strings.Contains(text, "票") || strings.Contains(text, "飞机") || strings.Contains(text, "火车") || strings.Contains(text, "出发") || strings.Contains(text, "行程"):
		return "trip"
	case strings.Contains(text, "预约") || strings.Contains(text, "挂号") || strings.Contains(text, "面试"):
		return "appointment"
	case strings.Contains(text, "吃药") || strings.Contains(text, "服药") || strings.Contains(text, "用药"):
		return "medication"
	default:
		return ""
	}
}

// ---- set_alarm ----

type setAlarmArgs struct {
	TimeExprRaw string `json:"time_expr_raw"`
	Label       string `json:"label"`
}

type setAlarmTool struct{}

func (setAlarmTool) Spec() llm.ToolSpec {
	return toolSpec("set_alarm", `设置闹钟或倒计时。time_expr_raw 用用户原话（"20分钟后""明早7点"）。`,
		map[string]any{
			"time_expr_raw": map[string]any{"type": "string"},
			"label":         map[string]any{"type": "string", "description": "闹钟要做什么，如\"吃药\""},
		}, "time_expr_raw", "label")
}

func (setAlarmTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a setAlarmArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	return createTaskFlow(ctx, tc, nlu.TaskPayload{
		RawText:     a.TimeExprRaw + " " + a.Label,
		Kind:        store.KindAlarm,
		Title:       a.Label,
		TimeExprRaw: a.TimeExprRaw,
		Confidence:  0.9,
	}, nil)
}

// ---- save_note ----

type saveNoteArgs struct {
	Text string `json:"text"`
	Tags string `json:"tags"`
}

type saveNoteTool struct{}

func (saveNoteTool) Spec() llm.ToolSpec {
	return toolSpec("save_note", "保存随手记/备忘（如WiFi密码、车位）。以后可以被回忆检索。",
		map[string]any{
			"text": map[string]any{"type": "string"},
			"tags": map[string]any{"type": "string"},
		}, "text")
}

func (saveNoteTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a saveNoteArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	e, err := svcs.Memory.SaveNote(ctx, u.ID, a.Text, "", nil)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	return ToolResult{
		Status: StatusOK,
		Data:   map[string]any{"episode_id": e.ID, "reply": "记下了：" + a.Text},
		Cards:  []Card{{Type: "note", Title: "随手记", Body: a.Text, RefID: e.ID}},
	}, nil
}

// ---- save_fact ----

type saveFactArgs struct {
	PersonName string `json:"person_name"`
	FactType   string `json:"fact_type"`
	ValueText  string `json:"value_text"`
}

type saveFactTool struct{}

func (saveFactTool) Spec() llm.ToolSpec {
	return toolSpec("save_fact", "把关于某个人的事实记入人物画像（如：张阿姨的女儿在上海）。只记事实，不记评价。fact_type 用小写英文类别：family/contact/address/work/school/habit/food/other。",
		map[string]any{
			"person_name": map[string]any{"type": "string"},
			"fact_type":   map[string]any{"type": "string"},
			"value_text":  map[string]any{"type": "string"},
		}, "person_name", "fact_type", "value_text")
}

func (saveFactTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a saveFactArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}

	// 人物消歧先行（与 create_task 相同流程）。
	res, err := svcs.Memory.ResolvePerson(ctx, u.ID, a.PersonName)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	if res.Ambiguous {
		cands := make([]nlu.PersonCandidate, 0, len(res.Candidates))
		opts := make([]nlu.Option, 0, len(res.Candidates)+1)
		for _, c := range res.Candidates {
			cands = append(cands, nlu.PersonCandidate{ID: c.ID, Name: c.CanonicalName})
			opts = append(opts, nlu.Option{Label: c.CanonicalName, Ref: "person:" + c.ID})
		}
		opts = append(opts, nlu.Option{Label: "都不是", Ref: "none"})
		payload, _ := json.Marshal(nlu.PersonDisambigPayload{
			NextAction: "save_fact",
			Fact: &nlu.FactPayload{
				PersonName: a.PersonName, FactType: a.FactType, ValueText: a.ValueText,
				Evaluative: nlu.IsEvaluative(a.FactType, a.ValueText),
			},
			Candidates: cands,
		})
		pending := nlu.NewPending(nlu.PendingPersonDisambig, payload,
			fmt.Sprintf("你说的是哪位%s呢？", a.PersonName), opts, svcs.Now())
		return ToolResult{Status: StatusClarify, Question: pending.Question, Pending: pending}, nil
	}

	return saveFactFlow(ctx, tc, u, nlu.FactPayload{
		PersonName: a.PersonName, FactType: a.FactType, ValueText: a.ValueText,
		Evaluative: nlu.IsEvaluative(a.FactType, a.ValueText),
		Confidence: 0.85,
	}, "")
}

// saveFactFlow 执行治理管线并把结果映射为回复。
func saveFactFlow(ctx context.Context, tc *ToolContext, u *store.User, p nlu.FactPayload, personID string) (ToolResult, error) {
	svcs := tc.Runtime.Tools
	outcome, fact, err := svcs.Memory.SaveFact(ctx, memory.SaveFactInput{
		OwnerUserID: u.ID,
		Actor:       "agent",
		PersonID:    personID,
		PersonName:  p.PersonName,
		FactType:    p.FactType,
		ValueText:   p.ValueText,
		Confidence:  p.Confidence,
		IsChildUser: u.UserType == store.UserChild,
	})
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}

	switch outcome {
	case memory.OutcomeRejected:
		return ToolResult{
			Status: StatusOK,
			Data: map[string]any{
				"reply": "这个我就不记啦，我只记实实在在的事情。还有别的要记的吗？",
				"note":  "evaluative or child-blocked fact rejected",
			},
		}, nil
	case memory.OutcomeConflict:
		return ToolResult{
			Status: StatusOK,
			Data: map[string]any{
				"reply": fmt.Sprintf("我记得关于%s的%s和这个不一样，现在改成「%s」对吗？", p.PersonName, p.FactType, p.ValueText),
				"note":  "conflict with existing confirmed fact",
			},
		}, nil
	case memory.OutcomeInferred:
		return ToolResult{
			Status: StatusOK,
			Data: map[string]any{
				"reply":   fmt.Sprintf("我先记下来了：%s。对吗？确认后我就正式记入。", p.ValueText),
				"fact_id": fact.ID, "status": fact.Status,
			},
		}, nil
	default: // 已写入 / 已更替
		reply := fmt.Sprintf("记住了：%s的%s。", p.PersonName, p.ValueText)
		if outcome == memory.OutcomeSuperseded {
			reply = fmt.Sprintf("好的，已经把%s的信息更新为：%s。", p.PersonName, p.ValueText)
		}
		return ToolResult{
			Status: StatusOK,
			Data:   map[string]any{"reply": reply, "fact_id": fact.ID, "status": fact.Status},
		}, nil
	}
}

// ---- query_person ----

type queryPersonArgs struct {
	Name string `json:"name"`
}

type queryPersonTool struct{}

func (queryPersonTool) Spec() llm.ToolSpec {
	return toolSpec("query_person", "查看某个人物画像：关于这个人的事实列表。",
		map[string]any{"name": map[string]any{"type": "string"}}, "name")
}

func (queryPersonTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a queryPersonArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	res, err := svcs.Memory.ResolvePerson(ctx, u.ID, a.Name)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	if res.NotFound {
		return ToolResult{Status: StatusOK, Data: map[string]any{"found": false}}, nil
	}
	if res.Ambiguous {
		opts := make([]nlu.Option, 0, len(res.Candidates))
		for _, c := range res.Candidates {
			opts = append(opts, nlu.Option{Label: c.CanonicalName, Ref: "person:" + c.ID})
		}
		payload, _ := json.Marshal(nlu.PersonDisambigPayload{
			NextAction: "query_person", Candidates: toCandidates(res.Candidates),
		})
		pending := nlu.NewPending(nlu.PendingPersonDisambig, payload,
			fmt.Sprintf("你说的是哪位%s呢？", a.Name), opts, svcs.Now())
		return ToolResult{Status: StatusClarify, Question: pending.Question, Pending: pending}, nil
	}
	view, err := svcs.Memory.GetPersonView(ctx, u.ID, res.Person.ID)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	return ToolResult{Status: StatusOK, Data: view}, nil
}

func toCandidates(persons []store.Person) []nlu.PersonCandidate {
	out := make([]nlu.PersonCandidate, 0, len(persons))
	for _, p := range persons {
		out = append(out, nlu.PersonCandidate{ID: p.ID, Name: p.CanonicalName})
	}
	return out
}

// ---- search_memory ----

type searchMemoryArgs struct {
	Query string `json:"query"`
}

type searchMemoryTool struct{}

func (searchMemoryTool) Spec() llm.ToolSpec {
	return toolSpec("search_memory", "搜索记忆：用户提过的事实、备忘、随口记下的事。当用户问\"我车位在哪\"\"上次说过什么\"这类问题时使用。",
		map[string]any{"query": map[string]any{"type": "string"}}, "query")
}

func (searchMemoryTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a searchMemoryArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	snips, err := svcs.Memory.Search(ctx, u.ID, a.Query, 8)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	return ToolResult{Status: StatusOK, Data: map[string]any{"results": snips}}, nil
}

// ---- forget_memory ----

type forgetArgs struct {
	PersonID   string `json:"person_id"`
	PersonName string `json:"person_name"`
	FactID     string `json:"fact_id"`
}

type forgetTool struct{}

func (forgetTool) Spec() llm.ToolSpec {
	return toolSpec("forget_memory", "遗忘记忆：删除某个人物及其全部信息，或删除一条事实。用户说\"忘了它\"\"删掉\"\"别记着了\"时使用。",
		map[string]any{
			"person_id":   map[string]any{"type": "string"},
			"person_name": map[string]any{"type": "string"},
			"fact_id":     map[string]any{"type": "string"},
		})
}

func (forgetTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a forgetArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	switch {
	case a.FactID != "":
		if err := svcs.Memory.ForgetFact(ctx, u.ID, a.FactID); err != nil {
			return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
		}
		return ToolResult{Status: StatusOK, Data: map[string]any{"reply": "删掉了，我不再记着这条。"}}, nil
	case a.PersonID != "":
		if err := svcs.Memory.ForgetPerson(ctx, u.ID, a.PersonID); err != nil {
			return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
		}
		return ToolResult{Status: StatusOK, Data: map[string]any{"reply": "好的，我把关于这个人的一切都忘掉了。"}}, nil
	case a.PersonName != "":
		res, err := svcs.Memory.ResolvePerson(ctx, u.ID, a.PersonName)
		if err != nil {
			return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
		}
		if res.Person == nil {
			return ToolResult{Status: StatusOK, Data: map[string]any{"reply": "我这边没有这个人的记录。"}}, nil
		}
		if err := svcs.Memory.ForgetPerson(ctx, u.ID, res.Person.ID); err != nil {
			return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
		}
		return ToolResult{Status: StatusOK, Data: map[string]any{"reply": "好的，我把关于这个人的一切都忘掉了。"}}, nil
	}
	return ToolResult{Status: StatusError, Data: map[string]string{"error": "person_id/person_name/fact_id 之一必填"}}, nil
}

// ---- update_task ----

type updateTaskArgs struct {
	TaskID     string `json:"task_id"`
	Action     string `json:"action"` // done|snooze|cancel
	SnoozeExpr string `json:"snooze_expr"`
}

type updateTaskTool struct{}

func (updateTaskTool) Spec() llm.ToolSpec {
	return toolSpec("update_task", "更新任务状态：action=done(完成)/cancel(取消)/snooze(推迟，给 snooze_expr 如\"半小时后\")。",
		map[string]any{
			"task_id":     map[string]any{"type": "string"},
			"action":      map[string]any{"type": "string", "enum": []string{"done", "cancel", "snooze"}},
			"snooze_expr": map[string]any{"type": "string"},
		}, "task_id", "action")
}

func (updateTaskTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a updateTaskArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	switch a.Action {
	case "done":
		err = svcs.Tasks.Done(ctx, u.ID, a.TaskID)
	case "cancel":
		err = svcs.Tasks.Cancel(ctx, u.ID, a.TaskID)
	case "snooze":
		var tr timecn.TimeResult
		var ok bool
		if a.SnoozeExpr != "" {
			tr, ok = parseTime(tc, a.SnoozeExpr, svcs.Now(), loadLocation(u.TZ))
		}
		if !ok {
			// 默认延后：30 分钟。
			tr.Abs = svcs.Now().Add(30 * time.Minute)
		}
		_, err = svcs.Tasks.Snooze(ctx, u.ID, a.TaskID, tr.Abs)
	default:
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "unknown action"}}, nil
	}
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	reply := map[string]string{"done": "好的，这条完成了。", "cancel": "好，取消了。", "snooze": "好，晚点再提醒你。"}[a.Action]
	return ToolResult{Status: StatusOK, Data: map[string]any{"reply": reply}}, nil
}

// ---- list_tasks ----

type listTasksArgs struct {
	Status string `json:"status"` // "" | pending | upcoming | done
}

type listTasksTool struct{}

func (listTasksTool) Spec() llm.ToolSpec {
	return toolSpec("list_tasks", "列出用户的任务/待办/提醒。用户问\"我今天要做什么\"\"有什么安排\"时使用。",
		map[string]any{"status": map[string]any{"type": "string", "enum": []string{"", "pending", "upcoming", "done"}}})
}

func (listTasksTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a listTasksArgs
	_ = decodeArgs(args, &a) // 空参数也可接受
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	var statuses []string
	switch a.Status {
	case "pending":
		statuses = []string{store.TaskPendingConfirm}
	case "upcoming":
		statuses = []string{store.TaskScheduled, store.TaskNotified, store.TaskSnoozed}
	case "done":
		statuses = []string{store.TaskDone}
	default:
		statuses = []string{store.TaskDraft, store.TaskPendingConfirm, store.TaskScheduled, store.TaskNotified, store.TaskSnoozed}
	}
	tasks, err := svcs.Tasks.List(ctx, u.ID, statuses, "")
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	type item struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Kind    string `json:"kind"`
		Status  string `json:"status"`
		AbsTime string `json:"abs_time,omitempty"`
	}
	items := make([]item, 0, len(tasks))
	for _, t := range tasks {
		it := item{ID: t.ID, Title: taskTitle(&t), Kind: t.Kind, Status: t.Status}
		if t.AbsTime != nil {
			it.AbsTime = t.AbsTime.In(loadLocation(u.TZ)).Format("2006-01-02 15:04")
		}
		items = append(items, it)
	}
	return ToolResult{Status: StatusOK, Data: map[string]any{"tasks": items}}, nil
}

func taskTitle(t *store.Task) string {
	var s struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(t.Schema, &s); err == nil && s.Title != "" {
		return s.Title
	}
	return t.TimeExprRaw
}

// ---- create_intent / list_intents / cancel_intent ----
// 常备意图：事件条件提醒（"当……时提醒我"）。基于时间的
// 提醒属于 create_task/set_alarm——不在这里。

type createIntentArgs struct {
	Description   string     `json:"description"`
	TriggerGroups [][]string `json:"trigger_groups"`
	MaxFires      int        `json:"max_fires"`
	CooldownHours int        `json:"cooldown_hours"`
	ExpiresInDays int        `json:"expires_in_days"`
}

type createIntentTool struct{}

func (createIntentTool) Spec() llm.ToolSpec {
	return toolSpec("create_intent", `创建"事件触发"的常备提醒：以后当某件事出现时提醒用户（如"张阿姨来电话时提醒我问她女儿"）。
trigger_groups 是"或"的条件组，组内所有词都出现在一句话里才触发：例如 [["张阿姨","来电话"],["张妈","电话"]]。
固定时间的提醒用 create_task 或 set_alarm，不要用这个。愿望/目标类（"这季度想…"）存进记忆即可。`,
		map[string]any{
			"description":     map[string]any{"type": "string", "description": "触发时要提醒用户什么，如\"问她女儿的情况\""},
			"trigger_groups":  map[string]any{"type": "array", "items": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "description": "条件组数组（或的关系），组内为且的关系"},
			"max_fires":       map[string]any{"type": "integer", "description": "最多触发几次，默认 3"},
			"cooldown_hours":  map[string]any{"type": "integer", "description": "触发后多久内不重复提醒，默认 24 小时"},
			"expires_in_days": map[string]any{"type": "integer", "description": "多少天后自动过期，默认 90"},
		}, "description", "trigger_groups")
}

func (createIntentTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a createIntentArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	it, err := svcs.Intents.Create(ctx, intent.CreateInput{
		OwnerUserID:   u.ID,
		Description:   a.Description,
		TriggerGroups: a.TriggerGroups,
		MaxFires:      a.MaxFires,
		Cooldown:      time.Duration(a.CooldownHours) * time.Hour,
		ExpiresIn:     time.Duration(a.ExpiresInDays) * 24 * time.Hour,
	})
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	return ToolResult{
		Status: StatusOK,
		Data: map[string]any{
			"intent_id":  it.ID,
			"status":     it.Status,
			"expires_at": it.ExpiresAt.Format("2006-01-02"),
			"message":    "已记下：以后" + triggerPhrase(it.TriggerGroups) + "时，我会提醒你" + it.Description + "。",
		},
	}, nil
}

// triggerPhrase 把条件组渲染为「A 且 B / C 且 D」用于确认文案。
func triggerPhrase(groups [][]string) string {
	parts := make([]string, 0, len(groups))
	for _, g := range groups {
		parts = append(parts, strings.Join(g, "且"))
	}
	return strings.Join(parts, "，或")
}

type listIntentsTool struct{}

func (listIntentsTool) Spec() llm.ToolSpec {
	return toolSpec("list_intents", "列出用户的常备提醒（\"当……时提醒我\"类）。用户问\"你都答应提醒我什么\"时使用。", map[string]any{})
}

func (listIntentsTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	items, err := svcs.Intents.List(ctx, u.ID)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	type item struct {
		ID          string     `json:"id"`
		Description string     `json:"description"`
		Triggers    [][]string `json:"trigger_groups"`
		Status      string     `json:"status"`
		FireCount   int        `json:"fire_count"`
		MaxFires    int        `json:"max_fires"`
	}
	out := make([]item, 0, len(items))
	for _, it := range items {
		out = append(out, item{ID: it.ID, Description: it.Description, Triggers: it.TriggerGroups,
			Status: it.Status, FireCount: it.FireCount, MaxFires: it.MaxFires})
	}
	return ToolResult{Status: StatusOK, Data: map[string]any{"intents": out}}, nil
}

type cancelIntentArgs struct {
	IntentID string `json:"intent_id"`
}

type cancelIntentTool struct{}

func (cancelIntentTool) Spec() llm.ToolSpec {
	return toolSpec("cancel_intent", "取消一条常备提醒（用户明确说\"不用提醒了\"\"取消那个约定\"时）。取消必须显式，不要自行推断。",
		map[string]any{"intent_id": map[string]any{"type": "string"}}, "intent_id")
}

func (cancelIntentTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a cancelIntentArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	svcs := tc.Runtime.Tools
	u, err := userOf(tc)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	if err := svcs.Intents.Cancel(ctx, u.ID, a.IntentID); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	return ToolResult{Status: StatusOK, Data: map[string]any{"message": "已取消这条常备提醒。"}}, nil
}

// ---- get_weather ----

type weatherArgs struct {
	City     string `json:"city"`
	DateExpr string `json:"date_expr"`
}

type weatherTool struct{}

func (weatherTool) Spec() llm.ToolSpec {
	return toolSpec("get_weather", "查询天气。city 为城市名（如\"北京\"）。",
		map[string]any{
			"city":      map[string]any{"type": "string"},
			"date_expr": map[string]any{"type": "string", "description": "可选：\"明天\"等"},
		}, "city")
}

func (weatherTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a weatherArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	svcs := tc.Runtime.Tools
	if a.DateExpr != "" {
		fc, err := svcs.Weather.Forecast(ctx, a.City, 3)
		if err != nil {
			return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
		}
		return ToolResult{Status: StatusOK, Data: map[string]any{"forecast": fc}}, nil
	}
	w, err := svcs.Weather.Now(ctx, a.City)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	return ToolResult{Status: StatusOK, Data: w}, nil
}

// ---- web_search / web_fetch（DeepSeek 官方工具 API） ----

type webSearchArgs struct {
	Query string `json:"query"`
	Count int    `json:"count"`
}

type webSearchTool struct{}

func (webSearchTool) Spec() llm.ToolSpec {
	return toolSpec("web_search", "使用 DeepSeek 官方搜索查询互联网最新信息。query 为 1~128 字符的搜索词，count 为返回条数（1~10，缺省 8）。需要阅读某个网页全文时再调用 web_fetch。",
		map[string]any{
			"query": map[string]any{"type": "string", "description": "搜索关键词，支持 DeepSeek 查询语法"},
			"count": map[string]any{"type": "integer", "description": "可选：返回条数 1~10，缺省 8"},
		}, "query")
}

func (webSearchTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a webSearchArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	q := strings.TrimSpace(a.Query)
	if q == "" {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "web_search: query 不能为空"}}, nil
	}
	if len([]rune(q)) > 128 {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "web_search: query 超过 128 字符上限"}}, nil
	}
	count := a.Count
	if count <= 0 {
		count = 8
	}
	if count > 10 {
		count = 10
	}
	svcs := tc.Runtime.Tools
	if svcs.Search == nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "web_search: DeepSeek 搜索服务未装配"}}, nil
	}
	results, err := svcs.Search.Search(ctx, q, count)
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	return ToolResult{Status: StatusOK, Data: map[string]any{"provider": "deepseek", "query": q, "results": results}}, nil
}

type webFetchArgs struct {
	URL string `json:"url"`
}

type webFetchTool struct{}

func (webFetchTool) Spec() llm.ToolSpec {
	return toolSpec("web_fetch", "使用 DeepSeek 官方网页抓取读取一个 http/https 页面，返回标题和 Markdown 正文。适用于阅读搜索结果或用户给出的网页链接。",
		map[string]any{"url": map[string]any{"type": "string", "description": "不含用户名密码的完整网页 URL"}}, "url")
}

func (webFetchTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a webFetchArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	if tc.Runtime == nil || tc.Runtime.Tools == nil || tc.Runtime.Tools.Fetch == nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "web_fetch: DeepSeek 抓取服务未装配"}}, nil
	}
	page, err := tc.Runtime.Tools.Fetch.Fetch(ctx, strings.TrimSpace(a.URL))
	if err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	content := page.Content
	truncated := false
	if len(content) > 50000 {
		content = truncate(content, 50000)
		truncated = true
	}
	return ToolResult{Status: StatusOK, Data: map[string]any{
		"provider": "deepseek", "url": page.URL, "title": page.Title, "content": content, "truncated": truncated,
	}}, nil
}

// ---- 设备操控工具（经 ToolServices.Device 可选注入） ----

// maxDeviceSteps 是单次操控任务允许的最大设备动作步数。
const maxDeviceSteps = 15

// deviceHubOf 取设备通道；未装配时返回 nil。
func deviceHubOf(tc *ToolContext) *device.Hub {
	if tc == nil || tc.Runtime == nil || tc.Runtime.Tools == nil {
		return nil
	}
	return tc.Runtime.Tools.Device
}

// deviceStep 递增本任务的设备动作计数；超过上限返回需要终止的人话。
func deviceStep(tc *ToolContext) (string, bool) {
	if tc.Session == nil {
		return "", true
	}
	tc.Session.DeviceSteps++
	if tc.Session.DeviceSteps > maxDeviceSteps {
		return fmt.Sprintf("我没能完成：设备操作已达 %d 步上限，请把目标拆小一点，或先确认当前屏幕再继续。", maxDeviceSteps), false
	}
	return "", true
}

// sendDevice 下发一次设备动作：计数 + [phone] 日志（动作/目标/耗时/结果）。
func sendDevice(ctx context.Context, tc *ToolContext, action string, params map[string]any, target string) (ToolResult, error) {
	if msg, ok := deviceStep(tc); !ok {
		return ToolResult{Status: StatusLimit, Data: map[string]string{"error": msg}}, nil
	}
	hub := deviceHubOf(tc)
	if hub == nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "设备未连接"}}, nil
	}
	// 安全闸：敏感页面/内容要求设备弹确认；急停期间一律拒绝。
	// 判定在 Go 侧完成，安卓端只负责确认 UI 与本地急停计时。
	if tc.Runtime.Tools.DeviceGuard != nil {
		if err := tc.Runtime.Tools.DeviceGuard.Check(ctx, hub, action, params); err != nil {
			log.Printf("[phone] action=%s target=%v blocked=%v", action, target, err)
			return ToolResult{Status: StatusError, Data: map[string]string{
				"error":   device.HumanMessage(err),
				"blocked": err.Error(),
			}}, nil
		}
	}
	start := time.Now()
	res, err := hub.Send(ctx, action, params)
	cost := time.Since(start).Round(time.Millisecond).String()
	if err != nil {
		log.Printf("[phone] action=%s target=%v cost=%s result=%v", action, target, cost, err)
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "设备执行失败：" + err.Error()}}, nil
	}
	log.Printf("[phone] action=%s target=%v cost=%s result=%v", action, target, cost, res)
	if !res.OK {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "设备执行失败：" + res.Error}}, nil
	}
	data := map[string]any{"reply": "已执行 " + action}
	if len(res.Data) > 0 {
		var extra map[string]any
		if device.DecodeResultData(res.Data, &extra) == nil && len(extra) > 0 {
			data = extra
		}
	}
	return ToolResult{Status: StatusOK, Data: data}, nil
}

// nodeIndexByText 在最近一帧里按文本/描述匹配节点（返回第一个命中）。
func nodeIndexByText(hub *device.Hub, text string) (int, bool) {
	if hub == nil {
		return 0, false
	}
	s := hub.LatestScreen()
	if s == nil {
		return 0, false
	}
	text = strings.TrimSpace(text)
	for _, n := range s.Nodes {
		if strings.TrimSpace(n.Text) == text || strings.Contains(n.Text, text) || strings.Contains(n.ContentDescription, text) {
			return n.Index, true
		}
	}
	return 0, false
}

// ---- screen_observe ----

type screenObserveTool struct{}

func (screenObserveTool) Spec() llm.ToolSpec {
	return toolSpec("screen_observe", "读取设备当前屏幕的节点树（序号/文本/描述/可点击/坐标）。执行设备操作前先调用它确认屏幕内容。",
		map[string]any{})
}

func (screenObserveTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	hub := deviceHubOf(tc)
	if hub == nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "设备未连接"}}, nil
	}
	s := hub.LatestScreen()
	if s == nil || len(s.Nodes) == 0 {
		return ToolResult{Status: StatusOK, Data: map[string]string{"text": "暂无画面，请稍候"}}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "设备 %s 屏幕（%s）：\n", s.DeviceID, s.At.In(time.Local).Format("15:04:05"))
	for _, n := range s.Nodes {
		fmt.Fprintf(&b, "[%d] %s desc=%q clickable=%v bounds=%v\n",
			n.Index, n.Text, n.ContentDescription, n.Clickable, n.Bounds)
	}
	return ToolResult{Status: StatusOK, Data: map[string]string{"text": b.String()}}, nil
}

// ---- tap / longClick ----

type tapArgs struct {
	NodeIndex *int   `json:"node_index"`
	X         *int   `json:"x"`
	Y         *int   `json:"y"`
	Text      string `json:"text,omitempty"` // 按文本定位节点（服务端匹配）
	LongPress bool   `json:"long_press,omitempty"`
}

type tapTool struct{}

func (tapTool) Spec() llm.ToolSpec {
	return toolSpec("tap", "点击设备屏幕元素：传 node_index（来自 screen_observe）或 x/y 坐标；长按设 long_press=true；也可传 text 让服务端按文本匹配。",
		map[string]any{
			"node_index": map[string]any{"type": "integer"},
			"x":          map[string]any{"type": "integer"},
			"y":          map[string]any{"type": "integer"},
			"text":       map[string]any{"type": "string"},
			"long_press": map[string]any{"type": "boolean"},
		})
}

func (tapTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a tapArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	action := "click"
	if a.NodeIndex != nil {
		params := map[string]any{"node_index": *a.NodeIndex}
		if a.LongPress {
			action, params = "longClick", map[string]any{"node_index": *a.NodeIndex}
		}
		return sendDevice(ctx, tc, action, params, fmt.Sprintf("node=%d", *a.NodeIndex))
	}
	if a.Text != "" {
		if idx, ok := nodeIndexByText(deviceHubOf(tc), a.Text); ok {
			params := map[string]any{"node_index": idx}
			if a.LongPress {
				action, params = "longClick", map[string]any{"node_index": idx}
			}
			return sendDevice(ctx, tc, action, params, fmt.Sprintf("text=%q node=%d", a.Text, idx))
		}
		return ToolResult{Status: StatusError, Data: map[string]string{"error": fmt.Sprintf("屏幕上没找到「%s」这个元素，请先 screen_observe 看看", a.Text)}}, nil
	}
	if a.X != nil && a.Y != nil {
		return sendDevice(ctx, tc, "gestureTap", map[string]any{"x": *a.X, "y": *a.Y}, fmt.Sprintf("(%d,%d)", *a.X, *a.Y))
	}
	return ToolResult{Status: StatusError, Data: map[string]string{"error": "tap 需要 node_index 或 x/y 坐标"}}, nil
}

// ---- input_text ----

type inputTextArgs struct {
	Text string `json:"text"`
}

type inputTextTool struct{}

func (inputTextTool) Spec() llm.ToolSpec {
	return toolSpec("input_text", "向当前聚焦的输入框输入文本（setText）。",
		map[string]any{"text": map[string]any{"type": "string"}}, "text")
}

func (inputTextTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a inputTextArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	if strings.TrimSpace(a.Text) == "" {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "input_text 需要非空 text"}}, nil
	}
	return sendDevice(ctx, tc, "setText", map[string]any{"text": a.Text}, truncate(a.Text, 24))
}

// ---- swipe / scroll ----

type swipeArgs struct {
	Direction  string `json:"direction"` // up|down|left|right → scrollBackward/Forward
	NodeIndex  *int   `json:"node_index"`
	X1         *int   `json:"x1"`
	Y1         *int   `json:"y1"`
	X2         *int   `json:"x2"`
	Y2         *int   `json:"y2"`
	DurationMS int    `json:"duration_ms"`
}

type swipeTool struct{}

func (swipeTool) Spec() llm.ToolSpec {
	return toolSpec("swipe", "滑动屏幕：给 x1,y1,x2,y2 则手势滑动（gestureSwipe，可带 duration_ms）；给 direction（up/down/left/right）则滚动（scrollForward/scrollBackward，可带 node_index 限定容器）。",
		map[string]any{
			"direction":   map[string]any{"type": "string"},
			"node_index":  map[string]any{"type": "integer"},
			"x1":          map[string]any{"type": "integer"},
			"y1":          map[string]any{"type": "integer"},
			"x2":          map[string]any{"type": "integer"},
			"y2":          map[string]any{"type": "integer"},
			"duration_ms": map[string]any{"type": "integer"},
		})
}

func (swipeTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a swipeArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	if a.Direction != "" {
		action := "scrollForward"
		switch a.Direction {
		case "up", "left":
			action = "scrollBackward"
		}
		params := map[string]any{"direction": a.Direction}
		if a.NodeIndex != nil {
			params["node_index"] = *a.NodeIndex
		}
		return sendDevice(ctx, tc, action, params, fmt.Sprintf("dir=%s node=%v", a.Direction, a.NodeIndex))
	}
	if a.X1 != nil && a.Y1 != nil && a.X2 != nil && a.Y2 != nil {
		params := map[string]any{
			"x1": *a.X1, "y1": *a.Y1, "x2": *a.X2, "y2": *a.Y2,
		}
		if a.DurationMS > 0 {
			params["duration_ms"] = a.DurationMS
		}
		return sendDevice(ctx, tc, "gestureSwipe", params, fmt.Sprintf("(%d,%d)->(%d,%d)", *a.X1, *a.Y1, *a.X2, *a.Y2))
	}
	return ToolResult{Status: StatusError, Data: map[string]string{"error": "swipe 需要 direction 或 x1,y1,x2,y2 坐标"}}, nil
}

// ---- back / home ----

type backArgs struct {
	Home bool `json:"home,omitempty"`
}

type backTool struct{}

func (backTool) Spec() llm.ToolSpec {
	return toolSpec("back", "返回上一页（globalBack）；设 home=true 则回到桌面（globalHome）。",
		map[string]any{"home": map[string]any{"type": "boolean"}})
}

func (backTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a backArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	action := "globalBack"
	if a.Home {
		action = "globalHome"
	}
	return sendDevice(ctx, tc, action, map[string]any{}, action)
}

// ---- open_app ----

// appNameToPackage 最小内置中文应用名→包名映射（未知应用不猜包名）。
var appNameToPackage = map[string]string{
	"微信":  "com.tencent.mm",
	"设置":  "com.android.settings",
	"电话":  "com.android.dialer",
	"相机":  "com.android.camera",
	"短信":  "com.android.messaging",
	"浏览器": "com.android.browser",
	"相册":  "com.android.gallery3d",
	"时钟":  "com.android.deskclock",
	"日历":  "com.android.calendar",
}

type openAppArgs struct {
	Package string `json:"package"`
	AppName string `json:"app_name,omitempty"`
}

type openAppTool struct{}

func (openAppTool) Spec() llm.ToolSpec {
	return toolSpec("open_app", "打开设备上的应用：传 package 包名（如 com.tencent.mm）或中文应用名（微信/设置/电话等）。不认识的应用名不要猜包名，把名字原样返回让用户确认。",
		map[string]any{
			"package":  map[string]any{"type": "string"},
			"app_name": map[string]any{"type": "string"},
		})
}

func (openAppTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a openAppArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	pkg := strings.TrimSpace(a.Package)
	if pkg == "" {
		name := strings.TrimSpace(a.AppName)
		if p, ok := appNameToPackage[name]; ok {
			pkg = p
		} else if name != "" {
			return ToolResult{Status: StatusError, Data: map[string]string{
				"error": fmt.Sprintf("我不确定「%s」对应哪个应用，请告诉我它的完整包名（例如 com.tencent.mm）", name),
			}}, nil
		}
	}
	if pkg == "" {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "open_app 需要 package 或 app_name"}}, nil
	}
	return sendDevice(ctx, tc, "openApp", map[string]any{"package": pkg}, pkg)
}

// ---- wait ----

type waitArgs struct {
	Seconds int `json:"seconds"`
}

type waitTool struct{}

func (waitTool) Spec() llm.ToolSpec {
	return toolSpec("wait", "等待若干秒让界面加载/动画结束（默认 1 秒，最长 10 秒）。",
		map[string]any{"seconds": map[string]any{"type": "integer"}})
}

func (waitTool) Execute(ctx context.Context, args json.RawMessage, tc *ToolContext) (ToolResult, error) {
	var a waitArgs
	if err := decodeArgs(args, &a); err != nil {
		return ToolResult{Status: StatusError, Data: map[string]string{"error": err.Error()}}, nil
	}
	if a.Seconds <= 0 {
		a.Seconds = 1
	}
	if a.Seconds > 10 {
		a.Seconds = 10
	}
	if msg, ok := deviceStep(tc); !ok {
		return ToolResult{Status: StatusLimit, Data: map[string]string{"error": msg}}, nil
	}
	start := time.Now()
	select {
	case <-ctx.Done():
		return ToolResult{Status: StatusError, Data: map[string]string{"error": "等待被中断"}}, nil
	case <-time.After(time.Duration(a.Seconds) * time.Second):
	}
	cost := time.Since(start).Round(time.Millisecond).String()
	log.Printf("[phone] action=wait target=%ds cost=%s result=ok", a.Seconds, cost)
	return ToolResult{Status: StatusOK, Data: map[string]string{"reply": fmt.Sprintf("已等待 %d 秒", a.Seconds)}}, nil
}

// ---- registry wiring ----

// DefaultTools 返回完整的 MVP 工具集。
func DefaultTools() []Tool {
	return []Tool{
		getDateTimeTool{},
		createTaskTool{},
		setAlarmTool{},
		saveNoteTool{},
		saveFactTool{},
		queryPersonTool{},
		searchMemoryTool{},
		forgetTool{},
		updateTaskTool{},
		listTasksTool{},
		createIntentTool{},
		listIntentsTool{},
		cancelIntentTool{},
		weatherTool{},
		webSearchTool{},
		webFetchTool{},
		screenObserveTool{},
		tapTool{},
		inputTextTool{},
		swipeTool{},
		backTool{},
		openAppTool{},
		waitTool{},
		createArtifactTool{},
	}
}

var _ = strings.Contains // 预留给未来的关键词启发式

package agenthub

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"goldenfinger/agent/internal/agent"
	"goldenfinger/agent/internal/agentsessions"
	"goldenfinger/agent/internal/store"
	"goldenfinger/agent/internal/worktask"
)

// registerWorkTaskTool 把「注册成任务」与个人提醒 create_task 分开。
// 外部 Agent 会话必须先经 list_agent_sessions 找到，再由这个工具登记成 WorkTask；
// 默认只建 draft，避免用户只说“登记”时误启动外部 Agent。
func registerWorkTaskTool(manager *Manager) hubTool {
	return hubTool{
		manager:     manager,
		name:        "register_work_task",
		description: "登记长期工作任务（WorkTask），不是提醒。来自已有 Agent 会话时先 list_agent_sessions，再传 session_id/session_ids；默认只建 draft，用户明确说开始/执行才设 start=true。不要用 create_task 登记这类任务。",
		schema:      `{"type":"object","properties":{"title":{"type":"string","description":"可选；缺省用会话标题"},"goal":{"type":"string","description":"任务要达成什么；尽量一句话"},"prompt_brief":{"type":"string","description":"可选；一句话提示词简介，显示在任务页；缺省用 goal 或会话标题"},"session_id":{"type":"string","description":"可选；list_agent_sessions 返回的单个会话 ID"},"session_ids":{"type":"array","items":{"type":"string"},"description":"可选；一次登记多个会话"},"agent_id":{"type":"string","description":"可选；ohmygame、pi、claude-code、codex；省略时自动识别"},"work_dir":{"type":"string","description":"可选；缺省用会话项目目录"},"profile":{"type":"string","enum":["read","internal","external"],"description":"权限档位，默认 read"},"start":{"type":"boolean","description":"默认 false 只登记"}},"additionalProperties":false}`,
		runTC: func(ctx context.Context, raw json.RawMessage, tc *agent.ToolContext) (any, error) {
			var args struct {
				Title       string   `json:"title"`
				Goal        string   `json:"goal"`
				PromptBrief string   `json:"prompt_brief"`
				SessionID   string   `json:"session_id"`
				SessionIDs  []string `json:"session_ids"`
				AgentID     string   `json:"agent_id"`
				WorkDir     string   `json:"work_dir"`
				Profile     string   `json:"profile"`
				Start       bool     `json:"start"`
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
			}
			if manager == nil || manager.Tasks == nil {
				return nil, errors.New("WorkTask 服务未启用")
			}
			ownerID := toolOwnerID(tc)
			if ownerID == "" {
				return nil, errors.New("缺少当前用户")
			}
			profile := strings.TrimSpace(args.Profile)
			if profile == "" {
				profile = store.WorkTaskProfileRead
			}

			ids := make([]string, 0, 1+len(args.SessionIDs))
			if id := strings.TrimSpace(args.SessionID); id != "" {
				ids = append(ids, id)
			}
			for _, id := range args.SessionIDs {
				id = strings.TrimSpace(id)
				if id == "" {
					continue
				}
				exists := false
				for _, seen := range ids {
					if seen == id {
						exists = true
						break
					}
				}
				if !exists {
					ids = append(ids, id)
				}
			}

			if len(ids) == 0 {
				task, err := manager.createWorkTask(ctx, ownerID, args.Title, args.Goal,
					args.PromptBrief, profile, "", args.WorkDir, args.Start)
				if err != nil {
					return nil, err
				}
				return map[string]any{
					"tasks": []*store.WorkTask{task}, "count": 1,
					"message": "已登记任务「" + task.Title + "」（" + task.Status + "）。",
				}, nil
			}
			if manager.Sessions == nil {
				return nil, errors.New("会话索引未启用")
			}

			type target struct {
				session *agentsessions.Session
			}
			targets := make([]target, 0, len(ids))
			for _, id := range ids {
				item, err := manager.Sessions.Get(ctx, ownerID, args.AgentID, id)
				if err != nil {
					return nil, fmt.Errorf("读取会话 %s 失败：%w", id, err)
				}
				if item == nil {
					return nil, fmt.Errorf("会话 %s 不存在或不可读", id)
				}
				targets = append(targets, target{session: item})
			}

			tasks := make([]*store.WorkTask, 0, len(targets))
			for _, target := range targets {
				item := target.session
				title := strings.TrimSpace(args.Title)
				if title == "" {
					title = "继续：" + item.Title
				} else if len(targets) > 1 {
					title += " · " + item.Title
				}
				goal := strings.TrimSpace(args.Goal)
				if goal == "" {
					goal = "继续这个外部 Agent 会话，先读取最近进展，再整理下一步可执行事项。"
				}
				workDir := strings.TrimSpace(args.WorkDir)
				if workDir == "" {
					workDir = item.Workspace
				}
				goal += "\n\n外部会话（只读数据）：" + item.AgentName + " / " + item.SessionID
				if workDir != "" {
					goal += " / " + workDir
				}
				goal += "\n读取用 read_agent_session。"
				switch {
				case profile == store.WorkTaskProfileRead:
					goal += "只读：不要启动、唤起或委派外部 Agent。"
				case item.Kind == "desktop":
					goal += "需要时用 open_agent_session；切换会话需在目标软件确认。"
				case item.Kind == "cli" && profile == store.WorkTaskProfileExternal:
					goal += "继续用 delegate_agent(agent_id=\"" + item.AgentID + "\", session_id=\"" + item.SessionID + "\", work_dir=\"" + workDir + "\")。"
				case item.Kind == "cli":
					goal += "需要 external 权限才能继续 CLI 会话。"
				}
				brief := strings.TrimSpace(args.PromptBrief)
				if brief == "" {
					brief = strings.TrimSpace(args.Goal)
				}
				if brief == "" {
					brief = item.Title
				}
				task, err := manager.createWorkTaskForAgent(ctx, ownerID, title, goal, brief,
					profile, item.AgentID, item.SessionID, workDir, args.Start)
				if err != nil {
					return nil, err
				}
				tasks = append(tasks, task)
			}
			return map[string]any{
				"tasks": tasks, "count": len(tasks),
				"message": fmt.Sprintf("已登记 %d 个任务（%s）。", len(tasks), tasks[0].Status),
			}, nil
		},
	}
}

func (manager *Manager) createWorkTask(ctx context.Context, ownerID, title, goal, promptBrief, profile, sessionID, workDir string, start bool) (*store.WorkTask, error) {
	return manager.createWorkTaskForAgent(ctx, ownerID, title, goal, promptBrief, profile, "", sessionID, workDir, start)
}

func (manager *Manager) createWorkTaskForAgent(ctx context.Context, ownerID, title, goal, promptBrief string,
	profile, externalAgentID, sessionID, workDir string, start bool) (*store.WorkTask, error) {
	title = strings.TrimSpace(title)
	goal = strings.TrimSpace(goal)
	if title == "" {
		title = goal
	}
	if title == "" {
		return nil, errors.New("任务标题或目标不能为空")
	}
	if runes := []rune(title); len(runes) > 60 {
		title = string(runes[:60]) + "…"
	}
	if runes := []rune(goal); len(runes) > 6000 {
		goal = string(runes[:6000]) + "…"
	}
	// 外部 Agent 会话按 session 登记：同一会话即使换了一种说法，也应复用
	// 同一条 WorkTask，避免重试/重启后重复注册。无会话的直接任务才按内容去重。
	seed := sessionID + "\n" + title + "\n" + goal + "\n" + profile
	if sessionID != "" {
		seed = externalAgentID + "\n" + sessionID + "\n" + profile
	}
	sum := sha256.Sum256([]byte(seed))
	status := store.WorkTaskDraft
	if start {
		status = store.WorkTaskQueued
	}
	if strings.TrimSpace(promptBrief) == "" {
		promptBrief = goal
	}
	return manager.Tasks.Create(ctx, worktask.CreateInput{
		OwnerID: ownerID, Title: title, Goal: goal,
		PromptBrief:        promptBrief,
		CompletionCriteria: "用户确认任务目标完成；若来自外部会话，下一步已在会话中明确",
		Profile:            profile, Status: status, Start: start,
		ExternalAgentID:   externalAgentID,
		ExternalSessionID: sessionID,
		IdempotencyKey:    "agent-session-task:" + fmt.Sprintf("%x", sum[:12]),
		CreatedBy:         "agent-hub",
	})
}

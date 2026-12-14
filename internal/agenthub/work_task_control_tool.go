package agenthub

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"goldenfinger/agent/internal/agent"
	"goldenfinger/agent/internal/store"
)

func listWorkTasksTool(manager *Manager) hubTool {
	return hubTool{
		manager:     manager,
		name:        "list_work_tasks",
		description: "列出当前用户的长期工作任务（WorkTask），返回 task_id、标题、状态和权限。用户问“有哪些任务/刚才登记的任务/开始哪个”时先用它；它不是个人提醒列表，也不是异步 Agent 任务列表。",
		schema:      `{"type":"object","properties":{"status":{"type":"string","description":"可选：draft/queued/active/paused/completed 等"},"limit":{"type":"integer","description":"可选，默认 30，最大 100"}},"additionalProperties":false}`,
		runTC: func(ctx context.Context, raw json.RawMessage, tc *agent.ToolContext) (any, error) {
			var args struct {
				Status string `json:"status"`
				Limit  int    `json:"limit"`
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
			limit := args.Limit
			if limit <= 0 || limit > 100 {
				limit = 30
			}
			tasks, err := manager.Tasks.List(ctx, ownerID, strings.TrimSpace(args.Status), limit)
			if err != nil {
				return nil, err
			}
			out := make([]map[string]any, 0, len(tasks))
			for _, task := range tasks {
				out = append(out, map[string]any{
					"task_id": task.ID, "title": task.Title, "status": task.Status,
					"profile": task.Profile, "updated_at": task.UpdatedAt,
				})
			}
			return map[string]any{"tasks": out, "count": len(out)}, nil
		},
	}
}

func startWorkTaskTool(manager *Manager) hubTool {
	return hubTool{
		manager:     manager,
		name:        "start_work_task",
		description: "启动一个已经登记的 WorkTask（draft 或 paused）。用户说“开始/跑起来/执行这个任务”时，先用 list_work_tasks 找到 task_id，再用这个工具真正启动；不要只说“已经启动”而没有调用工具。",
		schema:      `{"type":"object","properties":{"task_id":{"type":"string","description":"list_work_tasks 返回的 task_id"}},"required":["task_id"],"additionalProperties":false}`,
		runTC: func(ctx context.Context, raw json.RawMessage, tc *agent.ToolContext) (any, error) {
			var args struct {
				TaskID string `json:"task_id"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			if manager == nil || manager.Tasks == nil {
				return nil, errors.New("WorkTask 服务未启用")
			}
			ownerID := toolOwnerID(tc)
			if ownerID == "" {
				return nil, errors.New("缺少当前用户")
			}
			id := strings.TrimSpace(args.TaskID)
			if id == "" {
				return nil, errors.New("task_id 不能为空")
			}
			detail, err := manager.Tasks.Get(ctx, ownerID, id)
			if err != nil {
				return nil, err
			}
			if detail == nil || detail.Task == nil {
				return nil, errors.New("任务不存在")
			}
			switch detail.Task.Status {
			case store.WorkTaskQueued, store.WorkTaskActive:
				return map[string]any{
					"task_id": id, "title": detail.Task.Title, "status": detail.Task.Status,
					"message": "任务已经在排队或执行中。",
				}, nil
			}
			result, err := manager.Tasks.Resume(ctx, ownerID, id, -1)
			if err != nil {
				return nil, err
			}
			jobID := ""
			if result != nil && result.Job != nil {
				jobID = result.Job.ID
			}
			return map[string]any{
				"task_id": id, "title": result.Task.Title, "status": result.Task.Status,
				"job_id": jobID, "message": "已开始任务「" + result.Task.Title + "」。",
			}, nil
		},
	}
}

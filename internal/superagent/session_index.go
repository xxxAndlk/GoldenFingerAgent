package superagent

import (
	"context"
	"fmt"
	"strings"

	"goldenfinger/agent/internal/store"
)

// WorkerSessionEntry 是 Router 可见的可导航 Worker 会话。
//
// Worker 在这里被视为「另一个 Agent 的会话」：同一 work_task_id 对应固定
// session_id，Router 需要续做、追问或接收新事件时，应把工作交给这个会话，
// 而不是每来一条消息就新建一个 Worker。
type WorkerSessionEntry struct {
	WorkTaskID   string   `json:"work_task_id"`
	SessionID    string   `json:"session_id,omitempty"`
	WorkerTaskID string   `json:"worker_task_id,omitempty"`
	AgentID      string   `json:"agent_id,omitempty"`
	Model        string   `json:"model,omitempty"`
	Title        string   `json:"title"`
	Goal         string   `json:"goal,omitempty"`
	Status       string   `json:"status"`
	Profile      string   `json:"profile,omitempty"`
	Stage        string   `json:"stage,omitempty"`
	NextAction   string   `json:"next_action,omitempty"`
	WaitingKind  string   `json:"waiting_kind,omitempty"`
	ThreadIDs    []string `json:"thread_ids,omitempty"`
	// ReuseMode 告诉 Router 复用这个会话时服务端会做什么：
	// continue（直接续做）/ reopen（已完成，先重新打开）/ resume（失败后恢复）。
	ReuseMode  string `json:"reuse_mode,omitempty"`
	Reusable   bool   `json:"reusable"`
	LastActive string `json:"last_active_at,omitempty"`
}

// WorkerSessions 返回 Router 的 Worker 会话目录：包含活跃任务与最近结束但
// 仍可复用的任务。已取消任务不在目录里，也不能被 reuse_worker 选中。
func (s *Service) WorkerSessions(ctx context.Context, ownerID string) ([]WorkerSessionEntry, error) {
	if s.DB == nil {
		return nil, fmt.Errorf("superagent: database not configured")
	}
	repos := store.NewRepos(s.DB)
	rows, err := repos.WorkTasks.ListWorkerSessions(ctx, ownerID, 20)
	if err != nil {
		return nil, err
	}
	out := make([]WorkerSessionEntry, 0, len(rows))
	for _, row := range rows {
		entry := WorkerSessionEntry{
			WorkTaskID: row.WorkTaskID, SessionID: row.SessionID, WorkerTaskID: row.JobID,
			AgentID: row.AgentID, Model: row.Model, Title: row.Title, Goal: truncateRunes(row.Goal, 600), Status: row.Status,
			Profile: row.Profile, LastActive: row.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		}
		if live, liveErr := repos.WorkTaskLive.Get(ctx, ownerID, row.WorkTaskID); liveErr == nil {
			entry.Stage = truncateRunes(live.Stage, 200)
			entry.NextAction = truncateRunes(live.NextAction, 400)
			entry.WaitingKind = live.WaitingKind
		}
		if links, linkErr := repos.WorkTaskThreads.ListByTask(ctx, ownerID, row.WorkTaskID); linkErr == nil {
			for _, link := range links {
				entry.ThreadIDs = append(entry.ThreadIDs, link.ThreadID)
			}
		}
		entry.ReuseMode, entry.Reusable = reuseModeFor(row.Status, row.SessionID)
		out = append(out, entry)
	}
	return out, nil
}

// reuseModeFor 把任务状态映射成 Router 可执行的复用方式。
// 没有会话的任务仍可被路由（例如从未启动的 queued 任务），但不算「复用会话」。
func reuseModeFor(status, sessionID string) (string, bool) {
	if strings.TrimSpace(sessionID) == "" {
		return "", false
	}
	switch status {
	case store.WorkTaskCancelled:
		return "", false
	case store.WorkTaskCompleted, store.WorkTaskPendingAccept:
		return "reopen", true
	case store.WorkTaskFailed:
		return "resume", true
	default:
		return "continue", true
	}
}

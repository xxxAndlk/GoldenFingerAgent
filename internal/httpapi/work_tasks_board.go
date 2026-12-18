package httpapi

import (
	"net/http"
	"strings"
	"time"

	"goldenfinger/agent/internal/settings"
	"goldenfinger/agent/internal/store"
)

type workTaskBoardItem struct {
	ID              string     `json:"id"`
	Title           string     `json:"title"`
	PromptBrief     string     `json:"prompt_brief,omitempty"`
	Status          string     `json:"status"`
	Version         int        `json:"version"`
	WorkState       string     `json:"work_state"`
	Profile         string     `json:"profile"`
	AgentID         string     `json:"agent_id"`
	AgentName       string     `json:"agent_name"`
	SessionID       string     `json:"session_id"`
	SessionType     string     `json:"session_type"`
	Model           string     `json:"model"`
	ReasoningEffort string     `json:"reasoning_effort"`
	MaxContext      int        `json:"max_context"`
	MaxOutput       int        `json:"max_output"`
	JobID           string     `json:"job_id"`
	JobStatus       string     `json:"job_status"`
	Stage           string     `json:"stage"`
	WaitingKind     string     `json:"waiting_kind"`
	Summary         string     `json:"summary"`
	NextAction      string     `json:"next_action"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	HeartbeatAt     *time.Time `json:"heartbeat_at,omitempty"`
	UpdatedAt       time.Time  `json:"updated_at"`
	ElapsedSeconds  int64      `json:"elapsed_seconds"`
}

func (s *Server) handleWorkTaskBoard(w http.ResponseWriter, r *http.Request) {
	if !s.requireWorkTasks(w) {
		return
	}
	u := s.currentUser(w, r)
	if u == nil {
		return
	}
	tasks, err := s.Repos.WorkTasks.List(r.Context(), u.ID, "", 100)
	if err != nil {
		writeWorkTaskError(w, err)
		return
	}
	agentNames := map[string]string{}
	if s.Agents != nil {
		for _, agent := range s.Agents.Scan(r.Context()) {
			agentNames[agent.ID] = agent.Name
		}
	}
	settingsLLM := s.currentLLM()
	now := time.Now()
	out := make([]workTaskBoardItem, 0, len(tasks))
	for _, task := range tasks {
		if task.Status == store.WorkTaskDraft || task.Status == store.WorkTaskCompleted ||
			task.Status == store.WorkTaskCancelled {
			continue
		}
		item := workTaskBoardItem{
			ID: task.ID, Title: task.Title, PromptBrief: task.PromptBrief,
			Status: task.Status, Version: task.Version, Profile: task.Profile, UpdatedAt: task.UpdatedAt,
		}
		if live, liveErr := s.Repos.WorkTaskLive.Get(r.Context(), u.ID, task.ID); liveErr == nil && live != nil {
			item.Stage = live.Stage
			item.WaitingKind = live.WaitingKind
			item.Summary = live.Summary
			item.NextAction = live.NextAction
		}
		jobs, _ := s.Repos.AgentJobs.ListByTask(r.Context(), u.ID, task.ID, 20)
		job := pickBoardJob(task, jobs)
		if job != nil {
			item.JobID, item.JobStatus = job.ID, job.Status
			item.StartedAt, item.HeartbeatAt = job.StartedAt, job.HeartbeatAt
		}
		agentID, sessionID, sessionType := boardAgentSession(task, job)
		item.AgentID = agentID
		item.AgentName = agentNames[agentID]
		if item.AgentName == "" {
			switch agentID {
			case store.AgentIDSuperAgent:
				item.AgentName = "金手指 Worker"
			default:
				item.AgentName = agentID
			}
		}
		item.SessionID, item.SessionType = sessionID, sessionType
		item.Model, item.ReasoningEffort, item.MaxContext, item.MaxOutput =
			s.boardModelOptions(agentID, task, job, settingsLLM)
		item.WorkState = boardWorkState(task.Status, item.JobStatus, item.WaitingKind)
		base := task.UpdatedAt
		if job != nil && job.StartedAt != nil {
			base = *job.StartedAt
		}
		if !base.IsZero() && now.After(base) {
			item.ElapsedSeconds = int64(now.Sub(base).Seconds())
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": out})
}

// pickBoardJob 优先展示正在执行的外部 Agent；否则展示当前执行段。
func pickBoardJob(task store.WorkTask, jobs []store.AgentJob) *store.AgentJob {
	for i := range jobs {
		job := &jobs[i]
		if job.AgentID != store.AgentIDSuperAgent &&
			(job.Status == store.AgentJobQueued || job.Status == store.AgentJobRunning) {
			return job
		}
	}
	for i := range jobs {
		if jobs[i].ID == task.CurrentJobID {
			return &jobs[i]
		}
	}
	if len(jobs) > 0 {
		return &jobs[0]
	}
	return nil
}

func boardAgentSession(task store.WorkTask, job *store.AgentJob) (agentID, sessionID, sessionType string) {
	if job != nil && strings.TrimSpace(job.AgentID) != "" {
		if job.AgentID != store.AgentIDSuperAgent {
			sessionID = job.SessionID
			if sessionID == "" {
				sessionID = task.ExternalSessionID
			}
			return job.AgentID, sessionID, "external"
		}
		sessionID = task.CurrentSessionID
		if sessionID == "" {
			sessionID = job.SessionID
		}
		return store.AgentIDSuperAgent, sessionID, "worker"
	}
	agentID = strings.TrimSpace(task.ExternalAgentID)
	sessionID = strings.TrimSpace(task.ExternalSessionID)
	if agentID == "" {
		agentID = store.AgentIDSuperAgent
		sessionID = task.CurrentSessionID
		if sessionID != "" {
			return agentID, sessionID, "worker"
		}
	}
	if sessionID == "" {
		sessionID = task.CurrentSessionID
	}
	if agentID == store.AgentIDSuperAgent && sessionID != "" {
		return agentID, sessionID, "worker"
	}
	if sessionID != "" {
		return agentID, sessionID, "external"
	}
	return agentID, "", ""
}

func (s *Server) boardModelOptions(agentID string, task store.WorkTask, job *store.AgentJob, fallback settings.LLM) (model, effort string, maxContext, maxOutput int) {
	if agentID == store.AgentIDSuperAgent {
		model, effort, maxContext, maxOutput = fallback.Model, fallback.ReasoningEffort, fallback.MaxContext, fallback.MaxOutput
	}
	if s.Settings != nil {
		if cfg, ok := s.Settings.AgentModel(agentID); ok {
			model, effort, maxContext, maxOutput = cfg.Model, cfg.ReasoningEffort, cfg.MaxContext, cfg.MaxOutput
		}
	}
	// 任务级覆盖优先于 Agent 配置/全局配置，保证任务页显示的就是下一段要用的模型。
	if strings.TrimSpace(task.Model) != "" {
		model = task.Model
	}
	if strings.TrimSpace(task.ReasoningEffort) != "" {
		effort = task.ReasoningEffort
	}
	if task.MaxContext > 0 {
		maxContext = task.MaxContext
	}
	if task.MaxOutput > 0 {
		maxOutput = task.MaxOutput
	}
	if job != nil {
		// 外部 Agent 的执行段可能自带模型（例如 delegate 时指定），显示实际值。
		if strings.TrimSpace(job.Model) != "" && strings.TrimSpace(task.Model) == "" {
			model = job.Model
		}
		if strings.TrimSpace(job.ReasoningEffort) != "" && strings.TrimSpace(task.ReasoningEffort) == "" {
			effort = job.ReasoningEffort
		}
		if job.MaxContext > 0 && task.MaxContext == 0 {
			maxContext = job.MaxContext
		}
		if job.MaxOutput > 0 && task.MaxOutput == 0 {
			maxOutput = job.MaxOutput
		}
	}
	return
}

func boardWorkState(status, jobStatus, waitingKind string) string {
	if waitingKind != "" && waitingKind != store.WaitingNone {
		return "等待处理"
	}
	switch status {
	case store.WorkTaskQueued:
		return "排队中"
	case store.WorkTaskActive:
		if jobStatus == store.AgentJobRunning {
			return "执行中"
		}
		return "准备中"
	case store.WorkTaskWaitingUser:
		return "等待你补充"
	case store.WorkTaskWaitingApproval:
		return "等待审批"
	case store.WorkTaskWaitingOther:
		return "等待条件"
	case store.WorkTaskWaitingDevice:
		return "等待设备"
	case store.WorkTaskWaitingExternal:
		return "等待外部"
	case store.WorkTaskPaused:
		return "已暂停"
	case store.WorkTaskPendingAccept:
		return "待验收"
	case store.WorkTaskFailed:
		return "异常"
	default:
		return status
	}
}

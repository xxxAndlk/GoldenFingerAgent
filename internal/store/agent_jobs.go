package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const (
	AgentJobQueued      = "queued"
	AgentJobRunning     = "running"
	AgentJobCompleted   = "completed"
	AgentJobFailed      = "failed"
	AgentJobTimeout     = "timeout"
	AgentJobCancelled   = "cancelled"
	AgentJobInterrupted = "interrupted"
)

const (
	AgentJobWaitingNone     = "none"
	AgentJobWaitingClarify  = "clarify"
	AgentJobWaitingApproval = "approval"
)

// AgentIDSuperAgent 是 Super-agent Worker 的保留 agent_id。
const AgentIDSuperAgent = "superagent"

type AgentJob struct {
	ID          string `json:"id"`
	OwnerUserID string `json:"owner_user_id"`
	AgentID     string `json:"agent_id"`
	// Model 是本次执行指定的模型（Magpie provider/model 或 Agent 原生模型名）；为空表示沿用 Agent 配置。
	Model           string          `json:"model,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
	MaxContext      int             `json:"max_context,omitempty"`
	MaxOutput       int             `json:"max_output,omitempty"`
	Task            string          `json:"task"`
	WorkDir         string          `json:"work_dir"`
	Status          string          `json:"status"`
	IdempotencyKey  string          `json:"idempotency_key"`
	ExternalTaskID  string          `json:"external_task_id,omitempty"`
	Output          string          `json:"output,omitempty"`
	Error           string          `json:"error,omitempty"`
	Attempt         int             `json:"attempt"`
	ThreadID        string          `json:"thread_id,omitempty"`
	SessionID       string          `json:"session_id,omitempty"`
	ParentTriggerID string          `json:"parent_trigger_id,omitempty"`
	Profile         string          `json:"profile,omitempty"`
	Priority        int             `json:"priority,omitempty"`
	ResultSummary   string          `json:"result_summary,omitempty"`
	WaitingKind     string          `json:"waiting_kind,omitempty"`
	WaitingPayload  json.RawMessage `json:"waiting_payload,omitempty"`
	Version         int             `json:"version"`
	WorkTaskID      string          `json:"work_task_id,omitempty"`
	JobRole         string          `json:"job_role,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
	StartedAt       *time.Time      `json:"started_at,omitempty"`
	FinishedAt      *time.Time      `json:"finished_at,omitempty"`
	HeartbeatAt     *time.Time      `json:"heartbeat_at,omitempty"`
}

type AgentJobEvent struct {
	ID        int64     `json:"id"`
	JobID     string    `json:"job_id"`
	Type      string    `json:"type"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

type AgentNotification struct {
	ID          int64      `json:"id"`
	OwnerUserID string     `json:"owner_user_id"`
	JobID       string     `json:"job_id"`
	Body        string     `json:"body"`
	CreatedAt   time.Time  `json:"created_at"`
	ReadAt      *time.Time `json:"read_at,omitempty"`
}

type AgentJobRepo struct{ q Querier }

func NewAgentJobRepo(q Querier) *AgentJobRepo { return &AgentJobRepo{q: q} }

// AgentJobs 返回当前数据库连接上的 Agent 任务仓储。
func (d *DB) AgentJobs() *AgentJobRepo { return NewAgentJobRepo(d) }

// AgentNotifications 返回当前数据库连接上的可靠通知仓储。
func (d *DB) AgentNotifications() *AgentNotificationRepo { return NewAgentNotificationRepo(d) }

func (r *AgentJobRepo) Create(ctx context.Context, job *AgentJob) error {
	if job.WaitingKind == "" {
		job.WaitingKind = AgentJobWaitingNone
	}
	if len(job.WaitingPayload) == 0 {
		job.WaitingPayload = json.RawMessage(`{}`)
	}
	if job.JobRole == "" {
		job.JobRole = AgentJobRolePrimary
	}
	_, err := r.q.ExecContext(ctx, `INSERT INTO agent_job
		(id, owner_user_id, agent_id, model, reasoning_effort, max_context, max_output,
		 task, work_dir, status, idempotency_key, attempt,
		 thread_id, session_id, parent_trigger_id, profile, priority, result_summary,
		 waiting_kind, waiting_payload_json, version, work_task_id, job_role, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.ID, job.OwnerUserID, job.AgentID, job.Model, job.ReasoningEffort, job.MaxContext, job.MaxOutput,
		job.Task, job.WorkDir, job.Status, job.IdempotencyKey,
		job.ThreadID, job.SessionID, job.ParentTriggerID, job.Profile, job.Priority, job.ResultSummary,
		job.WaitingKind, string(job.WaitingPayload), job.Version, job.WorkTaskID, job.JobRole,
		job.CreatedAt, job.UpdatedAt)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func (r *AgentJobRepo) AddEvent(ctx context.Context, jobID, eventType, body string, at time.Time) error {
	_, err := r.q.ExecContext(ctx, `INSERT INTO agent_job_event (job_id, type, body, created_at) VALUES (?, ?, ?, ?)`,
		jobID, eventType, body, at)
	return err
}

func scanAgentJob(row interface{ Scan(...any) error }) (*AgentJob, error) {
	var job AgentJob
	var started, finished, heartbeat sql.NullTime
	var waitingPayload []byte
	err := row.Scan(&job.ID, &job.OwnerUserID, &job.AgentID, &job.Model, &job.ReasoningEffort, &job.MaxContext, &job.MaxOutput,
		&job.Task, &job.WorkDir, &job.Status,
		&job.IdempotencyKey, &job.ExternalTaskID, &job.Output, &job.Error, &job.Attempt,
		&job.ThreadID, &job.SessionID, &job.ParentTriggerID, &job.Profile, &job.Priority,
		&job.ResultSummary, &job.WaitingKind, &waitingPayload, &job.Version,
		&job.WorkTaskID, &job.JobRole, &job.CreatedAt, &job.UpdatedAt, &started, &finished, &heartbeat)
	if err != nil {
		return nil, err
	}
	job.WaitingPayload = waitingPayload
	job.StartedAt, job.FinishedAt, job.HeartbeatAt = timePointer(started), timePointer(finished), timePointer(heartbeat)
	return &job, nil
}

func timePointer(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	t := value.Time
	return &t
}

const agentJobColumns = `id, owner_user_id, agent_id, model, reasoning_effort, max_context, max_output,
	task, work_dir, status, idempotency_key,
	external_task_id, output, error, attempt, thread_id, session_id, parent_trigger_id, profile,
	priority, result_summary, waiting_kind, waiting_payload_json, version,
	work_task_id, job_role, created_at, updated_at, started_at, finished_at, heartbeat_at`

func (r *AgentJobRepo) Get(ctx context.Context, ownerID, id string) (*AgentJob, error) {
	job, err := scanAgentJob(r.q.QueryRowContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job WHERE owner_user_id = ? AND id = ?`, ownerID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return job, err
}

func (r *AgentJobRepo) GetByIdempotencyKey(ctx context.Context, ownerID, key string) (*AgentJob, error) {
	job, err := scanAgentJob(r.q.QueryRowContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job WHERE owner_user_id = ? AND idempotency_key = ?`, ownerID, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return job, err
}

func (r *AgentJobRepo) FirstQueued(ctx context.Context) (*AgentJob, error) {
	job, err := scanAgentJob(r.q.QueryRowContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job WHERE status = 'queued' ORDER BY created_at, id LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return job, err
}

// FirstQueuedExcludingAgent 让通用 CLI/BMA 队列跳过 Super-agent 内部 Worker。
func (r *AgentJobRepo) FirstQueuedExcludingAgent(ctx context.Context, agentID string) (*AgentJob, error) {
	job, err := scanAgentJob(r.q.QueryRowContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job
		WHERE status = 'queued' AND agent_id <> ? ORDER BY created_at, id LIMIT 1`, agentID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return job, err
}

func (r *AgentJobRepo) FirstQueuedForAgent(ctx context.Context, agentID string) (*AgentJob, error) {
	job, err := scanAgentJob(r.q.QueryRowContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job
		WHERE status = 'queued' AND agent_id = ? ORDER BY priority DESC, created_at, id LIMIT 1`, agentID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return job, err
}

func (r *AgentJobRepo) List(ctx context.Context, ownerID string, limit int) ([]AgentJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.q.QueryContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job WHERE owner_user_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`, ownerID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := make([]AgentJob, 0)
	for rows.Next() {
		job, err := scanAgentJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, *job)
	}
	return jobs, rows.Err()
}

// ListWorkerTasks 只返回属于 Super-agent Thread 的任务；threadID 非空时按 Thread 过滤。
func (r *AgentJobRepo) ListWorkerTasks(ctx context.Context, ownerID, threadID string, limit int) ([]AgentJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	query := `SELECT ` + agentJobColumns + ` FROM agent_job
		WHERE owner_user_id = ? AND (thread_id <> '' OR parent_trigger_id <> '')`
	args := []any{ownerID}
	if threadID != "" {
		query = `SELECT ` + agentJobColumns + ` FROM agent_job WHERE owner_user_id = ? AND thread_id = ?`
		args = append(args, threadID)
	}
	query += ` ORDER BY priority DESC, created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := make([]AgentJob, 0)
	for rows.Next() {
		job, err := scanAgentJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, *job)
	}
	return jobs, rows.Err()
}

// ListByTask 返回 WorkTask 下的全部执行段（含历史 Job）。
func (r *AgentJobRepo) ListByTask(ctx context.Context, ownerID, taskID string, limit int) ([]AgentJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.q.QueryContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job
		WHERE owner_user_id = ? AND work_task_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
		ownerID, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AgentJob, 0)
	for rows.Next() {
		job, err := scanAgentJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}

// ActivePrimaryForTask 返回当前 queued/running 的主执行；没有返回 nil。
func (r *AgentJobRepo) ActivePrimaryForTask(ctx context.Context, ownerID, taskID string) (*AgentJob, error) {
	job, err := scanAgentJob(r.q.QueryRowContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job
		WHERE owner_user_id = ? AND work_task_id = ? AND job_role = 'primary'
		  AND status IN ('queued', 'running') ORDER BY created_at DESC LIMIT 1`, ownerID, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return job, err
}

// CancelActiveByTask 取消某 WorkTask 下所有 queued/running 执行段。
func (r *AgentJobRepo) CancelActiveByTask(ctx context.Context, ownerID, taskID string, at time.Time) (int64, error) {
	res, err := r.q.ExecContext(ctx, `UPDATE agent_job SET status = 'cancelled',
		finished_at = ?, updated_at = ? WHERE owner_user_id = ? AND work_task_id = ?
		  AND status IN ('queued', 'running')`, at, at, ownerID, taskID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetWaiting 让运行中的 Worker 进入等待（澄清/审批），等待期间不占并发槽。
func (r *AgentJobRepo) SetWaiting(ctx context.Context, ownerID, id, kind string, payload json.RawMessage, at time.Time) (bool, error) {
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	res, err := r.q.ExecContext(ctx, `UPDATE agent_job SET waiting_kind = ?, waiting_payload_json = ?,
		version = version + 1, updated_at = ?
		WHERE owner_user_id = ? AND id = ? AND status = 'running' AND waiting_kind = 'none'`,
		kind, string(payload), at, ownerID, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ClearWaiting 以版本 CAS 结束等待，避免旧回调复活新状态。
func (r *AgentJobRepo) ClearWaiting(ctx context.Context, ownerID, id, kind string, version int, at time.Time) (bool, error) {
	res, err := r.q.ExecContext(ctx, `UPDATE agent_job SET waiting_kind = 'none',
		waiting_payload_json = '{}', version = version + 1, updated_at = ?
		WHERE owner_user_id = ? AND id = ? AND status = 'running'
		  AND waiting_kind = ? AND version = ?`, at, ownerID, id, kind, version)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *AgentJobRepo) Events(ctx context.Context, ownerID, jobID string) ([]AgentJobEvent, error) {
	rows, err := r.q.QueryContext(ctx, `SELECT e.id, e.job_id, e.type, e.body, e.created_at FROM agent_job_event e
		JOIN agent_job j ON j.id = e.job_id WHERE j.owner_user_id = ? AND e.job_id = ? ORDER BY e.id`, ownerID, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]AgentJobEvent, 0)
	for rows.Next() {
		var event AgentJobEvent
		if err := rows.Scan(&event.ID, &event.JobID, &event.Type, &event.Body, &event.CreatedAt); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func (r *AgentJobRepo) MarkRunning(ctx context.Context, id string, at time.Time) (bool, error) {
	result, err := r.q.ExecContext(ctx, `UPDATE agent_job SET status = 'running', attempt = attempt + 1,
		started_at = ?, updated_at = ?, heartbeat_at = ? WHERE id = ? AND status = 'queued'`, at, at, at, id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// SetSession 在 Worker 执行前把预创建的会话绑定到执行段。
// 先绑定再执行，Router 与工作台在运行中就能看到并复用同一个会话。
// SetModelOptions 更新尚未结束的执行段模型参数；运行中的执行段在下一步模型
// 请求前读取不到新值，但后续执行段和任务页会保持一致。
func (r *AgentJobRepo) SetModelOptions(ctx context.Context, ownerID, id, model, effort string,
	maxContext, maxOutput int, at time.Time) error {
	_, err := r.q.ExecContext(ctx, `UPDATE agent_job
		SET model = ?, reasoning_effort = ?, max_context = ?, max_output = ?, updated_at = ?
		WHERE owner_user_id = ? AND id = ? AND status IN (?, ?)`,
		model, effort, maxContext, maxOutput, at, ownerID, id, AgentJobQueued, AgentJobRunning)
	return err
}

func (r *AgentJobRepo) SetSession(ctx context.Context, ownerID, id, sessionID string, at time.Time) error {
	_, err := r.q.ExecContext(ctx, `UPDATE agent_job SET session_id = ?, updated_at = ?
		WHERE owner_user_id = ? AND id = ?`, sessionID, at, ownerID, id)
	return err
}

func (r *AgentJobRepo) Heartbeat(ctx context.Context, id string, at time.Time) error {
	_, err := r.q.ExecContext(ctx, `UPDATE agent_job SET heartbeat_at = ?, updated_at = ? WHERE id = ? AND status = 'running'`, at, at, id)
	return err
}

func (r *AgentJobRepo) Finish(ctx context.Context, id, status, output, taskError, externalTaskID string, at time.Time) (bool, error) {
	result, err := r.q.ExecContext(ctx, `UPDATE agent_job SET status = ?, output = ?, error = ?, external_task_id = ?,
		finished_at = ?, updated_at = ? WHERE id = ? AND status = 'running'`, status, output, taskError, externalTaskID, at, at, id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// FinishWorker 保存 Worker 结果、摘要与会话绑定；仅 running 可结算。
func (r *AgentJobRepo) FinishWorker(ctx context.Context, id, status, output, resultSummary, sessionID, taskError string, at time.Time) (bool, error) {
	result, err := r.q.ExecContext(ctx, `UPDATE agent_job SET status = ?, output = ?, error = ?,
		result_summary = ?, session_id = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND status = 'running'`,
		status, output, taskError, resultSummary, sessionID, at, at, id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// InterruptStale 把心跳停滞的 running Job 标记为 interrupted，返回受影响任务。
func (r *AgentJobRepo) InterruptStale(ctx context.Context, before, at time.Time) ([]AgentJob, error) {
	rows, err := r.q.QueryContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job
		WHERE status = 'running' AND (heartbeat_at IS NULL OR heartbeat_at < ?)`, before)
	if err != nil {
		return nil, err
	}
	jobs := make([]AgentJob, 0)
	for rows.Next() {
		job, scanErr := scanAgentJob(rows)
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		jobs = append(jobs, *job)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, job := range jobs {
		if _, err := r.q.ExecContext(ctx, `UPDATE agent_job SET status = 'interrupted',
			finished_at = ?, updated_at = ? WHERE id = ? AND status = 'running'`,
			at, at, job.ID); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

func (r *AgentJobRepo) Cancel(ctx context.Context, ownerID, id string, at time.Time) (bool, error) {
	result, err := r.q.ExecContext(ctx, `UPDATE agent_job SET status = 'cancelled', finished_at = ?, updated_at = ?
		WHERE owner_user_id = ? AND id = ? AND status IN ('queued', 'running')`, at, at, ownerID, id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (r *AgentJobRepo) InterruptRunning(ctx context.Context, at time.Time) ([]AgentJob, error) {
	return r.interruptRunning(ctx, "", at, true)
}

// InterruptRunningExcludingAgent 让通用队列只恢复自己的任务，不碰 Super-agent Worker。
func (r *AgentJobRepo) InterruptRunningExcludingAgent(ctx context.Context, agentID string, at time.Time) ([]AgentJob, error) {
	return r.interruptRunning(ctx, agentID, at, false)
}

// InterruptRunningForAgent 恢复指定 agent 的运行中任务；等待澄清/审批的任务保持
// running + waiting_kind，等回调恢复，不标记为 interrupted。
func (r *AgentJobRepo) InterruptRunningForAgent(ctx context.Context, agentID string, at time.Time) ([]AgentJob, error) {
	rows, err := r.q.QueryContext(ctx, `SELECT `+agentJobColumns+` FROM agent_job
		WHERE status = 'running' AND agent_id = ? AND waiting_kind = 'none'`, agentID)
	if err != nil {
		return nil, err
	}
	jobs := make([]AgentJob, 0)
	for rows.Next() {
		job, scanErr := scanAgentJob(rows)
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		jobs = append(jobs, *job)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, job := range jobs {
		if _, err := r.q.ExecContext(ctx, `UPDATE agent_job SET status = 'interrupted',
			finished_at = ?, updated_at = ?
			WHERE id = ? AND status = 'running' AND waiting_kind = 'none'`, at, at, job.ID); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

func (r *AgentJobRepo) interruptRunning(ctx context.Context, agentID string, at time.Time, includeAgent bool) ([]AgentJob, error) {
	query := `SELECT ` + agentJobColumns + ` FROM agent_job WHERE status = 'running'`
	args := []any{}
	if agentID != "" {
		if includeAgent {
			query += ` AND agent_id = ?`
		} else {
			query += ` AND agent_id <> ?`
		}
		args = append(args, agentID)
	}
	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	jobs := make([]AgentJob, 0)
	for rows.Next() {
		job, scanErr := scanAgentJob(rows)
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		jobs = append(jobs, *job)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, job := range jobs {
		if _, err := r.q.ExecContext(ctx, `UPDATE agent_job SET status = 'interrupted', finished_at = ?, updated_at = ? WHERE id = ? AND status = 'running'`, at, at, job.ID); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

type AgentNotificationRepo struct{ q Querier }

func NewAgentNotificationRepo(q Querier) *AgentNotificationRepo { return &AgentNotificationRepo{q: q} }

func (r *AgentNotificationRepo) Add(ctx context.Context, ownerID, jobID, body string, at time.Time) error {
	_, err := r.q.ExecContext(ctx, `INSERT INTO agent_notification (owner_user_id, job_id, body, created_at) VALUES (?, ?, ?, ?)`, ownerID, jobID, body, at)
	return err
}

func (r *AgentNotificationRepo) Unread(ctx context.Context, ownerID string, afterID int64, limit int) ([]AgentNotification, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.q.QueryContext(ctx, `SELECT id, owner_user_id, job_id, body, created_at, read_at
		FROM agent_notification WHERE owner_user_id = ? AND read_at IS NULL AND id > ? ORDER BY id LIMIT ?`, ownerID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]AgentNotification, 0)
	for rows.Next() {
		var item AgentNotification
		var readAt sql.NullTime
		if err := rows.Scan(&item.ID, &item.OwnerUserID, &item.JobID, &item.Body, &item.CreatedAt, &readAt); err != nil {
			return nil, err
		}
		item.ReadAt = timePointer(readAt)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *AgentNotificationRepo) Ack(ctx context.Context, ownerID string, ids []int64, at time.Time) error {
	for _, id := range ids {
		if _, err := r.q.ExecContext(ctx, `UPDATE agent_notification SET read_at = ? WHERE owner_user_id = ? AND id = ? AND read_at IS NULL`, at, ownerID, id); err != nil {
			return err
		}
	}
	return nil
}

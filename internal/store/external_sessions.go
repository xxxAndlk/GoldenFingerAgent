package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ExternalAgentSession 是外部 Agent 原生会话的本地索引。
// 只保存导航所需的元数据；正文仍从 Agent 自己的会话文件读取。
type ExternalAgentSession struct {
	ID           string    `json:"id"`
	OwnerUserID  string    `json:"owner_user_id"`
	AgentID      string    `json:"agent_id"`
	Kind         string    `json:"kind"`
	SessionID    string    `json:"session_id"`
	FilePath     string    `json:"file_path,omitempty"`
	Workspace    string    `json:"workspace,omitempty"`
	Title        string    `json:"title"`
	Preview      string    `json:"preview,omitempty"`
	ResumeArgs   string    `json:"resume_args,omitempty"`
	MessageCount int       `json:"message_count"`
	LastActiveAt time.Time `json:"last_active_at"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type ExternalSessionRepo struct{ q Querier }

func NewExternalSessionRepo(q Querier) *ExternalSessionRepo { return &ExternalSessionRepo{q: q} }

func (d *DB) ExternalSessions() *ExternalSessionRepo { return NewExternalSessionRepo(d) }

const externalSessionColumns = `id, owner_user_id, agent_id, kind, session_id, file_path,
	workspace, title, preview, resume_args, message_count, last_active_at, created_at, updated_at`

func scanExternalSession(row interface{ Scan(...any) error }) (*ExternalAgentSession, error) {
	var item ExternalAgentSession
	var lastActive, createdAt, updatedAt sql.NullTime
	err := row.Scan(&item.ID, &item.OwnerUserID, &item.AgentID, &item.Kind, &item.SessionID,
		&item.FilePath, &item.Workspace, &item.Title, &item.Preview, &item.ResumeArgs,
		&item.MessageCount, &lastActive, &createdAt, &updatedAt)
	if err != nil {
		return nil, err
	}
	item.LastActiveAt = lastActive.Time
	item.CreatedAt = createdAt.Time
	item.UpdatedAt = updatedAt.Time
	return &item, nil
}

// Upsert 按 (owner, agent, session) 幂等写入；已存在的会话保留 created_at。
func (r *ExternalSessionRepo) Upsert(ctx context.Context, item *ExternalAgentSession) error {
	if item == nil || strings.TrimSpace(item.OwnerUserID) == "" ||
		strings.TrimSpace(item.AgentID) == "" || strings.TrimSpace(item.SessionID) == "" {
		return errors.New("external session: owner/agent/session required")
	}
	now := time.Now()
	if item.ID == "" {
		item.ID = item.AgentID + ":" + item.SessionID
	}
	if item.LastActiveAt.IsZero() {
		item.LastActiveAt = now
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = now
	}
	item.UpdatedAt = now
	_, err := r.q.ExecContext(ctx, `INSERT INTO external_agent_session
		(id, owner_user_id, agent_id, kind, session_id, file_path, workspace, title, preview,
		 resume_args, message_count, last_active_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(owner_user_id, agent_id, session_id) DO UPDATE SET
			file_path=excluded.file_path, workspace=excluded.workspace, title=excluded.title,
			preview=excluded.preview, resume_args=excluded.resume_args,
			message_count=excluded.message_count,
			last_active_at=excluded.last_active_at, updated_at=excluded.updated_at`,
		item.ID, item.OwnerUserID, item.AgentID, item.Kind, item.SessionID,
		item.FilePath, item.Workspace, item.Title, item.Preview, item.ResumeArgs,
		item.MessageCount, item.LastActiveAt, item.CreatedAt, item.UpdatedAt)
	return err
}

func (r *ExternalSessionRepo) Get(ctx context.Context, ownerID, agentID, sessionID string) (*ExternalAgentSession, error) {
	row := r.q.QueryRowContext(ctx, `SELECT `+externalSessionColumns+` FROM external_agent_session
		WHERE owner_user_id = ? AND agent_id = ? AND session_id = ?`, ownerID, agentID, sessionID)
	item, err := scanExternalSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return item, err
}

// FindBySessionID 在未指定 agent 时按 session_id 查找；UUID 冲突时优先最近活跃的。
func (r *ExternalSessionRepo) FindBySessionID(ctx context.Context, ownerID, sessionID string) (*ExternalAgentSession, error) {
	row := r.q.QueryRowContext(ctx, `SELECT `+externalSessionColumns+` FROM external_agent_session
		WHERE owner_user_id = ? AND session_id = ? ORDER BY last_active_at DESC LIMIT 1`, ownerID, sessionID)
	item, err := scanExternalSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return item, err
}

func (r *ExternalSessionRepo) List(ctx context.Context, ownerID, agentID, workspace string, limit int) ([]ExternalAgentSession, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	query := `SELECT ` + externalSessionColumns + ` FROM external_agent_session WHERE owner_user_id = ?`
	args := []any{ownerID}
	if strings.TrimSpace(agentID) != "" {
		query += ` AND agent_id = ?`
		args = append(args, strings.TrimSpace(agentID))
	}
	if strings.TrimSpace(workspace) != "" {
		query += ` AND lower(workspace) = lower(?)`
		args = append(args, strings.TrimSpace(workspace))
	}
	query += ` ORDER BY last_active_at DESC, updated_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExternalAgentSession
	for rows.Next() {
		item, err := scanExternalSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *item)
	}
	return out, rows.Err()
}

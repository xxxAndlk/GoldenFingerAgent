package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// AgentJobShare 是异步任务携带的共享资源选择。
// 只保存稳定的 Skill/MCP ID，不保存密钥或正文。
type AgentJobShare struct {
	Skills     []string `json:"skills,omitempty"`
	MCPServers []string `json:"mcp_servers,omitempty"`
}

func (s AgentJobShare) Empty() bool { return len(s.Skills) == 0 && len(s.MCPServers) == 0 }

// SetShare 写入或替换任务共享选择。任务必须属于该 owner。
func (r *AgentJobRepo) SetShare(ctx context.Context, ownerID, jobID string, share AgentJobShare, at time.Time) error {
	skills, err := json.Marshal(share.Skills)
	if err != nil {
		return err
	}
	mcp, err := json.Marshal(share.MCPServers)
	if err != nil {
		return err
	}
	_, err = r.q.ExecContext(ctx, `INSERT INTO agent_job_share (job_id, owner_user_id, skills_json, mcp_json, created_at)
		SELECT id, owner_user_id, ?, ?, ? FROM agent_job WHERE id = ? AND owner_user_id = ?
		ON CONFLICT(job_id) DO UPDATE SET skills_json=excluded.skills_json, mcp_json=excluded.mcp_json`,
		string(skills), string(mcp), at, jobID, ownerID)
	return err
}

// GetShare 读取任务共享选择；没有记录时返回空选择。
func (r *AgentJobRepo) GetShare(ctx context.Context, ownerID, jobID string) (AgentJobShare, error) {
	var skillsRaw, mcpRaw []byte
	err := r.q.QueryRowContext(ctx, `SELECT skills_json, mcp_json FROM agent_job_share WHERE owner_user_id = ? AND job_id = ?`,
		ownerID, jobID).Scan(&skillsRaw, &mcpRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentJobShare{}, nil
	}
	if err != nil {
		return AgentJobShare{}, err
	}
	var share AgentJobShare
	if len(skillsRaw) > 0 {
		_ = json.Unmarshal(skillsRaw, &share.Skills)
	}
	if len(mcpRaw) > 0 {
		_ = json.Unmarshal(mcpRaw, &share.MCPServers)
	}
	return share, nil
}

// SetExternalSession 记住异步任务要续做的外部 Agent 会话。
// 与 Skill/MCP 分列保存，避免 SetShare 覆盖会话选择。
func (r *AgentJobRepo) SetExternalSession(ctx context.Context, ownerID, jobID, sessionID string, at time.Time) error {
	_, err := r.q.ExecContext(ctx, `INSERT INTO agent_job_share (job_id, owner_user_id, skills_json, mcp_json, external_session_id, created_at)
		SELECT id, owner_user_id, '[]', '[]', ?, ? FROM agent_job WHERE id = ? AND owner_user_id = ?
		ON CONFLICT(job_id) DO UPDATE SET external_session_id=excluded.external_session_id`,
		sessionID, at, jobID, ownerID)
	return err
}

func (r *AgentJobRepo) GetExternalSession(ctx context.Context, ownerID, jobID string) (string, error) {
	var sessionID string
	err := r.q.QueryRowContext(ctx, `SELECT external_session_id FROM agent_job_share WHERE owner_user_id = ? AND job_id = ?`,
		ownerID, jobID).Scan(&sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return sessionID, err
}

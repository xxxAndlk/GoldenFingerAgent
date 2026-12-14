-- 0027_external_agent_session.sql — 记住外部 Agent 的原生会话。
--
-- 桌面 Agent（如 OhMyGame）的会话在应用自己的 JSONL 里；CLI Agent
-- （Pi / Claude Code / Codex）也要记住 session_id 才能用 --resume /
-- --session-id 回到同一会话。这里只存元数据与最近预览，不复制完整对话。
CREATE TABLE IF NOT EXISTS external_agent_session (
    id            TEXT PRIMARY KEY,
    owner_user_id TEXT NOT NULL,
    agent_id      TEXT NOT NULL,
    kind          TEXT NOT NULL,
    session_id    TEXT NOT NULL,
    file_path     TEXT NOT NULL DEFAULT '',
    workspace     TEXT NOT NULL DEFAULT '',
    title         TEXT NOT NULL DEFAULT '',
    preview       TEXT NOT NULL DEFAULT '',
    resume_args   TEXT NOT NULL DEFAULT '[]',
    message_count INTEGER NOT NULL DEFAULT 0,
    last_active_at TIMESTAMP NOT NULL,
    created_at    TIMESTAMP NOT NULL,
    updated_at    TIMESTAMP NOT NULL,
    UNIQUE (owner_user_id, agent_id, session_id)
);
CREATE INDEX IF NOT EXISTS external_agent_session_owner_idx
    ON external_agent_session (owner_user_id, last_active_at DESC);
CREATE INDEX IF NOT EXISTS external_agent_session_agent_idx
    ON external_agent_session (owner_user_id, agent_id, last_active_at DESC);

-- 异步 delegate_agent 也要记住会话；加在 job_share 上，避免再建一张表。
ALTER TABLE agent_job_share ADD COLUMN external_session_id TEXT NOT NULL DEFAULT '';

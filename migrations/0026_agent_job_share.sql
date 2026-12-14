-- 0026_agent_job_share.sql — 异步 Agent 任务携带的共享 Skill/MCP 选择。
--
-- 选择必须跟任务一起持久化：任务重启后由 Dispatcher 重新执行，
-- 不能因为内存丢失就把 Skill/MCP 静默降级掉。
CREATE TABLE IF NOT EXISTS agent_job_share (
    job_id        TEXT PRIMARY KEY REFERENCES agent_job(id) ON DELETE CASCADE,
    owner_user_id TEXT NOT NULL,
    skills_json   TEXT NOT NULL DEFAULT '[]',
    mcp_json      TEXT NOT NULL DEFAULT '[]',
    created_at    TIMESTAMP NOT NULL
);
CREATE INDEX IF NOT EXISTS agent_job_share_owner_idx ON agent_job_share (owner_user_id, created_at DESC);

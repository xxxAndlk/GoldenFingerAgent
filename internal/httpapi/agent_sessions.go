package httpapi

import (
	"net/http"
	"strconv"
	"strings"
)

func (s *Server) handleListAgentSessions(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(w, r)
	if u == nil {
		return
	}
	if s.AgentSessions == nil {
		writeError(w, 503, "会话索引未启用")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.AgentSessions.List(r.Context(), u.ID,
		r.URL.Query().Get("agent_id"), r.URL.Query().Get("workspace"), limit)
	if err != nil && len(items) == 0 {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"sessions": items})
}

func (s *Server) handleAgentSessionMessages(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(w, r)
	if u == nil {
		return
	}
	if s.AgentSessions == nil {
		writeError(w, 503, "会话索引未启用")
		return
	}
	agentID, sessionID := splitAgentSessionID(r.PathValue("id"), r.URL.Query().Get("agent_id"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	item, messages, err := s.AgentSessions.Read(r.Context(), u.ID, agentID, sessionID, limit)
	if err != nil {
		writeError(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"session": item, "messages": messages})
}

func (s *Server) handleOpenAgentSession(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(w, r)
	if u == nil {
		return
	}
	if s.AgentSessions == nil || s.Agents == nil {
		writeError(w, 503, "会话索引或 Agent 调度未配置")
		return
	}
	agentID, sessionID := splitAgentSessionID(r.PathValue("id"), r.URL.Query().Get("agent_id"))
	if agentID == "" {
		if item, err := s.AgentSessions.Get(r.Context(), u.ID, "", sessionID); err == nil && item != nil {
			agentID = item.AgentID
		}
	}
	result, err := s.Agents.OpenSession(r.Context(), agentID, sessionID)
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, result)
}

// splitAgentSessionID 接受 "agent:session" 或单独的 session_id。
func splitAgentSessionID(raw, fallbackAgent string) (string, string) {
	raw = strings.TrimSpace(raw)
	fallbackAgent = strings.TrimSpace(fallbackAgent)
	if agent, sessionID, ok := strings.Cut(raw, ":"); ok && strings.TrimSpace(agent) != "" && strings.TrimSpace(sessionID) != "" {
		return strings.TrimSpace(agent), strings.TrimSpace(sessionID)
	}
	return fallbackAgent, raw
}

package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"

	"goldenfinger/agent/internal/agenthub"
	"goldenfinger/agent/internal/agentshare"
)

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	if s.Agents == nil {
		writeError(w, 503, "Agent 调度未配置")
		return
	}
	refresh := r.URL.Query().Get("refresh")
	if refresh == "1" || strings.EqualFold(refresh, "true") {
		if s.Shared != nil {
			workspace, _ := os.Getwd()
			s.Shared.Refresh(workspace, "")
		}
		writeJSON(w, 200, map[string]any{"agents": s.Agents.Refresh(r.Context())})
		return
	}
	writeJSON(w, 200, map[string]any{"agents": s.Agents.Scan(r.Context())})
}

func (s *Server) handleOpenAgent(w http.ResponseWriter, r *http.Request) {
	if s.Agents == nil {
		writeError(w, 503, "Agent 调度未配置")
		return
	}
	var req struct {
		AgentID string `json:"agent_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "bad request body")
		return
	}
	result, err := s.Agents.Open(r.Context(), req.AgentID)
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) handleDelegateAgent(w http.ResponseWriter, r *http.Request) {
	if s.Agents == nil {
		writeError(w, 503, "Agent 调度未配置")
		return
	}
	var req struct {
		AgentID   string `json:"agent_id"`
		Task      string `json:"task"`
		WorkDir   string `json:"work_dir"`
		SessionID string `json:"session_id"`
		Model     string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "bad request body")
		return
	}
	result, err := s.Agents.DelegateAtWithSessionModel(r.Context(), req.AgentID, req.Task, req.WorkDir,
		req.SessionID, req.Model, agentshare.Selection{})
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	if u := s.currentUser(w, r); u != nil && s.AgentSessions != nil && result.SessionID != "" {
		_, _ = s.AgentSessions.RememberID(r.Context(), u.ID, result.AgentID, result.SessionID)
	}
	writeJSON(w, 200, result)
}

// handleClarifyAgent 把用户对 BMA 计划确认/提问的答复发回原会话。
func (s *Server) handleClarifyAgent(w http.ResponseWriter, r *http.Request) {
	if s.Agents == nil {
		writeError(w, 503, "Agent 调度未配置")
		return
	}
	var req struct {
		SessionID  string `json:"session_id"`
		Answer     string `json:"answer"`
		QuestionID string `json:"question_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "bad request body")
		return
	}
	result, err := s.Agents.AnswerBMA(r.Context(), req.SessionID, req.Answer, req.QuestionID)
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) handleRegisterA2A(w http.ResponseWriter, r *http.Request) {
	if s.Agents == nil {
		writeError(w, 503, "Agent 调度未配置")
		return
	}
	var req agenthub.Endpoint
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "bad request body")
		return
	}
	agent, err := s.Agents.RegisterA2A(req)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, agent)
}

func (s *Server) handleAgentProviders(w http.ResponseWriter, r *http.Request) {
	if s.Agents == nil || s.Agents.Magpie == nil {
		writeError(w, http.StatusServiceUnavailable, "Magpie 未配置")
		return
	}
	status := s.Agents.Magpie.Status(r.Context())
	result := map[string]any{"gateway": status, "models": []any{}}
	if models, err := s.Agents.Magpie.Models(r.Context()); err == nil {
		result["models"] = models
	}
	if quotas, err := s.Agents.Magpie.Quotas(r.Context()); err == nil {
		result["quotas"] = quotas
	}
	if usage, err := s.Agents.Magpie.Usage(r.Context()); err == nil {
		result["usage"] = usage
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleSwitchAgentProvider(w http.ResponseWriter, r *http.Request) {
	if s.Agents == nil || s.Agents.Magpie == nil {
		writeError(w, http.StatusServiceUnavailable, "Magpie 未配置")
		return
	}
	var req struct {
		AgentID   string `json:"agent_id"`
		Model     string `json:"model"`
		Confirmed bool   `json:"confirmed"`
		// AppType/ProviderID 仅兼容旧客户端；新客户端使用 agent_id + model。
		AppType    string `json:"app_type"`
		ProviderID string `json:"provider_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "bad request body")
		return
	}
	if !req.Confirmed {
		writeError(w, http.StatusConflict, "修改 Agent 模型需要明确确认")
		return
	}
	if req.AgentID == "" {
		req.AgentID = req.AppType
	}
	if req.Model == "" && req.ProviderID != "" {
		writeError(w, http.StatusConflict, "旧接口不再切换供应商；请传 agent_id + model（provider/model）")
		return
	}
	output, err := s.Agents.Magpie.SetAgentModel(r.Context(), req.AgentID, req.Model)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_id": req.AgentID, "model": req.Model, "output": output,
		"message": "已写入该 Agent 配置；新开的会话生效",
	})
}

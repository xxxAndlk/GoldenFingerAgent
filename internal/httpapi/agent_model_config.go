package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"goldenfinger/agent/internal/agenthub"
	"goldenfinger/agent/internal/settings"
)

type agentModelConfigDTO struct {
	AgentID         string                     `json:"agent_id"`
	AgentName       string                     `json:"agent_name"`
	Kind            string                     `json:"kind"`
	Installed       bool                       `json:"installed"`
	Running         bool                       `json:"running"`
	Model           string                     `json:"model"`
	ReasoningEffort string                     `json:"reasoning_effort"`
	MaxContext      int                        `json:"max_context"`
	MaxOutput       int                        `json:"max_output"`
	Support         agenthub.AgentModelSupport `json:"support"`
}

// handleGetAgentModelConfig 返回所有可调度 Agent 的统一派发配置。
// 未保存的 Agent 也会返回空配置，前端因此可以一次渲染完整表格。
func (s *Server) handleGetAgentModelConfig(w http.ResponseWriter, r *http.Request) {
	if s.Settings == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store not configured")
		return
	}
	writeJSON(w, http.StatusOK, s.agentModelConfigView(r))
}

func (s *Server) agentModelConfigView(r *http.Request) map[string]any {
	saved := map[string]settings.AgentModelConfig{}
	for _, item := range s.Settings.AgentModels() {
		saved[item.AgentID] = item
	}
	agents := []agenthub.Agent{}
	if s.Agents != nil {
		agents = s.Agents.Scan(r.Context())
	}
	items := make([]agentModelConfigDTO, 0, len(agents)+len(saved))
	seen := map[string]bool{}
	for _, agent := range agents {
		if agent.Kind == "gateway" || agent.Kind == "error" {
			continue
		}
		cfg := saved[agent.ID]
		items = append(items, agentModelConfigDTO{
			AgentID: agent.ID, AgentName: agent.Name, Kind: agent.Kind,
			Installed: agent.Installed, Running: agent.Running,
			Model: cfg.Model, ReasoningEffort: cfg.ReasoningEffort,
			MaxContext: cfg.MaxContext, MaxOutput: cfg.MaxOutput,
			Support: agenthub.ModelSupport(agent.ID),
		})
		seen[agent.ID] = true
	}
	for _, cfg := range s.Settings.AgentModels() {
		if seen[cfg.AgentID] {
			continue
		}
		items = append(items, agentModelConfigDTO{
			AgentID: cfg.AgentID, AgentName: cfg.AgentID, Kind: "custom",
			Model: cfg.Model, ReasoningEffort: cfg.ReasoningEffort,
			MaxContext: cfg.MaxContext, MaxOutput: cfg.MaxOutput,
			Support: agenthub.ModelSupport(cfg.AgentID),
		})
	}
	return map[string]any{"agents": items}
}

func (s *Server) handleSaveAgentModelConfig(w http.ResponseWriter, r *http.Request) {
	if s.Settings == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store not configured")
		return
	}
	var req struct {
		Items []agentModelConfigDTO `json:"items"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request body")
		return
	}
	// 先取一次网关模型清单，避免把已经不存在的模型写进配置。
	var enabled map[string]bool
	if s.Agents != nil && s.Agents.Magpie != nil {
		if status := s.Agents.Magpie.Status(r.Context()); status.Available {
			if models, err := s.Agents.Magpie.Models(r.Context()); err == nil {
				enabled = make(map[string]bool, len(models))
				for _, model := range models {
					enabled[model.ID] = true
				}
			}
		}
	}
	cleaned := make([]settings.AgentModelConfig, 0, len(req.Items))
	seen := map[string]bool{}
	for _, item := range req.Items {
		id := strings.TrimSpace(item.AgentID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		support := agenthub.ModelSupport(id)
		model := strings.TrimSpace(item.Model)
		if model != "" {
			if !support.Model {
				writeError(w, http.StatusConflict, fmt.Sprintf("%s 不支持由金手指覆盖模型", id))
				return
			}
			if !strings.Contains(model, "/") {
				writeError(w, http.StatusBadRequest, "模型必须是 provider/model")
				return
			}
			if enabled != nil && !enabled[model] {
				writeError(w, http.StatusConflict, fmt.Sprintf("Magpie 当前没有启用模型 %s", model))
				return
			}
		}
		effort := normalizeEffortInput(item.ReasoningEffort)
		if effort != "" && !support.ReasoningEffort {
			effort = ""
		}
		maxContext := clampInt(item.MaxContext, 0, 2_000_000)
		if !support.MaxContext {
			maxContext = 0
		}
		maxOutput := clampInt(item.MaxOutput, 0, 200_000)
		if !support.MaxOutput {
			maxOutput = 0
		}
		// 全部沿用默认的条目不落盘，避免 settings.json 里出现空壳。
		if model == "" && effort == "" && maxContext == 0 && maxOutput == 0 {
			continue
		}
		cleaned = append(cleaned, settings.AgentModelConfig{
			AgentID: id, Model: model, ReasoningEffort: effort,
			MaxContext: maxContext, MaxOutput: maxOutput,
		})
	}
	if err := s.Settings.SaveAgentModels(cleaned); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.agentModelConfigView(r))
}

// handleApplyAgentModelConfig 把已保存的统一模型写入各 Agent 的本机配置。
// 这是会修改目标 Agent 配置的显式操作；前端必须先让用户确认。
func (s *Server) handleApplyAgentModelConfig(w http.ResponseWriter, r *http.Request) {
	if s.Settings == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store not configured")
		return
	}
	if s.Agents == nil || s.Agents.Magpie == nil {
		writeError(w, http.StatusServiceUnavailable, "Magpie 未配置")
		return
	}
	var req struct {
		Confirmed bool `json:"confirmed"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad request body")
			return
		}
	}
	if !req.Confirmed {
		writeError(w, http.StatusConflict, "写入 Agent 本机配置需要明确确认")
		return
	}
	applied := make([]map[string]any, 0)
	failed := make([]map[string]any, 0)
	for _, cfg := range s.Settings.AgentModels() {
		if strings.TrimSpace(cfg.Model) == "" {
			continue
		}
		if !agenthub.ModelSupport(cfg.AgentID).Model {
			continue
		}
		output, err := s.Agents.Magpie.SetAgentModel(r.Context(), cfg.AgentID, cfg.Model)
		if err != nil {
			failed = append(failed, map[string]any{
				"agent_id": cfg.AgentID, "model": cfg.Model, "error": err.Error(),
			})
			continue
		}
		applied = append(applied, map[string]any{
			"agent_id": cfg.AgentID, "model": cfg.Model, "output": output,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"applied": applied, "failed": failed,
		"message": "已写入支持统一模型的 Agent 本机配置；思考强度和上下文仍在派发时生效。",
	})
}

package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"goldenfinger/agent/internal/agentmodels"
	"goldenfinger/agent/internal/settings"
)

type agentModelDTO struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	BaseURL    string   `json:"base_url"`
	Model      string   `json:"model"`
	APIKey     string   `json:"api_key"`
	HasKey     bool     `json:"has_key"`
	Protocol   string   `json:"protocol"`
	Source     string   `json:"source"`
	Sources    []string `json:"sources,omitempty"`
	MaxContext int      `json:"max_context,omitempty"`
	MaxOutput  int      `json:"max_output,omitempty"`
}

func (s *Server) handleAgentShare(w http.ResponseWriter, r *http.Request) {
	if s.Shared == nil {
		writeError(w, http.StatusServiceUnavailable, "共享 Skill/MCP 注册表未启用")
		return
	}
	writeJSON(w, http.StatusOK, s.Shared.Snapshot())
}

func (s *Server) handleRefreshAgentShare(w http.ResponseWriter, r *http.Request) {
	if s.Shared == nil {
		writeError(w, http.StatusServiceUnavailable, "共享 Skill/MCP 注册表未启用")
		return
	}
	workspace, _ := os.Getwd()
	home, _ := os.UserHomeDir()
	s.Shared.Refresh(workspace, home)
	writeJSON(w, http.StatusOK, s.Shared.Snapshot())
}

func (s *Server) handleListAgentModels(w http.ResponseWriter, r *http.Request) {
	home, _ := os.UserHomeDir()
	items, warnings := agentmodels.Discover(r.Context(), agentmodels.Options{
		Home: home, Workspace: filepath.Dir(s.settingsPath()),
	})
	out := make([]agentModelDTO, 0, len(items))
	for _, item := range items {
		out = append(out, agentModelDTO{
			ID: item.ID, Name: item.Name, BaseURL: item.BaseURL, Model: item.Model,
			APIKey: maskKey(item.APIKey), HasKey: item.HasKey(), Protocol: item.Protocol,
			Source: item.Source, Sources: item.Sources, MaxContext: item.ContextWindow, MaxOutput: item.MaxOutput,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": out, "warnings": warnings})
}

func (s *Server) handleUseAgentModel(w http.ResponseWriter, r *http.Request) {
	if s.Settings == nil {
		writeError(w, http.StatusInternalServerError, "settings store not configured")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	home, _ := os.UserHomeDir()
	items, _ := agentmodels.Discover(r.Context(), agentmodels.Options{Home: home})
	var picked *agentmodels.Candidate
	for i := range items {
		if items[i].ID == id {
			picked = &items[i]
			break
		}
	}
	if picked == nil {
		writeError(w, http.StatusNotFound, "未找到该 Agent 模型配置")
		return
	}
	err := s.Settings.Save(func(f *settings.Shape) {
		model := settings.Model{
			Name: picked.Name, BaseURL: picked.BaseURL, Model: picked.Model, APIKey: picked.APIKey,
			Protocol: picked.Protocol, MaxContext: picked.ContextWindow, MaxOutput: picked.MaxOutput,
			Source: picked.Source,
		}
		idx := -1
		for i := range f.Models {
			if strings.EqualFold(f.Models[i].BaseURL, model.BaseURL) && f.Models[i].Model == model.Model &&
				strings.EqualFold(f.Models[i].Protocol, model.Protocol) {
				idx = i
				break
			}
		}
		if idx >= 0 {
			model.ID = f.Models[idx].ID
			if model.APIKey == "" {
				model.APIKey = f.Models[idx].APIKey
			}
			f.Models[idx] = model
		} else {
			model.ID = newModelID()
			f.Models = append(f.Models, model)
		}
		// 点「使用」只切换模型，保留用户已经调好的思考强度/温度；
		// 上下文和最大输出以新模型的能力值为准。
		current := f.LLM
		f.LLM = settings.LLM{
			BaseURL: model.BaseURL, Model: model.Model, APIKey: model.APIKey, Protocol: model.Protocol,
			ReasoningEffort: current.ReasoningEffort, Temperature: current.Temperature,
			MaxContext: model.MaxContext, MaxOutput: model.MaxOutput, Source: model.Source,
		}
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.envelope())
}

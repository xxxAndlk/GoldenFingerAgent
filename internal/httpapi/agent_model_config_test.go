package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goldenfinger/agent/internal/settings"
)

func TestSaveAgentModelConfigPersistsSupportedFields(t *testing.T) {
	dir := t.TempDir()
	store, err := settings.Open(dir + "/settings.json")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Settings: store}
	body := `{"items":[
		{"agent_id":"claude-code","model":"opendesign/deepseek-v4.1-flash","reasoning_effort":"max","max_context":1000000,"max_output":32000},
		{"agent_id":"pi","model":"opendesign/deepseek-v4.1-flash","reasoning_effort":"high","max_context":1000000}
	]}`
	req := httptest.NewRequest(http.MethodPut, "/api/agents/model-config", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.handleSaveAgentModelConfig(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	items := store.AgentModels()
	if len(items) != 2 || items[0].AgentID != "claude-code" || items[0].MaxContext != 0 || items[0].MaxOutput != 32000 {
		t.Fatalf("saved=%+v", items)
	}
	if items[1].MaxContext != 0 || items[1].ReasoningEffort != "high" {
		t.Fatalf("pi unsupported context must be dropped: %+v", items[1])
	}
	var payload struct {
		Agents []agentModelConfigDTO `json:"agents"`
	}
	req = httptest.NewRequest(http.MethodGet, "/api/agents/model-config", nil)
	w = httptest.NewRecorder()
	s.handleGetAgentModelConfig(w, req)
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Agents) != 2 || payload.Agents[0].AgentID != "claude-code" {
		t.Fatalf("view=%+v", payload.Agents)
	}
}

func TestSaveAgentModelConfigRejectsUnsupportedModel(t *testing.T) {
	store, err := settings.Open(t.TempDir() + "/settings.json")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Settings: store}
	body := `{"items":[{"agent_id":"ohmygame","model":"opendesign/deepseek-v4.1-flash"}]}`
	req := httptest.NewRequest(http.MethodPut, "/api/agents/model-config", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.handleSaveAgentModelConfig(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

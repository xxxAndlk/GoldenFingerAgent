package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"goldenfinger/agent/internal/settings"
)

func TestLLMSettingsPreservesFallbackKeyAndUsesJSON(t *testing.T) {
	store, err := settings.Open(t.TempDir() + "/settings.json")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Settings: store, FallbackLLM: settings.LLM{BaseURL: "https://api.deepseek.com", APIKey: "real-secret", Model: "deepseek-chat"}}
	req := httptest.NewRequest(http.MethodPut, "/api/settings/llm", strings.NewReader(`{"base_url":"https://api.deepseek.com","model":"deepseek-chat","api_key":"****cret","protocol":"chat_completions"}`))
	res := httptest.NewRecorder()
	s.handlePutLLMSettings(res, req)
	if res.Code != 200 {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	got := store.LLM()
	if got.APIKey != "real-secret" {
		t.Fatalf("masked key was saved: %q", got.APIKey)
	}
	if got.Protocol != "chat_completions" {
		t.Fatalf("protocol=%q", got.Protocol)
	}
	if !strings.Contains(res.Body.String(), `"settings_path"`) {
		t.Fatalf("missing settings path: %s", res.Body.String())
	}
}

func TestLLMSettingsRoundTripDoesNotExposeKey(t *testing.T) {
	store, err := settings.Open(t.TempDir() + "/settings.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveLLM(settings.LLM{BaseURL: "https://example.com", APIKey: "secret-key", Model: "model", Protocol: "responses"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{Settings: store}
	res := httptest.NewRecorder()
	s.handleGetLLMSettings(res, httptest.NewRequest(http.MethodGet, "/api/settings/llm", nil))
	var body map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["api_key"] == "secret-key" {
		t.Fatal("real key exposed")
	}
	if body["has_key"] != true || body["protocol"] != "responses" {
		t.Fatalf("body=%v", body)
	}
}

func TestAgentModelImportUsesSourceKeyAndAnthropicProtocol(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_BASE_URL", "")
	t.Setenv("DEEPSEEK_API_KEY", "")

	dir := home + "/.claude"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/settings.json", []byte(`{
		"env": {
			"ANTHROPIC_BASE_URL": "https://api.minimax.cn/anthropic",
			"ANTHROPIC_AUTH_TOKEN": "mm-secret",
			"ANTHROPIC_MODEL": "MiniMax-M3.1"
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := settings.Open(t.TempDir() + "/settings.json")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Settings: store}
	list := httptest.NewRecorder()
	s.handleListAgentModels(list, httptest.NewRequest(http.MethodGet, "/api/settings/agent-models", nil))
	if list.Code != 200 {
		t.Fatalf("list status=%d body=%s", list.Code, list.Body.String())
	}
	var payload struct {
		Models []agentModelDTO `json:"models"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Models) == 0 {
		t.Fatalf("no agent models: %s", list.Body.String())
	}
	picked := payload.Models[0]
	if picked.APIKey == "mm-secret" || !picked.HasKey || picked.Protocol != "anthropic_messages" {
		t.Fatalf("picked=%+v", picked)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/settings/agent-models/"+picked.ID+"/use", nil)
	req.SetPathValue("id", picked.ID)
	res := httptest.NewRecorder()
	s.handleUseAgentModel(res, req)
	if res.Code != 200 {
		t.Fatalf("use status=%d body=%s", res.Code, res.Body.String())
	}
	got := store.LLM()
	if got.APIKey != "mm-secret" || got.Protocol != "anthropic_messages" || got.Source == "" {
		t.Fatalf("saved=%+v", got)
	}
	if strings.Contains(res.Body.String(), "mm-secret") {
		t.Fatal("response leaked key")
	}
}

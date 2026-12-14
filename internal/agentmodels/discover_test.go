package agentmodels

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"goldenfinger/agent/internal/llm"
	"goldenfinger/agent/internal/magpie"
)

func TestDiscoverAggregatesAndDeduplicatesAgentModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_BASE_URL", "")
	t.Setenv("DEEPSEEK_API_KEY", "")

	writeFile(t, filepath.Join(home, ".claude", "settings.json"), `{
		"env": {
			"ANTHROPIC_BASE_URL": "https://api.anthropic.com",
			"ANTHROPIC_AUTH_TOKEN": "claude-token",
			"ANTHROPIC_MODEL": "claude-shared[1M]",
			"ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku"
		}
	}`)
	writeFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
		"providers": {
			"p1": {
				"name": "Pi 供应商",
				"baseUrl": "https://api.anthropic.com",
				"api": "anthropic-messages",
				"apiKey": "pi-token",
				"models": [{"id":"claude-shared","name":"Claude Shared","contextWindow":200000,"maxTokens":8192}]
			},
			"p2": {
				"name": "OpenAI 供应商",
				"baseUrl": "https://api.openai.com/v1",
				"api": "openai-completions",
				"apiKey": "openai-token",
				"models": [{"id":"gpt-test"}]
			}
		}
	}`)

	items, warnings := Discover(context.Background(), Options{Home: home})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(items) != 3 {
		t.Fatalf("items=%d want 3: %+v", len(items), items)
	}
	shared := findByModel(items, "claude-shared")
	if shared == nil {
		t.Fatal("missing claude-shared")
	}
	if shared.Protocol != llm.ProtocolAnthropicMessages {
		t.Fatalf("protocol=%s", shared.Protocol)
	}
	if len(shared.Sources) != 2 {
		t.Fatalf("sources=%v want 2", shared.Sources)
	}
	if shared.ContextWindow != 1000000 || shared.MaxOutput != 8192 {
		t.Fatalf("metadata not merged: %+v", shared)
	}
	gpt := findByModel(items, "gpt-test")
	if gpt == nil || gpt.Protocol != "chat_completions" {
		t.Fatalf("gpt=%+v", gpt)
	}
}

func TestDiscoverReadsMagpieGateway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_BASE_URL", "")
	t.Setenv("DEEPSEEK_API_KEY", "")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/hello":
			writeJSON(t, w, `{"name":"magpie","version":"test"}`)
		case "/v1/models":
			writeJSON(t, w, `{"data":[{"id":"opendesign/deepseek-v4.1-flash","owned_by":"opendesign","display_name":"DeepSeek V4.1 Flash","context_window":1048000,"max_output_tokens":328000}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	items, warnings := Discover(context.Background(), Options{Home: home, MagpieURL: server.URL})
	if len(warnings) != 0 {
		t.Fatalf("warnings=%v", warnings)
	}
	item := findByModel(items, "opendesign/deepseek-v4.1-flash")
	if item == nil {
		t.Fatalf("missing candidate: %+v", items)
	}
	if item.Source != "Magpie · opendesign" || item.BaseURL != server.URL+"/v1" ||
		item.APIKey != magpie.DefaultKey || item.Protocol != "chat_completions" ||
		item.ContextWindow != 1048000 || item.MaxOutput != 328000 {
		t.Fatalf("item=%+v", item)
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func findByModel(items []Candidate, model string) *Candidate {
	for i := range items {
		if items[i].Model == model {
			return &items[i]
		}
	}
	return nil
}

func TestDiscoverOhMyGameEmbeddedPiUsesAuthKey(t *testing.T) {
	home := t.TempDir()
	appData := filepath.Join(home, "AppData", "Roaming")
	t.Setenv("APPDATA", appData)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_BASE_URL", "")
	t.Setenv("DEEPSEEK_API_KEY", "")
	piDir := filepath.Join(appData, "ohmygame", "pi-agent")
	writeFile(t, filepath.Join(piDir, "models.json"), `{
		"providers": {
			"p1": {"name":"OhMyGame 供应商","baseUrl":"https://example.test/v1","api":"openai-completions","models":[{"id":"omg-chat"}]}
		}
	}`)
	writeFile(t, filepath.Join(piDir, "auth.json"), `{"p1":{"type":"api_key","key":"omg-secret"}}`)
	items, warnings := Discover(context.Background(), Options{Home: home})
	if len(warnings) != 0 {
		t.Fatalf("warnings=%v", warnings)
	}
	item := findByModel(items, "omg-chat")
	if item == nil || item.APIKey != "omg-secret" || item.Source != "OhMyGame · Pi · OhMyGame 供应商" {
		t.Fatalf("item=%+v", item)
	}
}

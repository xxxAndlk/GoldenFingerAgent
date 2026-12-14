package magpie

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestStatusAndModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/hello":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"magpie","version":"0.1.3294"}`))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"opendesign/deepseek-v4.1-flash","owned_by":"opendesign","display_name":"DeepSeek V4.1 Flash","context_window":1048000,"max_output_tokens":328000,"reasoning":true}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := New(t.TempDir())
	client.BaseURL = server.URL
	status := client.Status(context.Background())
	if !status.Available || status.Version != "0.1.3294" {
		t.Fatalf("status=%+v", status)
	}
	models, err := client.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "opendesign/deepseek-v4.1-flash" ||
		models[0].ContextWindow != 1048000 || models[0].MaxOutput != 328000 {
		t.Fatalf("models=%+v", models)
	}
}

func TestStatusUnavailable(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	client := New(t.TempDir())
	client.BaseURL = url
	if status := client.Status(context.Background()); status.Available {
		t.Fatalf("status should be unavailable: %+v", status)
	}
}

func TestSetAgentModelUsesCLI(t *testing.T) {
	var gotExecutable string
	var gotArgs []string
	client := &Client{CLI: `D:\app\Magpie\magpie-windows-amd64.exe`}
	client.Exec = func(_ context.Context, executable string, args ...string) ([]byte, error) {
		gotExecutable, gotArgs = executable, args
		return []byte("Claude Code → opendesign/deepseek-v4.1-flash"), nil
	}
	output, err := client.SetAgentModel(context.Background(), "claude", "opendesign/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if output == "" || gotExecutable != client.CLI || len(gotArgs) != 2 ||
		gotArgs[0] != "claude" || gotArgs[1] != "opendesign/deepseek-v4.1-flash" {
		t.Fatalf("executable=%s args=%v output=%s", gotExecutable, gotArgs, output)
	}
	if _, err := client.SetAgentModel(context.Background(), "claude", "-bad"); err == nil {
		t.Fatal("model beginning with dash must be rejected")
	}
	if _, err := client.SetAgentModel(context.Background(), "../evil", "x/y"); err == nil {
		t.Fatal("invalid agent id must be rejected")
	}
}

func TestConfiguredPortReadsSettings(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "magpie", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"port": "4567"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := configuredPort(home); got != 4567 {
		t.Fatalf("port=%d", got)
	}
}

func TestSetAgentModelRejectsModelNotEnabled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/hello":
			_, _ = w.Write([]byte(`{"name":"magpie","version":"test"}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"p/ok"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	called := false
	client := New(t.TempDir())
	client.BaseURL = server.URL
	client.CLI = "fake"
	client.Exec = func(context.Context, string, ...string) ([]byte, error) {
		called = true
		return nil, nil
	}
	if _, err := client.SetAgentModel(context.Background(), "claude", "nope/nope"); err == nil {
		t.Fatal("model not enabled must be rejected")
	}
	if called {
		t.Fatal("CLI must not run for an unavailable model")
	}
	if _, err := client.SetAgentModel(context.Background(), "claude", "p/ok"); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("CLI should run for an enabled model")
	}
}

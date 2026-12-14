package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goldenfinger/agent/internal/llm"
)

func TestBuildRequestConvertsToolsAndToolResults(t *testing.T) {
	client := New("https://example.test/anthropic", "key", "claude-test")
	req := llm.ChatRequest{
		Model: "claude-test",
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "system rules"},
			{Role: llm.RoleUser, Content: "查看文件"},
			{Role: llm.RoleAssistant, Content: "我来读", ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "read", Arguments: json.RawMessage(`{"path":"a.txt"}`)}}},
			{Role: llm.RoleTool, ToolCallID: "call_1", Name: "read", Content: "hello"},
		},
		Tools:     []llm.ToolSpec{{Name: "read", Description: "read file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
		MaxTokens: 512,
	}
	out := client.buildRequest(req, false)
	if out.MaxTokens != 512 || out.System != "system rules" {
		t.Fatalf("unexpected request: %+v", out)
	}
	if len(out.Messages) != 3 {
		t.Fatalf("messages=%d want 3", len(out.Messages))
	}
	if out.Messages[1].Content[1].Type != "tool_use" || string(out.Messages[1].Content[1].Input) != `{"path":"a.txt"}` {
		t.Fatalf("tool_use not converted: %+v", out.Messages[1])
	}
	if out.Messages[2].Content[0].Type != "tool_result" || out.Messages[2].Content[0].ToolUseID != "call_1" {
		t.Fatalf("tool_result not converted: %+v", out.Messages[2])
	}
	if len(out.Tools) != 1 || out.Tools[0].Name != "read" {
		t.Fatalf("tools not converted: %+v", out.Tools)
	}
}

func TestChatParsesAnthropicToolUseAndUsage(t *testing.T) {
	var gotPath, gotAPIKey, gotVersion string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAPIKey = r.Header.Get("x-api-key")
		gotVersion = r.Header.Get("anthropic-version")
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"tool_use"`) && !strings.Contains(string(body), `"tools"`) {
			t.Errorf("request missing tools/tool_use: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_1","type":"message","role":"assistant",
			"content":[{"type":"text","text":"读一下"},{"type":"tool_use","id":"toolu_1","name":"read","input":{"path":"a.txt"}}],
			"stop_reason":"tool_use",
			"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":7,"cache_creation_input_tokens":3}
		}`))
	}))
	defer server.Close()

	client := New(server.URL+"/v1", "secret", "claude-test")
	resp, err := client.Chat(context.Background(), llm.ChatRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "读文件"}},
		Tools:    []llm.ToolSpec{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/messages" || gotAPIKey != "secret" || gotVersion != apiVersion {
		t.Fatalf("path=%s key=%s version=%s", gotPath, gotAPIKey, gotVersion)
	}
	if resp.Message.Content != "读一下" || len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("response=%+v", resp.Message)
	}
	if resp.Message.ToolCalls[0].ID != "toolu_1" || string(resp.Message.ToolCalls[0].Arguments) != `{"path":"a.txt"}` {
		t.Fatalf("tool call=%+v", resp.Message.ToolCalls[0])
	}
	if resp.Usage.PromptTokens != 20 || resp.Usage.PromptCacheHitTokens != 7 || resp.Usage.PromptCacheMissTokens != 13 {
		t.Fatalf("usage=%+v", resp.Usage)
	}
}

func TestEndpointAvoidsDoubleV1(t *testing.T) {
	client := New("https://api.anthropic.com/v1", "", "claude")
	if got := client.endpoint("/v1/messages"); got != "https://api.anthropic.com/v1/messages" {
		t.Fatalf("endpoint=%s", got)
	}
}

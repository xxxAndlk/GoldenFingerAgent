// Package anthropic 实现 Anthropic Messages API（/v1/messages）客户端。
// 它只依赖 llm.Client 的供应商无关类型，供协议网关、Claude Code
// 所使用的 Anthropic 兼容端点以及 MiniMax 等兼容服务复用。
package anthropic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"goldenfinger/agent/internal/llm"
)

const (
	// ProtocolAnthropicMessages 是保存在 settings.json 里的协议标识。
	ProtocolAnthropicMessages = "anthropic_messages"
	apiVersion                = "2023-06-01"
)

type Client struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
}

func New(baseURL, apiKey, model string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:  strings.TrimSpace(apiKey),
		Model:   model,
		HTTP:    &http.Client{Timeout: 120 * time.Second},
	}
}

type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type message struct {
	Role    string         `json:"role"`
	Content []contentBlock `json:"content"`
}

type tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type request struct {
	Model       string    `json:"model"`
	MaxTokens   int       `json:"max_tokens"`
	System      string    `json:"system,omitempty"`
	Messages    []message `json:"messages"`
	Tools       []tool    `json:"tools,omitempty"`
	Temperature *float64  `json:"temperature,omitempty"`
	Stream      bool      `json:"stream,omitempty"`
}

type response struct {
	ID         string         `json:"id"`
	Type       string         `json:"type"`
	Role       string         `json:"role"`
	Content    []contentBlock `json:"content"`
	StopReason string         `json:"stop_reason"`
	Usage      struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) buildRequest(req llm.ChatRequest, stream bool) request {
	model := req.Model
	if model == "" {
		model = c.Model
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	out := request{Model: model, MaxTokens: maxTokens, Stream: stream}
	var system []string
	for _, m := range req.Messages {
		switch m.Role {
		case llm.RoleSystem:
			if strings.TrimSpace(m.Content) != "" {
				system = append(system, m.Content)
			}
		case llm.RoleUser:
			appendBlocks(&out.Messages, "user", contentBlock{Type: "text", Text: m.Content})
		case llm.RoleAssistant:
			blocks := make([]contentBlock, 0, 1+len(m.ToolCalls))
			if m.Content != "" {
				blocks = append(blocks, contentBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				input := tc.Arguments
				if len(input) == 0 {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, contentBlock{
					Type: "tool_use", ID: tc.ID, Name: tc.Name, Input: input,
				})
			}
			if len(blocks) > 0 {
				appendBlocks(&out.Messages, "assistant", blocks...)
			}
		case llm.RoleTool:
			// Anthropic 用 user 消息里的 tool_result 回传工具结果。
			appendBlocks(&out.Messages, "user", contentBlock{
				Type: "tool_result", ToolUseID: m.ToolCallID, Content: m.Content,
			})
		}
	}
	if req.JSONMode {
		system = append(system, "Return exactly one JSON object and no surrounding prose.")
	}
	out.System = strings.Join(system, "\n\n")
	for _, t := range req.Tools {
		schema := t.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out.Tools = append(out.Tools, tool{Name: t.Name, Description: t.Description, InputSchema: schema})
	}
	if req.Temperature > 0 {
		t := req.Temperature
		if t > 1 {
			t = 1
		}
		out.Temperature = &t
	}
	return out
}

// appendBlocks 合并相邻的同角色消息：Anthropic 要求 user/assistant 交替，
// 多个工具结果必须放进同一条 user 消息。
func appendBlocks(messages *[]message, role string, blocks ...contentBlock) {
	if len(blocks) == 0 {
		return
	}
	if n := len(*messages); n > 0 && (*messages)[n-1].Role == role {
		(*messages)[n-1].Content = append((*messages)[n-1].Content, blocks...)
		return
	}
	*messages = append(*messages, message{Role: role, Content: blocks})
}

func convertResponse(rr *response) *llm.ChatResponse {
	msg := llm.Message{Role: llm.RoleAssistant}
	var text strings.Builder
	for _, block := range rr.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			args := block.Input
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
				ID: block.ID, Name: block.Name, Arguments: args,
			})
		}
	}
	msg.Content = text.String()
	finish := "stop"
	switch rr.StopReason {
	case "tool_use":
		finish = "tool_calls"
	case "max_tokens":
		finish = "length"
	case "end_turn", "stop_sequence", "":
		finish = "stop"
	}
	usage := llm.Usage{
		PromptTokens:     rr.Usage.InputTokens + rr.Usage.CacheReadInputTokens + rr.Usage.CacheCreationInputTokens,
		CompletionTokens: rr.Usage.OutputTokens,
	}
	// Anthropic 的 input_tokens 是不含缓存命中的新输入；缓存读取单独计。
	if rr.Usage.CacheReadInputTokens > 0 || rr.Usage.CacheCreationInputTokens > 0 {
		usage.PromptCacheHitTokens = rr.Usage.CacheReadInputTokens
		usage.PromptCacheMissTokens = rr.Usage.InputTokens + rr.Usage.CacheCreationInputTokens
		usage.CacheReported = true
	}
	return &llm.ChatResponse{Message: msg, FinishReason: finish, Usage: usage}
}

func (c *Client) endpoint(path string) string {
	base := strings.TrimRight(c.BaseURL, "/")
	if strings.HasSuffix(base, "/v1") {
		return base + strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

func (c *Client) Chat(ctx context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	payload, err := json.Marshal(c.buildRequest(req, false))
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/v1/messages"), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	c.setHeaders(httpReq)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anthropic: HTTP %d: %s", resp.StatusCode, truncate(string(raw), 1200))
	}
	var rr response
	if err := json.Unmarshal(raw, &rr); err != nil {
		return nil, fmt.Errorf("anthropic: parse reply: %w", err)
	}
	if rr.Error != nil {
		return nil, fmt.Errorf("anthropic: %s", rr.Error.Message)
	}
	if len(rr.Content) == 0 {
		return nil, fmt.Errorf("anthropic: empty content (stop_reason %q)", rr.StopReason)
	}
	return convertResponse(&rr), nil
}

// Stream 消费 Anthropic SSE。文本增量实时回调；工具调用在流结束后组装。
// 兼容网关不支持 SSE 时自动回退到非流式 Chat。
func (c *Client) Stream(ctx context.Context, req llm.ChatRequest, onDelta func(string)) (*llm.ChatResponse, error) {
	payload, err := json.Marshal(c.buildRequest(req, true))
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/v1/messages"), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	c.setHeaders(httpReq)
	httpReq.Header.Set("Accept", "text/event-stream")
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return c.Chat(ctx, req)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == http.StatusBadRequest && strings.Contains(string(raw), "stream") {
			return c.Chat(ctx, req)
		}
		return nil, fmt.Errorf("anthropic stream: HTTP %d: %s", resp.StatusCode, truncate(string(raw), 1200))
	}
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		var rr response
		if err := json.Unmarshal(raw, &rr); err != nil {
			return nil, fmt.Errorf("anthropic stream: parse reply: %w", err)
		}
		return convertResponse(&rr), nil
	}

	var text strings.Builder
	var blocks []contentBlock
	indexes := map[int]int{} // Anthropic content block index -> blocks 下标
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev struct {
			Type         string `json:"type"`
			Index        int    `json:"index"`
			ContentBlock *struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
				Text  string          `json:"text"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
			Message *response `json:"message"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "content_block_start":
			if ev.ContentBlock == nil {
				continue
			}
			block := contentBlock{Type: ev.ContentBlock.Type, ID: ev.ContentBlock.ID, Name: ev.ContentBlock.Name, Text: ev.ContentBlock.Text}
			if len(ev.ContentBlock.Input) > 0 {
				block.Input = ev.ContentBlock.Input
			}
			indexes[ev.Index] = len(blocks)
			blocks = append(blocks, block)
			if block.Type == "text" && block.Text != "" {
				text.WriteString(block.Text)
				if onDelta != nil {
					onDelta(block.Text)
				}
			}
		case "content_block_delta":
			if ev.Delta == nil {
				continue
			}
			pos, ok := indexes[ev.Index]
			if !ok || pos >= len(blocks) {
				continue
			}
			switch ev.Delta.Type {
			case "text_delta":
				blocks[pos].Text += ev.Delta.Text
				text.WriteString(ev.Delta.Text)
				if onDelta != nil {
					onDelta(ev.Delta.Text)
				}
			case "input_json_delta":
				blocks[pos].Input = append(blocks[pos].Input, []byte(ev.Delta.PartialJSON)...)
			}
		case "message_start":
			if ev.Message != nil && len(ev.Message.Content) > 0 {
				blocks = append(blocks, ev.Message.Content...)
				for i, block := range ev.Message.Content {
					indexes[i] = len(blocks) - len(ev.Message.Content) + i
					if block.Type == "text" {
						text.WriteString(block.Text)
					}
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("anthropic stream read: %w", err)
	}
	rr := response{Content: blocks, StopReason: "end_turn"}
	for i := range blocks {
		if blocks[i].Type == "tool_use" {
			rr.StopReason = "tool_use"
			break
		}
	}
	if len(blocks) == 0 {
		if strings.TrimSpace(text.String()) == "" {
			return c.Chat(ctx, req)
		}
		rr.Content = []contentBlock{{Type: "text", Text: text.String()}}
	}
	return convertResponse(&rr), nil
}

func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", apiVersion)
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
		// 一些 Anthropic 兼容网关只认 Bearer；同时发送不会影响官方 API。
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

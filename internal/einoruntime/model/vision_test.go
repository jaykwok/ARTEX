package model

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func sampleToolImageHistory() []*schema.Message {
	b64 := "AQIDBA=="
	return []*schema.Message{
		schema.UserMessage("inspect the screenshot"),
		{
			Role: schema.Assistant,
			ToolCalls: []schema.ToolCall{
				{ID: "call_img", Function: schema.FunctionCall{Name: "Read", Arguments: `{"file_path":"page.png"}`}},
				{ID: "call_txt", Function: schema.FunctionCall{Name: "Bash", Arguments: `{"command":"pwd"}`}},
			},
		},
		{
			Role:       schema.Tool,
			ToolCallID: "call_img",
			ToolName:   "Read",
			UserInputMultiContent: []schema.MessageInputPart{
				{Type: schema.ChatMessagePartTypeText, Text: "[图片已加载: page.png (64x64)]"},
				{
					Type: schema.ChatMessagePartTypeImageURL,
					Image: &schema.MessageInputImage{
						MessagePartCommon: schema.MessagePartCommon{
							Base64Data: &b64,
							MIMEType:   "image/jpeg",
						},
					},
					Extra: map[string]any{"path": "page.png"},
				},
			},
		},
		schema.ToolMessage("/work", "call_txt", schema.WithToolName("Bash")),
	}
}

func TestMultimodalToolResultWireFormats(t *testing.T) {
	t.Run("anthropic native multimodal tool_result", func(t *testing.T) {
		var rawBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"saw login form"}],"usage":{"input_tokens":10,"output_tokens":3}}`))
		}))
		defer srv.Close()

		cm, err := NewChatModel(Config{Format: FormatAnthropic, BaseURL: srv.URL, APIKey: "k", Model: "claude-x"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cm.Generate(context.Background(), sampleToolImageHistory()); err != nil {
			t.Fatal(err)
		}
		var req map[string]any
		if err := json.Unmarshal(rawBody, &req); err != nil {
			t.Fatal(err)
		}
		bodyStr := string(rawBody)
		if !strings.Contains(bodyStr, `"type":"tool_result"`) || !strings.Contains(bodyStr, `"type":"image"`) || !strings.Contains(bodyStr, `"data":"AQIDBA=="`) {
			t.Fatalf("expected multimodal anthropic tool_result, got: %s", bodyStr)
		}
	})

	t.Run("openai-responses native multimodal function_call_output", func(t *testing.T) {
		var rawBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":"saw login form"}]}],"usage":{"input_tokens":10,"output_tokens":3}}`))
		}))
		defer srv.Close()

		cm, err := NewChatModel(Config{Format: FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "gpt-5"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cm.Generate(context.Background(), sampleToolImageHistory()); err != nil {
			t.Fatal(err)
		}
		bodyStr := string(rawBody)
		if !strings.Contains(bodyStr, `"type":"function_call_output"`) || !strings.Contains(bodyStr, `"type":"input_image"`) || !strings.Contains(bodyStr, `data:image/jpeg;base64,AQIDBA==`) {
			t.Fatalf("expected multimodal responses output, got: %s", bodyStr)
		}
	})

	t.Run("openai-chat appends user image message after contiguous tool block", func(t *testing.T) {
		var rawBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"saw login form"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`))
		}))
		defer srv.Close()

		cm, err := NewChatModel(Config{Format: FormatOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "gpt-4o"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cm.Generate(context.Background(), sampleToolImageHistory()); err != nil {
			t.Fatal(err)
		}
		var req struct {
			Messages []struct {
				Role       string `json:"role"`
				ToolCallID string `json:"tool_call_id"`
				Content    any    `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(rawBody, &req); err != nil {
			t.Fatal(err)
		}
		// Order must be: user, assistant(2 tool_calls), tool(call_img), tool(call_txt), user(image_url).
		if len(req.Messages) != 5 {
			t.Fatalf("want 5 messages, got %d: %s", len(req.Messages), string(rawBody))
		}
		if req.Messages[2].Role != "tool" || req.Messages[2].ToolCallID != "call_img" ||
			req.Messages[3].Role != "tool" || req.Messages[3].ToolCallID != "call_txt" {
			t.Fatalf("contiguous tool block broken: %+v", req.Messages)
		}
		if req.Messages[4].Role != "user" {
			t.Fatalf("want follow-up user message with image, got role=%s", req.Messages[4].Role)
		}
		if !strings.Contains(string(rawBody), `data:image/jpeg;base64,AQIDBA==`) {
			t.Fatalf("missing image_url in follow-up user message: %s", string(rawBody))
		}
	})
}

func TestDisableVisionStripsImagesAndHTTP400AddsHint(t *testing.T) {
	t.Run("DisableVision strips image blocks before wire send", func(t *testing.T) {
		var rawBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
		}))
		defer srv.Close()

		cm, err := NewChatModel(Config{Format: FormatOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "deepseek-r1", DisableVision: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cm.Generate(context.Background(), sampleToolImageHistory()); err != nil {
			t.Fatal(err)
		}
		s := string(rawBody)
		if strings.Contains(s, "AQIDBA==") || strings.Contains(s, "image_url") {
			t.Fatalf("DisableVision leaked image payload: %s", s)
		}
		if !strings.Contains(s, "page.png") || !strings.Contains(s, "当前模型已关闭直接读图") {
			t.Fatalf("expected text placeholder referencing page.png, got: %s", s)
		}
	})

	t.Run("HTTP 400 vision rejection enriches error message while preserving status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"model does not support image input"}}`))
		}))
		defer srv.Close()

		cm, err := NewChatModel(Config{Format: FormatOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "text-only"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = cm.Generate(context.Background(), sampleToolImageHistory())
		if err == nil {
			t.Fatal("expected HTTP 400 error")
		}
		if StatusCode(err) != http.StatusBadRequest {
			t.Fatalf("StatusCode lost: got %d, err=%v", StatusCode(err), err)
		}
		if !strings.Contains(err.Error(), "支持直接读图") {
			t.Fatalf("expected actionable Chinese vision hint, got: %v", err)
		}
	})
}

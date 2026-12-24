package model

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

func collectStream(t *testing.T, sr *schema.StreamReader[*schema.Message]) ([]*schema.Message, error) {
	t.Helper()
	if sr == nil {
		return nil, nil
	}
	defer sr.Close()
	var out []*schema.Message
	for {
		c, err := sr.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out = append(out, c)
	}
}

func TestStreamRetryPolicyDefaultsAndBackoff(t *testing.T) {
	t.Parallel()
	if got := (Config{}).effectiveStreamRetries(); got != 2 {
		t.Fatalf("default effectiveStreamRetries=%d, want 2", got)
	}
	if got := (Config{StreamRetries: -1}).effectiveStreamRetries(); got != 0 {
		t.Fatalf("disabled effectiveStreamRetries=%d, want 0", got)
	}
	if got := (Config{StreamRetries: 5}).effectiveStreamRetries(); got != 5 {
		t.Fatalf("explicit effectiveStreamRetries=%d, want 5", got)
	}

	wantLadder := []time.Duration{
		500 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		4 * time.Second,
	}
	for i, want := range wantLadder {
		if got := streamRetryDelay(i, 0); got != want {
			t.Fatalf("streamRetryDelay(%d, 0)=%v, want %v", i, got, want)
		}
	}
	if got := streamRetryDelay(3, 250*time.Millisecond); got != 250*time.Millisecond {
		t.Fatalf("fixed streamRetryDelay=%v, want 250ms", got)
	}
}

// Reproduces the reported openai-responses pre-commit stream error: the endpoint
// returns HTTP 200 SSE and immediately emits an error event before any output.
func TestOpenAIResponsesStreamRetryPreCommit(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n <= 2 {
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"server_error\",\"message\":\"stream error\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: response.output_text.delta`,
			`data: {"type":"response.output_text.delta","delta":"hello"}`,
			``,
			`event: response.completed`,
			`data: {"type":"response.completed","response":{"status":"completed"}}`,
			``,
		}, "\n"))
	}))
	defer srv.Close()

	cm, err := NewChatModel(Config{
		Format:              FormatOpenAIResponses,
		BaseURL:             srv.URL,
		APIKey:              "sk-test",
		Model:               "gpt-5",
		StreamRetries:       3,
		StreamRetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	sr, err := cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	msg, err := schema.ConcatMessageStream(sr)
	if err != nil {
		t.Fatalf("ConcatMessageStream: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3 (1 initial + 2 retries)", calls.Load())
	}
	if msg.Content != "hello" {
		t.Fatalf("content=%q, want hello", msg.Content)
	}
}

// Leading non-committing Anthropic message_start (usage-only) followed by an
// overloaded SSE error is replayed cleanly without duplicating frames.
func TestAnthropicStreamRetryAfterNonCommittingMessageStart(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = io.WriteString(w, strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":0}}}`,
				``,
				`event: error`,
				`data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
				``,
			}, "\n"))
			return
		}
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"usage":{"input_tokens":20,"output_tokens":0}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"recovered"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			``,
		}, "\n"))
	}))
	defer srv.Close()

	cm, err := NewChatModel(Config{
		Format:              FormatAnthropic,
		BaseURL:             srv.URL,
		APIKey:              "sk-anth",
		Model:               "claude-sonnet-4",
		StreamRetries:       2,
		StreamRetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	sr, err := cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	chunks, err := collectStream(t, sr)
	if err != nil {
		t.Fatalf("collectStream: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d, want 2", calls.Load())
	}
	msg, err := schema.ConcatMessages(chunks)
	if err != nil {
		t.Fatalf("ConcatMessages: %v", err)
	}
	if msg.Content != "recovered" {
		t.Fatalf("content=%q, want recovered", msg.Content)
	}
	// First attempt's message_start (input_tokens=10) must not leak into output.
	if chunks[0].ResponseMeta == nil || chunks[0].ResponseMeta.Usage == nil || chunks[0].ResponseMeta.Usage.PromptTokens != 20 {
		t.Fatalf("first chunk usage=%+v, want input_tokens=20 from successful attempt", chunks[0].ResponseMeta)
	}
}

// Mid-stream transport drop before any substantive chunk on OpenAI Chat is retried.
func TestOpenAIChatStreamRetryPreCommitTransportDrop(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			// Write HTTP 200 headers with Content-Length larger than body, then
			// abruptly close the connection so the client sees unexpected EOF.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("ResponseWriter does not support Hijacker")
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: 500\r\n\r\n: keepalive\n\n")
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	cm, err := NewChatModel(Config{
		Format:              FormatOpenAI,
		BaseURL:             srv.URL,
		APIKey:              "sk-oai",
		Model:               "gpt-4o",
		StreamRetries:       2,
		StreamRetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	sr, err := cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	msg, err := schema.ConcatMessageStream(sr)
	if err != nil {
		t.Fatalf("ConcatMessageStream: %v", err)
	}
	if calls.Load() != 2 || msg.Content != "ok" {
		t.Fatalf("calls=%d content=%q, want 2 / ok", calls.Load(), msg.Content)
	}
}

// Once substantive output has been delivered, a subsequent stream error must
// surface unchanged without replaying (no duplicated text or tool calls).
func TestStreamRetryDoesNotReplayAfterCommit(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: response.output_text.delta`,
			`data: {"type":"response.output_text.delta","delta":"partial"}`,
			``,
			`event: error`,
			`data: {"type":"error","error":{"code":"server_error","message":"mid-stream drop"}}`,
			``,
		}, "\n"))
	}))
	defer srv.Close()

	cm, err := NewChatModel(Config{
		Format:              FormatOpenAIResponses,
		BaseURL:             srv.URL,
		APIKey:              "sk-test",
		Model:               "gpt-5",
		StreamRetries:       3,
		StreamRetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	sr, err := cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream open should succeed after first chunk commits, got %v", err)
	}
	chunks, err := collectStream(t, sr)
	if err == nil || !strings.Contains(err.Error(), "mid-stream drop") {
		t.Fatalf("expected mid-stream error, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("post-commit error must not replay: calls=%d, want 1", calls.Load())
	}
	if len(chunks) != 1 || chunks[0].Content != "partial" {
		t.Fatalf("chunks=%+v, want partial output preserved", chunks)
	}
}

func TestStreamRetryBudgetAndDisable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		streamRetries int
		wantCalls     int32
	}{
		{name: "budget_2", streamRetries: 2, wantCalls: 3},
		{name: "disabled", streamRetries: -1, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"server_error\",\"message\":\"stream error\"}}\n\n")
			}))
			defer srv.Close()

			cm, err := NewChatModel(Config{
				Format:              FormatOpenAIResponses,
				BaseURL:             srv.URL,
				APIKey:              "sk-test",
				Model:               "gpt-5",
				StreamRetries:       tc.streamRetries,
				StreamRetryInterval: time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			sr, err := cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
			if sr != nil {
				sr.Close()
			}
			if err == nil {
				t.Fatal("expected stream error after budget exhausted")
			}
			if calls.Load() != tc.wantCalls {
				t.Fatalf("calls=%d, want %d", calls.Load(), tc.wantCalls)
			}
		})
	}
}

func TestStreamRetrySkipsNonRetryableErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "quota_in_sse",
			status: http.StatusOK,
			body:   "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"insufficient_quota\",\"message\":\"You exceeded your current quota\"}}\n\n",
		},
		{
			name:   "prompt_too_long_in_sse",
			status: http.StatusOK,
			body:   "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"input is too long\"}}\n\n",
		},
		{
			name:   "http_401",
			status: http.StatusUnauthorized,
			body:   `{"error":{"message":"invalid api key"}}`,
		},
		{
			name:   "http_400",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"invalid request"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				if tc.status == http.StatusOK {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			cm, err := NewChatModel(Config{
				Format:              FormatOpenAIResponses,
				BaseURL:             srv.URL,
				APIKey:              "sk-test",
				Model:               "gpt-5",
				MaxRetries:          3,
				RetryInterval:       time.Millisecond,
				StreamRetries:       5,
				StreamRetryInterval: time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			sr, err := cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
			if sr != nil {
				sr.Close()
			}
			if err == nil {
				t.Fatal("expected error")
			}
			if calls.Load() != 1 {
				t.Fatalf("non-retryable error retried: calls=%d, want 1", calls.Load())
			}
		})
	}
}

// Establishment failures already exhaust MaxRetries inside doJSONRequest and
// MUST NOT be multiplied by StreamRetries.
func TestStreamRetryDoesNotMultiplyConnectRetries(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "service unavailable")
	}))
	defer srv.Close()

	cm, err := NewChatModel(Config{
		Format:              FormatOpenAIResponses,
		BaseURL:             srv.URL,
		APIKey:              "sk-test",
		Model:               "gpt-5",
		MaxRetries:          2,
		RetryInterval:       time.Millisecond,
		StreamRetries:       4,
		StreamRetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stream path: 1 initial + 2 connect retries = 3 (not 3 * 5 = 15).
	sr, err := cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if sr != nil {
		sr.Close()
	}
	if err == nil {
		t.Fatal("expected 503 error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected unwrapped *APIError 503, got %T %v", err, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("stream connect retries multiplied: calls=%d, want 3", calls.Load())
	}

	// Generate path: same guarantee.
	calls.Store(0)
	if _, err := cm.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")}); err == nil {
		t.Fatal("expected 503 error on Generate")
	}
	if calls.Load() != 3 {
		t.Fatalf("generate connect retries multiplied: calls=%d, want 3", calls.Load())
	}
}

func TestStreamRetryPreservedAcrossWithTools(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"server_error\",\"message\":\"stream error\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"with-tools-ok\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer srv.Close()

	base, err := NewChatModel(Config{
		Format:              FormatOpenAIResponses,
		BaseURL:             srv.URL,
		APIKey:              "sk-test",
		Model:               "gpt-5",
		StreamRetries:       2,
		StreamRetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ti, err := ToolInfoFromMap("ping", "ping tool", map[string]any{"type": "object", "properties": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := base.WithTools([]*schema.ToolInfo{ti})
	if err != nil {
		t.Fatal(err)
	}
	sr, err := bound.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	msg, err := schema.ConcatMessageStream(sr)
	if err != nil {
		t.Fatalf("ConcatMessageStream: %v", err)
	}
	if calls.Load() != 2 || msg.Content != "with-tools-ok" {
		t.Fatalf("calls=%d content=%q, want 2 / with-tools-ok", calls.Load(), msg.Content)
	}
}

func TestGenerateAndNonStreamingRetryOnPost200BodyError(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{"error":{"code":"server_error","message":"transient upstream drop"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"gen-ok"}]}]}`)
	}))
	defer srv.Close()

	cm, err := NewChatModel(Config{
		Format:              FormatOpenAIResponses,
		BaseURL:             srv.URL,
		APIKey:              "sk-test",
		Model:               "gpt-5",
		StreamRetries:       2,
		StreamRetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Non-streaming via WithNonStreaming(true) routes Stream -> Generate.
	sr, err := cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")}, WithNonStreaming(true))
	if err != nil {
		t.Fatalf("NonStreaming Stream: %v", err)
	}
	msg, err := schema.ConcatMessageStream(sr)
	if err != nil {
		t.Fatalf("ConcatMessageStream: %v", err)
	}
	if calls.Load() != 2 || msg.Content != "gen-ok" {
		t.Fatalf("calls=%d content=%q, want 2 / gen-ok", calls.Load(), msg.Content)
	}

	// Confirm transport error on connect is still NOT multiplied (e.g. closed server).
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()
	var attempts atomic.Int32
	baseRT := http.DefaultTransport
	hc := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		attempts.Add(1)
		return baseRT.RoundTrip(req)
	})}
	cmDead, err := NewChatModel(Config{
		Format:              FormatOpenAIResponses,
		BaseURL:             closedURL,
		APIKey:              "sk-test",
		Model:               "gpt-5",
		HTTPClient:          hc,
		MaxRetries:          1,
		RetryInterval:       time.Millisecond,
		StreamRetries:       3,
		StreamRetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmDead.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")}); err == nil {
		t.Fatal("expected dial error")
	}
	if attempts.Load() != 2 { // 1 initial + 1 connect retry; NOT 2 * 4 = 8
		t.Fatalf("connect dial error multiplied: attempts=%d, want 2", attempts.Load())
	}
}

func TestStreamRetryStopsOnContextCancelDuringBackoff(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"server_error\",\"message\":\"stream error\"}}\n\n")
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
	}))
	defer srv.Close()

	cm, err := NewChatModel(Config{
		Format:              FormatOpenAIResponses,
		BaseURL:             srv.URL,
		APIKey:              "sk-test",
		Model:               "gpt-5",
		StreamRetries:       5,
		StreamRetryInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	sr, err := cm.Stream(ctx, []*schema.Message{schema.UserMessage("hi")}, einomodel.WithMaxTokens(64))
	if sr != nil {
		sr.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancel during backoff took %v, expected prompt exit", elapsed)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d, want 1", calls.Load())
	}
}

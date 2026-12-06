package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	einomodel "github.com/Autumn-27/artex/internal/einoruntime/model"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
	"github.com/cloudwego/eino/schema"
)

func TestEinoChatModelCaptureSessionHeaderAndPromptCacheStability(t *testing.T) {
	t.Parallel()
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_eino","usage":{"input_tokens":15,"cache_read_input_tokens":10,"output_tokens":1}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	var (
		gotHeaders []string
		gotSystems []string
		lastWire   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = append(gotHeaders, r.Header.Get("x-artex-session"))
		b, _ := io.ReadAll(r.Body)
		lastWire = string(b)
		var parsed map[string]any
		_ = json.Unmarshal(b, &parsed)
		sysBytes, _ := json.Marshal(parsed["system"])
		gotSystems = append(gotSystems, string(sysBytes))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer srv.Close()

	cfg := Config{
		Format:           llm.FormatAnthropic,
		BaseURL:          srv.URL,
		APIKey:           "sk-test",
		Model:            "claude-eino",
		Stream:           true,
		SessionHeaderKey: "x-artex-session",
	}
	cm, err := cfg.NewChatModel()
	if err != nil {
		t.Fatalf("NewChatModel: %v", err)
	}
	ti, err := einomodel.ToolInfoFromMap("Bash", "run shell", map[string]any{
		"type":       "object",
		"properties": map[string]any{"command": map[string]any{"type": "string"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cm, err = cm.WithTools([]*schema.ToolInfo{ti})
	if err != nil {
		t.Fatal(err)
	}

	// Run 3 consecutive turns and assert byte-for-byte identical static system cache prefix
	// + sticky session header + byte-for-byte raw wire capture.
	history := []*schema.Message{
		schema.SystemMessage("static role prompt"),
		schema.SystemMessage("deferred tool catalog"),
	}
	var lastCapt *llmrec.Capture
	for turn := 0; turn < 3; turn++ {
		history = append(history, schema.UserMessage("turn"))
		ctx := einomodel.WithSessionID(context.Background(), "exp7-worker-i3")
		ctx, capt := llmrec.NewCapture(ctx)
		lastCapt = capt
		sr, err := cm.Stream(ctx, history, einomodel.WithDynamicBoundary(2))
		if err != nil {
			t.Fatalf("turn %d Stream: %v", turn, err)
		}
		msg, err := schema.ConcatMessageStream(sr)
		if err != nil {
			t.Fatalf("turn %d Concat: %v", turn, err)
		}
		if msg.Content != "ok" {
			t.Fatalf("turn %d content=%q", turn, msg.Content)
		}
		history = append(history, msg)
	}

	if len(gotHeaders) != 3 || gotHeaders[0] != "exp7-worker-i3" || gotHeaders[1] != "exp7-worker-i3" || gotHeaders[2] != "exp7-worker-i3" {
		t.Fatalf("session headers=%v", gotHeaders)
	}
	if gotSystems[0] != gotSystems[1] || gotSystems[1] != gotSystems[2] {
		t.Fatalf("static prompt cache prefix drifted across turns:\n0: %s\n1: %s\n2: %s", gotSystems[0], gotSystems[1], gotSystems[2])
	}
	if !strings.Contains(gotSystems[0], `"cache_control":{"type":"ephemeral"}`) {
		t.Fatalf("missing cache_control breakpoint in system prompt: %s", gotSystems[0])
	}
	if lastCapt.RawRequest() != lastWire {
		t.Fatalf("RawRequest mismatch:\n got: %q\nwant: %q", lastCapt.RawRequest(), lastWire)
	}
	if lastCapt.RawResponse() != sse {
		t.Fatalf("RawResponse mismatch:\n got: %q\nwant: %q", lastCapt.RawResponse(), sse)
	}
}

func TestEinoChatModelDoesNotRetryExplicitQuota429(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`)
	}))
	defer srv.Close()

	cm, err := ConfigFrom("openai", "gpt-4o", srv.URL, "sk-x", "").NewChatModel()
	if err != nil {
		t.Fatal(err)
	}
	_, err = cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("ping")})
	if err == nil || !IsQuotaExhaustedMessage(err.Error()) {
		t.Fatalf("expected explicit quota error, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("quota 429 retried %d times, want 1", calls.Load())
	}
}

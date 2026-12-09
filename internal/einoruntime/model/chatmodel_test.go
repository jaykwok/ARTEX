package model

import (
	"context"
	"encoding/json"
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

func TestAnthropicStreamAndConcatAndThinkingReplay(t *testing.T) {
	t.Parallel()
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":120,"cache_read_input_tokens":80,"cache_creation_input_tokens":20,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 1 "}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 2"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"checking"}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"id\"}"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	var bodies []map[string]any
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		bodies = append(bodies, m)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer srv.Close()

	base, err := NewChatModel(Config{
		Format:          FormatAnthropic,
		BaseURL:         srv.URL,
		APIKey:          "sk-ant",
		Model:           "claude-sonnet-4",
		ThinkingType:    "enabled",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	ti, err := ToolInfoFromMap("Bash", "run shell", map[string]any{
		"type":       "object",
		"properties": map[string]any{"command": map[string]any{"type": "string"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cm, err := base.WithTools([]*schema.ToolInfo{ti})
	if err != nil {
		t.Fatal(err)
	}
	// Ensure base model remained untouched.
	if len(base.tools) != 0 {
		t.Fatalf("WithTools mutated base model")
	}

	// Turn 1: stream with DynamicBoundary=2 across 2 system segments.
	in1 := []*schema.Message{
		schema.SystemMessage("static role prompt"),
		schema.SystemMessage("<available-deferred-tools>foo</available-deferred-tools>"),
		schema.UserMessage("go"),
	}
	sr, err := cm.Stream(context.Background(), in1, WithDynamicBoundary(2), einomodel.WithMaxTokens(2048))
	if err != nil {
		t.Fatalf("Stream turn 1: %v", err)
	}
	msg1, err := schema.ConcatMessageStream(sr)
	if err != nil {
		t.Fatalf("ConcatMessageStream: %v", err)
	}
	if paths[0] != "/v1/messages" {
		t.Fatalf("path=%q", paths[0])
	}
	if msg1.Content != "checking" {
		t.Fatalf("content=%q", msg1.Content)
	}
	if msg1.ReasoningContent != "step 1 step 2" {
		t.Fatalf("reasoning=%q", msg1.ReasoningContent)
	}
	if gotSig := ThinkingSignature(msg1); gotSig != "sig_abc" {
		t.Fatalf("signature=%q", gotSig)
	}
	if len(msg1.ToolCalls) != 1 || msg1.ToolCalls[0].ID != "toolu_1" || msg1.ToolCalls[0].Function.Name != "Bash" || msg1.ToolCalls[0].Function.Arguments != `{"command":"id"}` {
		t.Fatalf("toolCalls=%+v", msg1.ToolCalls)
	}
	if msg1.ResponseMeta == nil || msg1.ResponseMeta.FinishReason != "tool_calls" {
		t.Fatalf("meta=%+v", msg1.ResponseMeta)
	}
	u := msg1.ResponseMeta.Usage
	if u == nil || u.PromptTokens != 220 || u.CompletionTokens != 42 || u.PromptTokenDetails.CachedTokens != 80 || u.PromptTokenDetails.CacheWriteTokens != 20 {
		t.Fatalf("usage=%+v", u)
	}

	// Verify DynamicBoundary cache_control + decoupled thinking + output_config.
	sysArr, _ := bodies[0]["system"].([]any)
	if len(sysArr) != 2 {
		t.Fatalf("system=%v", bodies[0]["system"])
	}
	sys1, _ := sysArr[1].(map[string]any)
	if cc, _ := sys1["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("expected ephemeral cache_control on static boundary, got %v", sysArr)
	}
	if th, _ := bodies[0]["thinking"].(map[string]any); th["type"] != "enabled" {
		t.Fatalf("thinking=%v", bodies[0]["thinking"])
	}
	if oc, _ := bodies[0]["output_config"].(map[string]any); oc["effort"] != "high" {
		t.Fatalf("output_config=%v", bodies[0]["output_config"])
	}

	// Turn 2: replay msg1 with thinking enabled -> thinking+signature preserved; tool messages merged.
	in2 := append(in1, msg1, schema.ToolMessage("uid=0", "toolu_1"))
	sr2, err := cm.Stream(context.Background(), in2, WithDynamicBoundary(2))
	if err != nil {
		t.Fatalf("Stream turn 2: %v", err)
	}
	_, _ = schema.ConcatMessageStream(sr2)
	rawMsgs2, _ := json.Marshal(bodies[1]["messages"])
	if !strings.Contains(string(rawMsgs2), `"type":"thinking"`) || !strings.Contains(string(rawMsgs2), `"signature":"sig_abc"`) {
		t.Fatalf("expected thinking block with signature on replay, got %s", rawMsgs2)
	}

	// Turn 3: override WithThinking("disabled") -> thinking block stripped so Anthropic won't 400.
	sr3, err := cm.Stream(context.Background(), in2, WithThinking("disabled"))
	if err != nil {
		t.Fatalf("Stream turn 3: %v", err)
	}
	_, _ = schema.ConcatMessageStream(sr3)
	rawMsgs3, _ := json.Marshal(bodies[2]["messages"])
	if strings.Contains(string(rawMsgs3), `"type":"thinking"`) {
		t.Fatalf("thinking block must be stripped when disabled, got %s", rawMsgs3)
	}
	if th3, _ := bodies[2]["thinking"].(map[string]any); th3["type"] != "disabled" {
		t.Fatalf("expected per-call thinking=disabled, got %v", bodies[2]["thinking"])
	}
}

func TestOpenAIChatReasoningAliasesReplayMaxTokensAndEmptyRetry(t *testing.T) {
	t.Parallel()
	var reqCount atomic.Int32
	var seenBodies []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		seenBodies = append(seenBodies, m)

		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// Attempt 1: empty SSE response -> must trigger EmptyResponseRetries.
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		// Attempt 2: test reasoning alias priority + dedup + tool call + usage.
		sse := strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"reasoning":"alias-only"}}]}`,
			``,
			`data: {"choices":[{"index":0,"delta":{"reasoning":"dup","reasoning_content":"canonical"}}]}`,
			``,
			`data: {"choices":[{"index":0,"delta":{"reasoning_text":"-third"}}]}`,
			``,
			`data: {"choices":[{"index":0,"delta":{"content":"done"}}]}`,
			``,
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"path\":"}}]}}]}`,
			``,
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.txt\"}"}}]}}]}`,
			``,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":50,"completion_tokens":15,"total_tokens":65,"prompt_tokens_details":{"cached_tokens":30},"completion_tokens_details":{"reasoning_tokens":8}}}`,
			``,
			`data: [DONE]`,
			``,
		}, "\n")
		_, _ = io.WriteString(w, sse)
	}))
	defer srv.Close()

	cm, err := NewChatModel(Config{
		Format:                FormatOpenAI,
		BaseURL:               srv.URL,
		APIKey:                "sk-oai",
		Model:                 "gpt-5",
		MaxTokensField:        MaxTokensFieldCompletion,
		ThinkingType:          "enabled",
		ReasoningEffort:       "medium",
		EmptyResponseRetries:  2,
		EmptyResponseInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	prevAssistant := &schema.Message{
		Role:             schema.Assistant,
		Content:          "prior",
		ReasoningContent: "deepseek-thought",
	}
	sr, err := cm.Stream(context.Background(), []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("hi"),
		prevAssistant,
		schema.UserMessage("next"),
	}, einomodel.WithMaxTokens(1024))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	msg, err := schema.ConcatMessageStream(sr)
	if err != nil {
		t.Fatalf("ConcatMessageStream: %v", err)
	}
	if reqCount.Load() != 2 {
		t.Fatalf("expected 2 requests (1 empty + 1 retry), got %d", reqCount.Load())
	}
	if msg.ReasoningContent != "alias-onlycanonical-third" {
		t.Fatalf("reasoning=%q", msg.ReasoningContent)
	}
	if msg.Content != "done" {
		t.Fatalf("content=%q", msg.Content)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "call_1" || msg.ToolCalls[0].Function.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("toolCalls=%+v", msg.ToolCalls)
	}
	if msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil || msg.ResponseMeta.Usage.PromptTokenDetails.CachedTokens != 30 {
		t.Fatalf("usage=%+v", msg.ResponseMeta)
	}

	// Verify mutually exclusive max_completion_tokens and reasoning_content replay.
	b0 := seenBodies[0]
	if b0["max_completion_tokens"] != float64(1024) {
		t.Fatalf("max_completion_tokens=%v", b0["max_completion_tokens"])
	}
	if _, hasOld := b0["max_tokens"]; hasOld {
		t.Fatalf("must not send max_tokens when MaxTokensField=max_completion_tokens")
	}
	rawBody, _ := json.Marshal(b0)
	if !strings.Contains(string(rawBody), `"reasoning_content":"deepseek-thought"`) {
		t.Fatalf("expected assistant reasoning_content replay, got %s", rawBody)
	}
}

func TestOpenAIResponsesStreamAndGenerate(t *testing.T) {
	t.Parallel()
	sse := strings.Join([]string{
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","delta":"thinking..."}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"ok"}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"fc_1","name":"traffic_search"}}`,
		``,
		`event: response.function_call_arguments.delta`,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"host\":\"a.test\"}"}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":40,"output_tokens":12,"total_tokens":52,"input_tokens_details":{"cached_tokens":10},"output_tokens_details":{"reasoning_tokens":5}}}}`,
		``,
	}, "\n")

	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		if gotBody["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]},{"type":"message","content":[{"type":"output_text","text":"partial"}]}],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}`)
	}))
	defer srv.Close()

	cm, err := NewChatModel(Config{
		Format:          FormatOpenAIResponses,
		BaseURL:         srv.URL,
		APIKey:          "sk-resp",
		Model:           "gpt-5",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Streaming path.
	sr, err := cm.Stream(context.Background(), []*schema.Message{
		schema.SystemMessage("inst"),
		schema.UserMessage("scan"),
	}, einomodel.WithMaxTokens(512))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	msg, err := schema.ConcatMessageStream(sr)
	if err != nil {
		t.Fatalf("ConcatMessageStream: %v", err)
	}
	if gotPath != "/responses" {
		t.Fatalf("path=%q", gotPath)
	}
	if gotBody["instructions"] != "inst" || gotBody["max_output_tokens"] != float64(512) {
		t.Fatalf("body=%v", gotBody)
	}
	if msg.Content != "ok" || msg.ReasoningContent != "thinking..." {
		t.Fatalf("msg=%+v", msg)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "fc_1" || msg.ToolCalls[0].Function.Name != "traffic_search" {
		t.Fatalf("toolCalls=%+v", msg.ToolCalls)
	}
	if msg.ResponseMeta.FinishReason != "tool_calls" || msg.ResponseMeta.Usage.PromptTokenDetails.CachedTokens != 10 {
		t.Fatalf("meta=%+v", msg.ResponseMeta)
	}

	// Non-streaming fallback via WithNonStreaming(true).
	sr2, err := cm.Stream(context.Background(), []*schema.Message{schema.UserMessage("ping")}, WithNonStreaming(true))
	if err != nil {
		t.Fatalf("NonStreaming Stream: %v", err)
	}
	msg2, err := schema.ConcatMessageStream(sr2)
	if err != nil {
		t.Fatalf("ConcatMessageStream non-stream: %v", err)
	}
	if gotBody["stream"] != false {
		t.Fatalf("expected stream=false, got %v", gotBody["stream"])
	}
	if msg2.Content != "partial" || msg2.ReasoningContent != "plan" || msg2.ResponseMeta.FinishReason != "length" {
		t.Fatalf("msg2=%+v", msg2)
	}
}

func TestRetryPolicyAndQuotaNoRetryAndGetBodySnapshot(t *testing.T) {
	t.Parallel()
	// 1. Explicit quota 429 must NOT retry.
	var quotaCalls atomic.Int32
	quotaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		quotaCalls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`)
	}))
	defer quotaSrv.Close()

	qm, err := NewChatModel(Config{
		Format:        FormatOpenAI,
		BaseURL:       quotaSrv.URL,
		APIKey:        "k",
		Model:         "m",
		MaxRetries:    3,
		RetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := qm.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")}); err == nil || !IsQuotaExhaustedMessage(err.Error()) {
		t.Fatalf("expected quota error, got %v", err)
	}
	if quotaCalls.Load() != 1 {
		t.Fatalf("explicit quota error retried %d times, want 1", quotaCalls.Load())
	}

	// 2. Transient 503 retries and succeeds, and req.GetBody is populated for raw capture.
	var transientCalls atomic.Int32
	var capturedGetBody string
	rtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if transientCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "overloaded")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`)
	}))
	defer rtSrv.Close()

	baseRT := http.DefaultTransport
	hc := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		if req.GetBody != nil {
			if rc, err := req.GetBody(); err == nil {
				b, _ := io.ReadAll(rc)
				_ = rc.Close()
				capturedGetBody = string(b)
			}
		}
		return baseRT.RoundTrip(req)
	})}

	tm, err := NewChatModel(Config{
		Format:        FormatOpenAI,
		BaseURL:       rtSrv.URL,
		APIKey:        "k",
		Model:         "m",
		HTTPClient:    hc,
		MaxRetries:    2,
		RetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tm.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if out.Content != "ok" || transientCalls.Load() != 2 {
		t.Fatalf("out=%+v calls=%d", out, transientCalls.Load())
	}
	if !strings.Contains(capturedGetBody, `"model":"m"`) {
		t.Fatalf("GetBody snapshot missing: %q", capturedGetBody)
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAnthropicMessageTailCacheAndSkipsUnsignedThinking(t *testing.T) {
	t.Parallel()
	cm, err := NewChatModel(Config{
		Format:       FormatAnthropic,
		BaseURL:      "https://api.anthropic.com",
		APIKey:       "sk-test",
		Model:        "claude-sonnet-4",
		ThinkingType: "enabled",
	})
	if err != nil {
		t.Fatal(err)
	}
	ti, err := ToolInfoFromMap("Read", "read file", map[string]any{"type": "object", "properties": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	cmWithTools, err := cm.WithTools([]*schema.ToolInfo{ti})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate cross-provider failover: an assistant message with reasoning text
	// from OpenAI/DeepSeek has NO Anthropic signature and must not be emitted as
	// an unsigned thinking block (which Anthropic rejects with HTTP 400).
	unsignedAsst := &schema.Message{
		Role:             schema.Assistant,
		ReasoningContent: "reasoning from openai without anthropic signature",
		Content:          "first answer",
	}
	in := []*schema.Message{
		schema.SystemMessage("static prompt"),
		schema.UserMessage("q1"),
		unsignedAsst,
		schema.UserMessage("q2"),
	}
	raw, err := cmWithTools.(*ChatModel).buildAnthropicBody(in, cmWithTools.(*ChatModel).resolveOptions(nil), false)
	if err != nil {
		t.Fatalf("buildAnthropicBody: %v", err)
	}
	var body struct {
		Tools    []anthropicTool    `json:"tools"`
		Messages []anthropicMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Tools) != 1 || body.Tools[0].CacheControl == nil || body.Tools[0].CacheControl.Type != "ephemeral" {
		t.Fatalf("expected ephemeral cache_control on last tool, got %+v", body.Tools)
	}
	if strings.Contains(string(raw), `"type":"thinking"`) {
		t.Fatalf("unsigned thinking block must be omitted on Anthropic replay: %s", raw)
	}
	lastMsg := body.Messages[len(body.Messages)-1]
	lastBlk := lastMsg.Content[len(lastMsg.Content)-1]
	if lastBlk.CacheCtrl == nil || lastBlk.CacheCtrl.Type != "ephemeral" {
		t.Fatalf("expected sliding ephemeral cache_control on trailing message block, got %+v", lastMsg)
	}
}

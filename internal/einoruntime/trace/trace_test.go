package trace_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
	"github.com/jaykwok/artex/internal/einoruntime/trace"
)

type scriptedModel struct {
	mu       sync.Mutex
	calls    int
	typeName string
	streamFn func(call int) []*schema.Message
	errFn    func(call int) error
}

func (m *scriptedModel) GetType() string { return m.typeName }

func (m *scriptedModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func (m *scriptedModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	sr, err := m.Stream(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	defer sr.Close()
	var msgs []*schema.Message
	for {
		msg, rErr := sr.Recv()
		if rErr != nil {
			break
		}
		msgs = append(msgs, msg)
	}
	return schema.ConcatMessages(msgs)
}

func (m *scriptedModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.mu.Unlock()
	if m.errFn != nil {
		if err := m.errFn(call); err != nil {
			return nil, err
		}
	}
	chunks := m.streamFn(call)
	sr, sw := schema.Pipe[*schema.Message](len(chunks) + 1)
	go func() {
		defer sw.Close()
		for _, c := range chunks {
			sw.Send(c, nil)
		}
	}()
	return sr, nil
}

type delegateTool struct {
	childModel        model.ToolCallingChatModel
	rec               *trace.Recorder
	seenSessionTrace  string
	seenParentContext string
}

func (d *delegateTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: "Delegate",
		Desc: "Invoke a nested Eino subagent",
	}, nil
}

func (d *delegateTool) InvokableRun(ctx context.Context, _ string, _ ...einotool.Option) (string, error) {
	if v, ok := adk.GetSessionValue(ctx, "trace_id"); ok {
		d.seenSessionTrace, _ = v.(string)
	}
	d.seenParentContext = trace.TraceIDFrom(ctx)
	res := runner.Run(ctx, runner.Options{
		Name:          "subagent-recon",
		Model:         d.childModel,
		TraceRecorder: d.rec,
	}, "inspect target")
	return res.Text, res.Err
}

func waitSpans(t *testing.T, rec *trace.Recorder, want int) []trace.Span {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		spans := rec.List(trace.Filter{Limit: 100})
		if len(spans) >= want {
			return spans
		}
		time.Sleep(15 * time.Millisecond)
	}
	spans := rec.List(trace.Filter{Limit: 100})
	t.Fatalf("timed out waiting for %d spans, got %d: %+v", want, len(spans), spans)
	return nil
}

func TestEinoCallbacksNestedSubagentTraceAndUsage(t *testing.T) {
	rec := trace.NewRecorder(64, false)

	childModel := &scriptedModel{
		typeName: "child-llm",
		streamFn: func(_ int) []*schema.Message {
			return []*schema.Message{
				{
					Role:    schema.Assistant,
					Content: "subagent findings",
					ResponseMeta: &schema.ResponseMeta{
						Usage: &schema.TokenUsage{PromptTokens: 20, CompletionTokens: 7},
					},
				},
			}
		},
	}
	tool := &delegateTool{childModel: childModel, rec: rec}

	parentModel := &scriptedModel{
		typeName: "parent-llm",
		streamFn: func(call int) []*schema.Message {
			if call == 1 {
				return []*schema.Message{
					{
						Role: schema.Assistant,
						ToolCalls: []schema.ToolCall{
							{
								ID:       "call_1",
								Function: schema.FunctionCall{Name: "Delegate", Arguments: `{}`},
							},
						},
						ResponseMeta: &schema.ResponseMeta{
							Usage: &schema.TokenUsage{PromptTokens: 50, CompletionTokens: 12},
						},
					},
				}
			}
			return []*schema.Message{
				{Role: schema.Assistant, Content: "all "},
				{
					Role:    schema.Assistant,
					Content: "done",
					ResponseMeta: &schema.ResponseMeta{
						Usage: &schema.TokenUsage{PromptTokens: 80, CompletionTokens: 15},
					},
				},
			}
		},
	}

	ctx := trace.WithRoot(context.Background(), trace.RootMeta{
		TraceID:   "tr_fixed_001",
		TaskID:    "42",
		SessionID: "conv-7",
	})
	res := runner.Run(ctx, runner.Options{
		Name:          "parent-worker",
		Model:         parentModel,
		Tools:         []einotool.BaseTool{tool},
		TraceRecorder: rec,
	}, "start recon")
	if res.Err != nil {
		t.Fatalf("runner.Run error: %v", res.Err)
	}
	if res.Text != "all done" {
		t.Fatalf("runner.Run text = %q, want %q", res.Text, "all done")
	}
	if tool.seenSessionTrace != "tr_fixed_001" {
		t.Fatalf("adk.GetSessionValue(trace_id) = %q, want %q", tool.seenSessionTrace, "tr_fixed_001")
	}
	if tool.seenParentContext != "tr_fixed_001" {
		t.Fatalf("trace.TraceIDFrom(ctx) in tool = %q, want %q", tool.seenParentContext, "tr_fixed_001")
	}

	// Expected spans (exact count proves nested subagent did NOT double-register):
	// 1. Agent: parent-worker
	// 2. ChatModel: parent-llm (call 1)
	// 3. Tool: Delegate
	// 4. Agent: subagent-recon
	// 5. ChatModel: child-llm
	// 6. ChatModel: parent-llm (call 2)
	spans := waitSpans(t, rec, 6)
	time.Sleep(50 * time.Millisecond)
	if all := rec.List(trace.Filter{Limit: 100}); len(all) != 6 {
		t.Fatalf("expected exactly 6 spans (no duplicates), got %d: %+v", len(all), all)
	}

	byKey := map[string]trace.Span{}
	var parentModels []trace.Span
	for _, sp := range spans {
		if sp.TraceID != "tr_fixed_001" {
			t.Errorf("span %+v has wrong trace_id", sp)
		}
		if sp.TaskID != "42" || sp.SessionID != "conv-7" {
			t.Errorf("span %+v missing task/session metadata", sp)
		}
		if sp.Status != "ok" {
			t.Errorf("span %+v status=%q, want ok", sp, sp.Status)
		}
		if sp.Component == "ChatModel" && sp.Type == "parent-llm" {
			parentModels = append(parentModels, sp)
		} else {
			byKey[sp.Component+":"+sp.Name] = sp
		}
	}

	parentAgent := byKey["Agent:parent-worker"]
	delegateSpan := byKey["Tool:Delegate"]
	childAgent := byKey["Agent:subagent-recon"]
	childModelSpan := byKey["ChatModel:child-llm"]

	if parentAgent.SpanID == "" || delegateSpan.SpanID == "" || childAgent.SpanID == "" || childModelSpan.SpanID == "" {
		t.Fatalf("missing expected spans: %+v", spans)
	}
	if delegateSpan.ParentSpanID != parentAgent.SpanID {
		t.Errorf("Tool:Delegate parent=%q, want parentAgent=%q", delegateSpan.ParentSpanID, parentAgent.SpanID)
	}
	if childAgent.ParentSpanID != delegateSpan.SpanID {
		t.Errorf("Agent:subagent-recon parent=%q, want Tool:Delegate=%q", childAgent.ParentSpanID, delegateSpan.SpanID)
	}
	if childModelSpan.ParentSpanID != childAgent.SpanID {
		t.Errorf("ChatModel:child-llm parent=%q, want subagent=%q", childModelSpan.ParentSpanID, childAgent.SpanID)
	}
	if childModelSpan.InputTokens != 20 || childModelSpan.OutputTokens != 7 {
		t.Errorf("child model tokens = (%d,%d), want (20,7)", childModelSpan.InputTokens, childModelSpan.OutputTokens)
	}
	if len(parentModels) != 2 {
		t.Fatalf("expected 2 parent model spans, got %d", len(parentModels))
	}
	for _, pm := range parentModels {
		if pm.ParentSpanID != parentAgent.SpanID {
			t.Errorf("parent ChatModel parent=%q, want parentAgent=%q", pm.ParentSpanID, parentAgent.SpanID)
		}
	}
}

func TestRecorderRingBufferFilterAndErrorSpan(t *testing.T) {
	rec := trace.NewRecorder(3, false)
	for i := 0; i < 5; i++ {
		rec.Record(trace.Span{
			TraceID:   "tr_a",
			SpanID:    "sp",
			TaskID:    "10",
			Component: "Tool",
			Name:      "Bash",
			Status:    "ok",
		})
	}
	if got := rec.List(trace.Filter{TaskID: "10"}); len(got) != 3 {
		t.Fatalf("ring buffer cap=3 returned %d spans", len(got))
	}

	errRec := trace.NewRecorder(16, false)
	badModel := &scriptedModel{
		typeName: "broken-llm",
		errFn:    func(_ int) error { return errors.New("upstream 502") },
	}
	res := runner.Run(context.Background(), runner.Options{
		Name:          "err-agent",
		Model:         badModel,
		TraceRecorder: errRec,
	}, "hello")
	if res.Err == nil {
		t.Fatalf("expected error from broken model")
	}
	spans := waitSpans(t, errRec, 2)
	var sawModelErr, sawAgentErr bool
	for _, sp := range spans {
		if sp.Component == "ChatModel" && sp.Status == "error" && sp.Error != "" {
			sawModelErr = true
		}
		if sp.Component == "Agent" && sp.Status == "error" && sp.Error != "" {
			sawAgentErr = true
		}
	}
	if !sawModelErr || !sawAgentErr {
		t.Fatalf("expected both ChatModel and Agent error spans, got %+v", spans)
	}
}

func TestTraceSanitizesAndBoundsUpstreamAPIErrors(t *testing.T) {
	rec := trace.NewRecorder(16, false)
	hugeBody := "Authorization: Bearer supersecret_token_12345 sk-ant-secret987654321 " + strings.Repeat("A", 4096)
	badModel := &scriptedModel{
		typeName: "upstream-err-llm",
		errFn: func(_ int) error {
			return &einomodel.APIError{
				Provider:   "anthropic",
				StatusCode: 502,
				Body:       hugeBody,
			}
		},
	}
	_ = runner.Run(context.Background(), runner.Options{
		Name:          "sanitize-agent",
		Model:         badModel,
		TraceRecorder: rec,
	}, "hi")

	spans := waitSpans(t, rec, 2)
	for _, sp := range spans {
		if sp.Status != "error" {
			continue
		}
		if strings.Contains(sp.Error, "supersecret_token_12345") || strings.Contains(sp.Error, "sk-ant-secret987654321") {
			t.Fatalf("trace span leaked secret in Error: %q", sp.Error)
		}
		if len([]rune(sp.Error)) > 260 {
			t.Fatalf("trace span Error exceeded cap (%d runes): %q", len([]rune(sp.Error)), sp.Error)
		}
		if !strings.Contains(sp.Error, "anthropic http 502") {
			t.Fatalf("trace span Error lost provider/status summary: %q", sp.Error)
		}
	}
}

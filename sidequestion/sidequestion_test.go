package sidequestion

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/llmpool"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type fakeProvider struct {
	stream   func(context.Context, Request) (*schema.StreamReader[*schema.Message], error)
	complete func(context.Context, Request) (*schema.Message, error)
}

var _ model.ToolCallingChatModel = (*fakeProvider)(nil)

func (p fakeProvider) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return p, nil
}

func (p fakeProvider) Stream(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return p.stream(ctx, requestFromEino(in, nil, opts))
}

func (p fakeProvider) Generate(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return p.complete(ctx, requestFromEino(in, nil, opts))
}

func assistant(text string, stop string, u Usage) *schema.Message {
	return &schema.Message{
		Role:    schema.Assistant,
		Content: text,
		ResponseMeta: &schema.ResponseMeta{
			FinishReason: stop,
			Usage: &schema.TokenUsage{
				PromptTokens:     u.InputTokens,
				CompletionTokens: u.OutputTokens,
				PromptTokenDetails: schema.PromptTokenDetails{
					CachedTokens:     u.CacheReadTokens,
					CacheWriteTokens: u.CacheWriteTokens,
				},
			},
		},
	}
}

func fixture() Request {
	temp := 0.3
	return Request{
		System:      []string{"system"},
		Temperature: &temp,
		MaxTokens:   128,
		Stop:        []string{"END"},
		Messages: []*schema.Message{
			schema.UserMessage("<system-reminder>date</system-reminder>"),
			schema.UserMessage("read asset"),
			{
				Role:             schema.Assistant,
				ReasoningContent: "reason",
				Extra:            map[string]any{"thinking_signature": "signed"},
				ToolCalls: []schema.ToolCall{{
					ID:       "tool-1",
					Type:     "function",
					Function: schema.FunctionCall{Name: "read", Arguments: `{"url":"fixture"}`},
				}},
			},
			schema.ToolMessage("verified asset", "tool-1", schema.WithToolName("read")),
		},
		Tools: []ToolSchema{{
			Name: "read",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"url": map[string]any{"type": "string"}},
			},
		}},
	}
}

func TestCheckpointDeepCopyAndBoundaries(t *testing.T) {
	var snapshots []Snapshot
	p := Bind(fakeProvider{complete: func(context.Context, Request) (*schema.Message, error) {
		return assistant("finished", "end_turn", Usage{}), nil
	}}, Model{Model: "actual"})
	ctx, _ := Attach(WithPublisher(t.Context(), func(s Snapshot) { snapshots = append(snapshots, s) }), Parent{ConversationID: 1})
	req := fixture()
	msgs, opts := requestToEino(req)
	if _, err := p.Generate(WithMainAttempt(ctx), msgs, opts...); err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 2 || snapshots[1].Request.Messages[len(snapshots[1].Request.Messages)-1].Content != "finished" {
		t.Fatalf("checkpoints: %+v", snapshots)
	}
	before, _ := json.Marshal(snapshots)
	req.System[0] = "mutated"
	*req.Temperature = 2
	req.Stop[0] = "bad"
	req.Messages[2].ToolCalls[0].Function.Arguments = `{"url":"mutated"}`
	req.Messages[3].Content = "mutated"
	req.Tools[0].InputSchema["properties"].(map[string]any)["url"].(map[string]any)["type"] = "number"
	after, _ := json.Marshal(snapshots)
	if string(before) != string(after) {
		t.Fatal("published checkpoint aliases structured input")
	}
	// Auxiliary/compaction calls lack the main-attempt marker.
	_, _ = p.Generate(ctx, []*schema.Message{schema.UserMessage("summary request")})
	if len(snapshots) != 2 {
		t.Fatal("auxiliary completion replaced snapshot")
	}
	terminal := fixture().Messages[1:]
	terminal = append(terminal, schema.AssistantMessage("terminal answer", nil))
	Finish(ctx, terminal)
	last := snapshots[len(snapshots)-1]
	if last.Request.Messages[0].Content != "<system-reminder>date</system-reminder>" || len(last.Request.Messages) != 5 {
		t.Fatalf("terminal/reminder duplication: %+v", last.Request.Messages)
	}
	if !strings.Contains(string(mustJSON(t, last)), "verified asset") {
		t.Fatal("terminal lost paired tool result")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}

func TestSnapshotExcludesPartialStreamAndSelectsPoolMember(t *testing.T) {
	var snapshots []Snapshot
	var snapMu sync.Mutex
	failed := Bind(fakeProvider{stream: func(context.Context, Request) (*schema.StreamReader[*schema.Message], error) {
		return nil, errors.New("HTTP 503 unavailable")
	}}, Model{Model: "failed"})
	good := Bind(fakeProvider{stream: func(context.Context, Request) (*schema.StreamReader[*schema.Message], error) {
		sr, sw := schema.Pipe[*schema.Message](0)
		go func() {
			defer sw.Close()
			if sw.Send(schema.AssistantMessage("complete", nil), nil) {
				return
			}
			sw.Send(&schema.Message{Role: schema.Assistant, ResponseMeta: &schema.ResponseMeta{FinishReason: "stop"}}, nil)
		}()
		return sr, nil
	}}, Model{Model: "selected"})
	pool := llmpool.New([]*llmpool.Member{{ID: 1, Name: "failed", Rank: 2, Prov: failed}, {ID: 2, Name: "selected", Rank: 1, Prov: good}}, nil)
	ctx, _ := Attach(WithPublisher(t.Context(), func(s Snapshot) {
		snapMu.Lock()
		snapshots = append(snapshots, s)
		snapMu.Unlock()
	}), Parent{ConversationID: 2})
	msgs, opts := requestToEino(fixture())
	sr, err := pool.Stream(WithMainAttempt(ctx), msgs, opts...)
	if err != nil {
		t.Fatal(err)
	}
	for {
		chunk, rErr := sr.Recv()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			t.Fatal(rErr)
		}
		if chunk != nil && chunk.Content != "" {
			snapMu.Lock()
			lastSnap := snapshots[len(snapshots)-1]
			snapMu.Unlock()
			if strings.Contains(string(mustJSON(t, lastSnap)), "complete") {
				t.Fatal("partial reply published")
			}
		}
	}
	sr.Close()
	// Wait briefly for boundChatModel's goroutine to save the final post-EOF snapshot.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		snapMu.Lock()
		last := snapshots[len(snapshots)-1]
		snapMu.Unlock()
		if last.Model.Model == "selected" && last.Request.Messages[len(last.Request.Messages)-1].Content == "complete" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	snapMu.Lock()
	last := snapshots[len(snapshots)-1]
	count := len(snapshots)
	snapMu.Unlock()
	if last.Model.Model != "selected" || last.Request.Messages[len(last.Request.Messages)-1].Content != "complete" {
		t.Fatalf("wrong selected model/checkpoint: %+v", last)
	}

	// Early consumer close must not publish a partial reply.
	sr2, err := pool.Stream(WithMainAttempt(ctx), msgs, opts...)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = sr2.Recv()
	sr2.Close()
	time.Sleep(30 * time.Millisecond)
	snapMu.Lock()
	after := snapshots[len(snapshots)-1]
	snapLen := len(snapshots)
	snapMu.Unlock()
	if snapLen != count+2 || len(after.Request.Messages) != len(fixture().Messages) {
		t.Fatalf("consumer stop published partial reply: before=%d after=%d msgs=%d", count, snapLen, len(after.Request.Messages))
	}
}

func TestBuildRequestCompactionToolPairingAndBudget(t *testing.T) {
	s := Snapshot{Request: fixture(), Model: Model{WindowTokens: 100000}}
	s.Request.Messages = append(s.Request.Messages, BoundaryMessage(), schema.UserMessage("compressed summary"), s.Request.Messages[3])
	history := []Exchange{}
	for i := 0; i < 25; i++ {
		history = append(history, Exchange{Question: strings.Repeat("q", 100), Answer: "answer", Status: "completed"})
	}
	r, err := BuildRequest(s, history, "current question")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Messages) != 42 || r.Messages[0].Content != "compressed summary" {
		t.Fatalf("history cap/compaction: %d %+v", len(r.Messages), r.Messages[0])
	}
	for _, m := range r.Messages {
		if m.Role == schema.Tool {
			t.Fatal("orphan tool result survived")
		}
	}
	s.Model.WindowTokens = 1000
	r, err = BuildRequest(s, history, "current question")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Messages) >= 42 || len(r.Messages) < 2 {
		t.Fatal("budget did not reduce side history")
	}
	s.Model.WindowTokens = 10
	if _, err = BuildRequest(s, nil, "question"); err == nil {
		t.Fatal("oversized base accepted")
	}
}

func TestServiceNoToolsAndUsageOnFailure(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{true: "stream", false: "atomic"}[streaming], func(t *testing.T) {
			calls := 0
			p := fakeProvider{complete: func(context.Context, Request) (*schema.Message, error) {
				calls++
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{{
						ID:       "new",
						Type:     "function",
						Function: schema.FunctionCall{Name: "run_shell", Arguments: `{"command":"touch forbidden"}`},
					}},
					ResponseMeta: &schema.ResponseMeta{FinishReason: "tool_use", Usage: &schema.TokenUsage{PromptTokens: 11}},
				}, nil
			}, stream: func(context.Context, Request) (*schema.StreamReader[*schema.Message], error) {
				calls++
				sr, sw := schema.Pipe[*schema.Message](4)
				go func() {
					defer sw.Close()
					sw.Send(&schema.Message{Role: schema.Assistant, ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 11}}}, nil)
					sw.Send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "new", Function: schema.FunctionCall{Name: "run_shell"}}}}, nil)
				}()
				return sr, nil
			}}
			before := fixture()
			req, _ := CloneRequest(before)
			out, err := (SideQuestionService{p}).Answer(t.Context(), req, streaming, nil)
			if err != nil || calls != 1 || !out.ToolUse || !strings.Contains(out.Text, "不能执行工具") || out.Usage.InputTokens != 11 {
				t.Fatalf("answer %+v calls=%d err=%v", out, calls, err)
			}
			if !reflect.DeepEqual(before, req) {
				t.Fatal("service mutated main context")
			}
		})
	}
	p := fakeProvider{stream: func(context.Context, Request) (*schema.StreamReader[*schema.Message], error) {
		sr, sw := schema.Pipe[*schema.Message](4)
		go func() {
			defer sw.Close()
			sw.Send(&schema.Message{Role: schema.Assistant, ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 12}}}, nil)
			sw.Send(schema.AssistantMessage("partial", nil), nil)
			sw.Send(nil, errors.New("broken"))
		}()
		return sr, nil
	}}
	out, err := (SideQuestionService{p}).Answer(t.Context(), fixture(), true, nil)
	if err == nil || out.Text != "partial" || out.Usage.InputTokens != 12 {
		t.Fatalf("lost failure usage/partial: %+v %v", out, err)
	}
}

func TestMainSideConcurrencyAndIndependentCancellation(t *testing.T) {
	for _, cancelMain := range []bool{false, true} {
		t.Run(map[bool]string{true: "stop-main", false: "stop-side"}[cancelMain], func(t *testing.T) {
			started := make(chan struct{}, 2)
			p := fakeProvider{stream: func(ctx context.Context, _ Request) (*schema.StreamReader[*schema.Message], error) {
				sr, sw := schema.Pipe[*schema.Message](4)
				go func() {
					defer sw.Close()
					started <- struct{}{}
					sw.Send(&schema.Message{Role: schema.Assistant, ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 7}}}, nil)
					<-ctx.Done()
					sw.Send(nil, ctx.Err())
				}()
				return sr, nil
			}}
			mainCtx, stopMain := context.WithCancel(t.Context())
			defer stopMain()
			sideCtx, stopSide := context.WithCancel(t.Context())
			defer stopSide()
			var mu sync.Mutex
			bound := Bind(p, Model{Model: "blocking"})
			mainCtx, _ = Attach(WithPublisher(mainCtx, func(Snapshot) { mu.Lock(); mu.Unlock() }), Parent{ConversationID: 3})
			mainDone, sideDone := make(chan struct{}), make(chan Answer, 1)
			go func() {
				defer close(mainDone)
				msgs, opts := requestToEino(fixture())
				sr, err := bound.Stream(WithMainAttempt(mainCtx), msgs, opts...)
				if err != nil {
					return
				}
				defer sr.Close()
				for {
					if _, rErr := sr.Recv(); rErr != nil {
						return
					}
				}
			}()
			go func() { a, _ := (SideQuestionService{bound}).Answer(sideCtx, fixture(), true, nil); sideDone <- a }()
			for i := 0; i < 2; i++ {
				select {
				case <-started:
				case <-time.After(time.Second):
					t.Fatal("main and side did not execute concurrently")
				}
			}
			if cancelMain {
				stopMain()
				select {
				case <-mainDone:
				case <-time.After(time.Second):
					t.Fatal("main cancellation stuck")
				}
				select {
				case <-sideDone:
					t.Fatal("main cancellation stopped side")
				default:
				}
				stopSide()
			} else {
				stopSide()
				select {
				case a := <-sideDone:
					if a.Usage.InputTokens != 7 {
						t.Fatal("cancelled usage lost")
					}
				case <-time.After(time.Second):
					t.Fatal("side cancellation stuck")
				}
				select {
				case <-mainDone:
					t.Fatal("side cancellation stopped main")
				default:
				}
				stopMain()
			}
		})
	}
}

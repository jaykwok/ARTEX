package runner

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/einoruntime/checkpoint"
	"github.com/Autumn-27/artex/internal/einoruntime/middleware"
	"github.com/Autumn-27/artex/internal/einoruntime/tools"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

type testChatModel struct {
	mu      sync.Mutex
	calls   int
	handler func(call int, msgs []*schema.Message) (*schema.Message, error)
}

func (m *testChatModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}
func (m *testChatModel) Generate(_ context.Context, msgs []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	m.mu.Unlock()
	return m.handler(n, msgs)
}
func (m *testChatModel) Stream(ctx context.Context, msgs []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, msgs, opts...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr, nil
}

func TestRunnerPersistsSessionAndRunsFinalizerContinuation(t *testing.T) {
	ctx := context.Background()
	pg, err := db.Open(filepath.Join(t.TempDir(), "runner.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()

	task, err := pg.CreateTask("runner desc", "runner goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	owner := db.EinoOwner{TaskID: task.ID, ExplorationID: task.ExplorationID}
	sessStore := checkpoint.NewSessionStore(pg)

	writes := 0
	bashTool := tools.NewFuncTool("Bash", "run shell", map[string]any{"type": "object", "properties": map[string]any{}}, false, false,
		func(_ context.Context, _ string) (string, error) { return "uid=0", nil })
	factTool := tools.NewFuncTool("record_fact", "record fact", map[string]any{"type": "object", "properties": map[string]any{}}, false, false,
		func(_ context.Context, _ string) (string, error) { writes++; return "ok", nil })

	// Call 1: runs Bash; Call 2: tries to stop without writeback -> Finalizer nudges!;
	// Call 3: calls record_fact; Call 4: finishes cleanly!
	cm := &testChatModel{
		handler: func(call int, _ []*schema.Message) (*schema.Message, error) {
			i0 := 0
			switch call {
			case 1:
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{{
						Index: &i0, ID: "t1", Type: "function", Function: schema.FunctionCall{Name: "Bash", Arguments: `{}`},
					}},
					ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 10, CompletionTokens: 5}},
				}, nil
			case 2:
				return &schema.Message{
					Role:         schema.Assistant,
					Content:      "forgot to record",
					ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 20, CompletionTokens: 6}},
				}, nil
			case 3:
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{{
						Index: &i0, ID: "t2", Type: "function", Function: schema.FunctionCall{Name: "record_fact", Arguments: `{}`},
					}},
				}, nil
			default:
				return &schema.Message{
					Role:             schema.Assistant,
					ReasoningContent: "done thinking",
					Content:          "recorded root shell",
					ResponseMeta:     &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 30, CompletionTokens: 7}},
				}, nil
			}
		},
	}

	var events []EventKind
	res := Run(ctx, Options{
		Name:         "worker",
		Model:        cm,
		SystemPrompt: []string{"worker prompt"},
		Tools:        []einotool.BaseTool{bashTool, factTool},
		Finalizer:    middleware.NewWorkerFinalizerMiddleware(func() int { return 0 }, func() int { return writes }),
		SessionStore: sessStore,
		SessionID:    "exp-runner-worker-i1",
		SessionOwner: owner,
		OnEvent: func(ev Event) {
			events = append(events, ev.Kind)
		},
	}, "check host")

	if res.Err != nil || res.Reason != middleware.ReasonCompleted || res.Text != "recorded root shell" {
		t.Fatalf("res=%+v", res)
	}
	if writes != 1 {
		t.Fatalf("writes=%d want 1", writes)
	}
	if res.Usage.InputTokens != 60 || res.Usage.OutputTokens != 18 {
		t.Fatalf("usage=%+v", res.Usage)
	}

	// Verify SQLite eino_sessions persisted the full conversation.
	loaded, err := sessStore.Load(ctx, "exp-runner-worker-i1")
	if err != nil || len(loaded) < 4 {
		t.Fatalf("persisted session len=%d err=%v", len(loaded), err)
	}
}

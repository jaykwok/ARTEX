package runner

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	"github.com/jaykwok/artex/internal/einoruntime/tools"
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

func TestRunnerPersistsReactive413CompactionAcrossTurnsAndSession(t *testing.T) {
	ctx := context.Background()
	pg, err := db.Open(filepath.Join(t.TempDir(), "compact413.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()

	task, err := pg.CreateTask("413 desc", "413 goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	owner := db.EinoOwner{TaskID: task.ID, ExplorationID: task.ExplorationID}
	sessStore := checkpoint.NewSessionStore(pg)
	const sessID = "exp-413-worker-i1"

	// Seed a multi-turn prior session so emergencyCompact shrinks the older head.
	if err := sessStore.Save(ctx, sessID, owner, []*schema.Message{
		schema.UserMessage("VERY_OLD_PRE_COMPACTION_TOKEN"),
		schema.AssistantMessage("old reply 1", nil),
		schema.UserMessage("old follow-up"),
		schema.AssistantMessage("old reply 2", nil),
	}); err != nil {
		t.Fatal(err)
	}

	readTool := tools.NewFuncTool("Read", "read file", map[string]any{"type": "object", "properties": map[string]any{}}, true, true,
		func(context.Context, string) (string, error) { return "file-ok", nil })

	var turn2SawOldToken bool
	var turn2SawSummary bool
	summarizer := &testChatModel{
		handler: func(_ int, _ []*schema.Message) (*schema.Message, error) {
			return schema.AssistantMessage("COMPACTED_SUMMARY_BODY", nil), nil
		},
	}
	mainModel := &testChatModel{
		handler: func(call int, msgs []*schema.Message) (*schema.Message, error) {
			i0 := 0
			switch call {
			case 1:
				// Simulate 413 on the initial oversized request.
				return nil, &einomodel.APIError{Provider: "anthropic", StatusCode: 413, Body: "prompt is too long"}
			case 2:
				// Retry of turn 1 with emergency-compacted messages -> call Read tool.
				return schema.AssistantMessage("", []schema.ToolCall{{
					Index: &i0, ID: "tc_read", Type: "function", Function: schema.FunctionCall{Name: "Read", Arguments: `{}`},
				}}), nil
			default:
				// Turn 2 MUST receive the compacted state (NOT the oversized old head).
				for _, m := range msgs {
					if strings.Contains(m.Content, "VERY_OLD_PRE_COMPACTION_TOKEN") {
						turn2SawOldToken = true
					}
					if strings.Contains(m.Content, "COMPACTED_SUMMARY_BODY") {
						turn2SawSummary = true
					}
				}
				return schema.AssistantMessage("final after compacted tool", nil), nil
			}
		},
	}

	res := Run(ctx, Options{
		Name:         "worker",
		Model:        mainModel,
		SystemPrompt: []string{"sys"},
		Tools:        []einotool.BaseTool{readTool},
		Compaction: &middleware.CompactionConfig{
			Model:         summarizer,
			ContextWindow: 100000,
		},
		SessionStore: sessStore,
		SessionID:    sessID,
		SessionOwner: owner,
		NonStreaming: true,
	}, "latest step")

	if res.Err != nil || res.Text != "final after compacted tool" {
		t.Fatalf("res=%+v", res)
	}
	if turn2SawOldToken || !turn2SawSummary {
		t.Fatalf("turn 2 did not retain 413 compaction: sawOld=%v sawSummary=%v", turn2SawOldToken, turn2SawSummary)
	}

	loaded, err := sessStore.Load(ctx, sessID)
	if err != nil {
		t.Fatal(err)
	}
	var persistedOld, persistedSummary, persistedFinal bool
	for _, m := range loaded {
		if strings.Contains(m.Content, "VERY_OLD_PRE_COMPACTION_TOKEN") {
			persistedOld = true
		}
		if strings.Contains(m.Content, "COMPACTED_SUMMARY_BODY") {
			persistedSummary = true
		}
		if m.Content == "final after compacted tool" {
			persistedFinal = true
		}
	}
	if persistedOld || !persistedSummary || !persistedFinal {
		t.Fatalf("persisted session not compacted: old=%v summary=%v final=%v msgs=%+v",
			persistedOld, persistedSummary, persistedFinal, loaded)
	}
}

func TestRunnerSerializesUnsafeTools(t *testing.T) {
	ctx := context.Background()
	var active atomic.Int32
	var maxActive atomic.Int32

	unsafeTool := tools.NewFuncTool("Write", "mutating tool", map[string]any{"type": "object", "properties": map[string]any{}}, false, false,
		func(context.Context, string) (string, error) {
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			active.Add(-1)
			return "wrote", nil
		})

	cm := &testChatModel{
		handler: func(call int, _ []*schema.Message) (*schema.Message, error) {
			if call == 1 {
				i0, i1 := 0, 1
				return schema.AssistantMessage("", []schema.ToolCall{
					{Index: &i0, ID: "w1", Type: "function", Function: schema.FunctionCall{Name: "Write", Arguments: `{}`}},
					{Index: &i1, ID: "w2", Type: "function", Function: schema.FunctionCall{Name: "Write", Arguments: `{}`}},
				}), nil
			}
			return schema.AssistantMessage("done", nil), nil
		},
	}

	res := Run(ctx, Options{
		Name:         "worker",
		Model:        cm,
		SystemPrompt: []string{"sys"},
		Tools:        []einotool.BaseTool{unsafeTool},
		NonStreaming: true,
	}, "write twice")
	if res.Err != nil {
		t.Fatalf("Run err: %v", res.Err)
	}
	if maxActive.Load() != 1 {
		t.Fatalf("unsafe Write tool ran concurrently: maxActive=%d want 1", maxActive.Load())
	}
}

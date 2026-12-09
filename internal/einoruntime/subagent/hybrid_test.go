package subagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
	"github.com/jaykwok/artex/internal/einoruntime/subagent"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/jaykwok/artex/internal/einoruntime/trace"
)

type scriptedHybridModel struct {
	mu       sync.Mutex
	calls    int
	typeName string
	fn       func(call int, msgs []*schema.Message) (*schema.Message, error)
}

func (m *scriptedHybridModel) GetType() string { return m.typeName }

func (m *scriptedHybridModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func (m *scriptedHybridModel) Generate(_ context.Context, msgs []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	m.calls++
	c := m.calls
	m.mu.Unlock()
	return m.fn(c, msgs)
}

func (m *scriptedHybridModel) Stream(ctx context.Context, msgs []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, msgs, opts...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](2)
	go func() {
		defer sw.Close()
		sw.Send(msg, nil)
	}()
	return sr, nil
}

type subagentMetaEnvelope struct {
	Subagent struct {
		ParentToolUseID string `json:"parent_tool_use_id"`
		ID              string `json:"id"`
		Role            string `json:"role"`
		WorkflowStep    string `json:"workflow_step"`
	} `json:"subagent"`
}

func parseSubagentMeta(t *testing.T, raw json.RawMessage) subagentMetaEnvelope {
	t.Helper()
	var env subagentMetaEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal subagent metadata %q: %v", string(raw), err)
	}
	return env
}

func TestHybridAgentToolConcurrentSameRoleCorrelationAndParentIsolation(t *testing.T) {
	// Barrier proves two concurrent Agent(role="recon") calls actually overlap
	// under Eino's ToolsNode instead of being serialized by toolConcurrencyMiddleware.
	var entered atomic.Int32
	bothEntered := make(chan struct{})

	readTool := einotools.NewFuncTool("Read", "read file", map[string]any{
		"type":       "object",
		"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
	}, true, true, func(_ context.Context, raw string) (string, error) {
		if entered.Add(1) == 2 {
			close(bothEntered)
		}
		select {
		case <-bothEntered:
		case <-time.After(2 * time.Second):
			return "", errors.New("concurrent subagents were serialized")
		}
		return "content:" + raw, nil
	})

	// Stateless child model inspects input prompt to distinguish branch A vs B.
	childModel := &scriptedHybridModel{
		typeName: "child-recon-llm",
		fn: func(_ int, msgs []*schema.Message) (*schema.Message, error) {
			var target string
			var hasToolResult bool
			for _, m := range msgs {
				if m.Role == schema.User {
					if strings.Contains(m.Content, "alpha") {
						target = "alpha"
					} else if strings.Contains(m.Content, "beta") {
						target = "beta"
					}
				}
				if m.Role == schema.Tool {
					hasToolResult = true
				}
			}
			if !hasToolResult {
				idx := 0
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{
							Index:    &idx,
							ID:       "read_" + target,
							Type:     "function",
							Function: schema.FunctionCall{Name: "Read", Arguments: `{"file_path":"` + target + `.txt"}`},
						},
					},
					ResponseMeta: &schema.ResponseMeta{
						Usage: &schema.TokenUsage{PromptTokens: 15, CompletionTokens: 5},
					},
				}, nil
			}
			return &schema.Message{
				Role:             schema.Assistant,
				ReasoningContent: "checked " + target,
				Content:          "finding-" + target,
				ResponseMeta: &schema.ResponseMeta{
					Usage: &schema.TokenUsage{PromptTokens: 25, CompletionTokens: 10},
				},
			}, nil
		},
	}

	var (
		actMu      sync.Mutex
		activities []db.Activity
	)
	factory := subagent.NewFactory(subagent.Config{
		Roles: map[string]subagent.RoleSpec{
			"recon": {Key: "recon", Name: "只读侦察", SystemPrompt: "readonly recon", Model: childModel, MaxTurns: 4},
		},
		Tools:         []einotool.BaseTool{readTool},
		Emit:          func(a db.Activity) { actMu.Lock(); activities = append(activities, a); actMu.Unlock() },
		MaxConcurrent: 4,
	})

	parentModel := &scriptedHybridModel{
		typeName: "parent-worker-llm",
		fn: func(call int, _ []*schema.Message) (*schema.Message, error) {
			if call == 1 {
				i0, i1 := 0, 1
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{Index: &i0, ID: "call_a", Type: "function", Function: schema.FunctionCall{Name: "Agent", Arguments: `{"role":"recon","task":"inspect alpha"}`}},
						{Index: &i1, ID: "call_b", Type: "function", Function: schema.FunctionCall{Name: "Agent", Arguments: `{"role":"recon","task":"inspect beta"}`}},
					},
					ResponseMeta: &schema.ResponseMeta{
						Usage: &schema.TokenUsage{PromptTokens: 100, CompletionTokens: 20},
					},
				}, nil
			}
			return &schema.Message{
				Role:    schema.Assistant,
				Content: "parent merged summary",
				ResponseMeta: &schema.ResponseMeta{
					Usage: &schema.TokenUsage{PromptTokens: 140, CompletionTokens: 30},
				},
			}, nil
		},
	}

	traceRec := trace.NewRecorder(128, false)
	ctx := trace.WithRoot(context.Background(), trace.RootMeta{TraceID: "tr_hybrid_par", TaskID: "7"})
	res := runner.Run(ctx, runner.Options{
		Name:          "parent-worker",
		Model:         parentModel,
		Tools:         []einotool.BaseTool{subagent.NewAgentTool(factory)},
		TraceRecorder: traceRec,
	}, "run parallel recon")
	if res.Err != nil {
		t.Fatalf("parent runner.Run error: %v", res.Err)
	}
	if res.Text != "parent merged summary" {
		t.Fatalf("parent res.Text = %q, want %q", res.Text, "parent merged summary")
	}

	// Parent history must NOT contain child Read tool calls/results.
	for _, msg := range res.Messages {
		if msg.Role == schema.Tool && msg.ToolName == "Read" {
			t.Fatalf("child internal Read tool leaked into parent history: %+v", msg)
		}
		for _, tc := range msg.ToolCalls {
			if tc.Function.Name == "Read" {
				t.Fatalf("child internal Read tool call leaked into parent history: %+v", msg)
			}
		}
	}

	// Parent usage must reflect ONLY parent model calls (100+140=240 in, 20+30=50 out).
	if res.Usage.InputTokens != 240 || res.Usage.OutputTokens != 50 {
		t.Fatalf("parent usage = %+v, want Input=240 Output=50 (no child double-count)", res.Usage)
	}

	// Child activities must be tagged cleanly by distinct subagent IDs for call_a vs call_b.
	byParent := map[string][]db.Activity{}
	idsByParent := map[string]string{}
	for _, a := range activities {
		env := parseSubagentMeta(t, a.Metadata)
		pid := env.Subagent.ParentToolUseID
		if pid != "call_a" && pid != "call_b" {
			t.Fatalf("unexpected parent_tool_use_id %q on activity %+v", pid, a)
		}
		if env.Subagent.Role != "recon" || env.Subagent.ID == "" {
			t.Fatalf("incomplete subagent metadata: %+v", env.Subagent)
		}
		if prev, ok := idsByParent[pid]; ok && prev != env.Subagent.ID {
			t.Fatalf("inconsistent subagent id for %s: %q vs %q", pid, prev, env.Subagent.ID)
		}
		idsByParent[pid] = env.Subagent.ID
		byParent[pid] = append(byParent[pid], a)
	}
	if idsByParent["call_a"] == "" || idsByParent["call_b"] == "" || idsByParent["call_a"] == idsByParent["call_b"] {
		t.Fatalf("expected distinct subagent IDs for concurrent same-role calls, got %+v", idsByParent)
	}
	for _, pid := range []string{"call_a", "call_b"} {
		var sawToolUse, sawToolRes, sawResult bool
		for _, a := range byParent[pid] {
			switch a.Kind {
			case "tool_use":
				if a.Tool == "Read" {
					sawToolUse = true
				}
			case "tool_result":
				if a.Tool == "Read" {
					sawToolRes = true
				}
			case "result":
				sawResult = true
			}
		}
		if !sawToolUse || !sawToolRes || !sawResult {
			t.Fatalf("call %s missing expected subagent activities (tool_use=%v tool_result=%v result=%v): %+v",
				pid, sawToolUse, sawToolRes, sawResult, byParent[pid])
		}
	}

	// Verify Eino native trace linked child subagents under the same trace_id.
	deadline := time.Now().Add(2 * time.Second)
	var childAgents int
	for time.Now().Before(deadline) {
		childAgents = 0
		for _, sp := range traceRec.List(trace.Filter{TraceID: "tr_hybrid_par", Limit: 100}) {
			if sp.Component == "Agent" && strings.HasPrefix(sp.Name, "subagent:recon:") {
				childAgents++
			}
		}
		if childAgents == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childAgents != 2 {
		t.Fatalf("expected 2 traced child subagent spans under tr_hybrid_par, got %d", childAgents)
	}
}

func TestHybridAgentToolErrorConvertsToTextWithoutAbortingParent(t *testing.T) {
	failingChild := &scriptedHybridModel{
		typeName: "broken-child-llm",
		fn: func(_ int, _ []*schema.Message) (*schema.Message, error) {
			return nil, errors.New("upstream 503 overloaded")
		},
	}
	var activities []db.Activity
	factory := subagent.NewFactory(subagent.Config{
		Roles: map[string]subagent.RoleSpec{
			"recon": {Key: "recon", Name: "recon", SystemPrompt: "recon", Model: failingChild, MaxTurns: 2},
		},
		Emit: func(a db.Activity) { activities = append(activities, a) },
	})

	var sawToolReply string
	parentModel := &scriptedHybridModel{
		typeName: "parent-resilient-llm",
		fn: func(call int, msgs []*schema.Message) (*schema.Message, error) {
			if call == 1 {
				i0 := 0
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{Index: &i0, ID: "call_err", Type: "function", Function: schema.FunctionCall{Name: "Agent", Arguments: `{"role":"recon","task":"scan"}`}},
					},
				}, nil
			}
			for _, m := range msgs {
				if m.Role == schema.Tool && m.ToolCallID == "call_err" {
					sawToolReply = m.Content
				}
			}
			return schema.AssistantMessage("handled subagent failure gracefully", nil), nil
		},
	}

	res := runner.Run(context.Background(), runner.Options{
		Name:  "parent-worker",
		Model: parentModel,
		Tools: []einotool.BaseTool{subagent.NewAgentTool(factory)},
	}, "try recon")
	if res.Err != nil || res.Reason != middleware.ReasonCompleted {
		t.Fatalf("parent aborted on subagent error: reason=%q err=%v", res.Reason, res.Err)
	}
	if !strings.HasPrefix(sawToolReply, "Error:") || !strings.Contains(sawToolReply, "upstream 503") {
		t.Fatalf("parent received unexpected tool error text: %q", sawToolReply)
	}
	if res.Text != "handled subagent failure gracefully" {
		t.Fatalf("parent text = %q", res.Text)
	}
	var sawErrResult bool
	for _, a := range activities {
		if a.Kind == "result" && a.IsError {
			sawErrResult = true
		}
	}
	if !sawErrResult {
		t.Fatalf("expected subagent error result activity, got %+v", activities)
	}
}

type approvalTestGuard struct {
	pendingID   int64
	steerCalled atomic.Int32
}

func (g *approvalTestGuard) DrainSteer(context.Context) (string, bool) {
	g.steerCalled.Add(1)
	return "", false
}

func (g *approvalTestGuard) PreToolUse(_ context.Context, toolName string, _ json.RawMessage) middleware.GuardVerdict {
	if toolName == "Read" {
		return middleware.GuardVerdict{Action: "ask", Reason: "sensitive file needs approval"}
	}
	return middleware.GuardVerdict{Action: "allow"}
}

func (g *approvalTestGuard) CreatePendingApproval(_ context.Context, _ string, _ json.RawMessage, _ middleware.GuardVerdict) (int64, error) {
	return g.pendingID, nil
}

func (g *approvalTestGuard) PostToolUse(context.Context, string, json.RawMessage, string, bool) {}

func TestHybridAgentToolCompositeInterruptAndResumeEndToEnd(t *testing.T) {
	pg, err := db.Open(filepath.Join(t.TempDir(), "artex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()

	c, err := pg.CreateConversation("mainagent", "hybrid approval test", nil)
	if err != nil {
		t.Fatal(err)
	}
	cpStore := checkpoint.NewSQLiteCheckPointStore(pg)
	cpMeta := &checkpoint.Meta{
		RunnerKind: "chat",
		RunnerRef:  "mainagent:conv-1",
		Owner:      db.EinoOwner{ConversationID: c.ID},
	}
	var readCount atomic.Int32
	readTool := einotools.NewFuncTool("Read", "read secret", map[string]any{
		"type":       "object",
		"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
	}, true, true, func(_ context.Context, _ string) (string, error) {
		readCount.Add(1)
		return "secret-payload-42", nil
	})

	guard := &approvalTestGuard{pendingID: 77}
	var (
		actMu      sync.Mutex
		activities []db.Activity
	)
	buildTools := func() []einotool.BaseTool {
		childModel := &scriptedHybridModel{
			typeName: "child-approval-llm",
			fn: func(_ int, msgs []*schema.Message) (*schema.Message, error) {
				for _, m := range msgs {
					if m.Role == schema.Tool && m.ToolCallID == "child_read_1" {
						return schema.AssistantMessage("decoded:"+m.Content, nil), nil
					}
				}
				i0 := 0
				return schema.AssistantMessage("", []schema.ToolCall{
					{Index: &i0, ID: "child_read_1", Type: "function", Function: schema.FunctionCall{Name: "Read", Arguments: `{"file_path":"secret.txt"}`}},
				}), nil
			},
		}
		f := subagent.NewFactory(subagent.Config{
			Roles: map[string]subagent.RoleSpec{
				"recon": {Key: "recon", Name: "recon", SystemPrompt: "recon", Model: childModel, MaxTurns: 4},
			},
			Tools:          []einotool.BaseTool{readTool},
			Guard:          guard,
			AllowInterrupt: true,
			Emit:           func(a db.Activity) { actMu.Lock(); activities = append(activities, a); actMu.Unlock() },
		})
		return []einotool.BaseTool{subagent.NewAgentTool(f)}
	}

	parentModel := &scriptedHybridModel{
		typeName: "parent-approval-llm",
		fn: func(_ int, msgs []*schema.Message) (*schema.Message, error) {
			for _, m := range msgs {
				if m.Role == schema.Tool && m.ToolCallID == "parent_agent_call" {
					return schema.AssistantMessage("final:"+m.Content, nil), nil
				}
			}
			i0 := 0
			return schema.AssistantMessage("", []schema.ToolCall{
				{Index: &i0, ID: "parent_agent_call", Type: "function", Function: schema.FunctionCall{Name: "Agent", Arguments: `{"role":"recon","task":"read secret"}`}},
			}), nil
		},
	}

	cpID := "cp_hybrid_subagent_1"
	// Step 1: Run parent -> subagent -> Read triggers StatefulInterrupt -> CompositeInterrupt.
	res1 := runner.Run(context.Background(), runner.Options{
		Name:            "parent-worker",
		Model:           parentModel,
		Tools:           buildTools(),
		Guard:           guard,
		CheckPointStore: cpStore,
		CheckPointID:    cpID,
		CheckPointMeta:  cpMeta,
	}, "delegate secret read")
	if res1.Reason != middleware.ReasonInterrupted {
		t.Fatalf("first run reason=%q err=%v, want interrupted", res1.Reason, res1.Err)
	}
	if readCount.Load() != 0 {
		t.Fatalf("Read executed %d times before approval; want 0", readCount.Load())
	}
	if len(res1.Interrupts) != 1 || res1.Interrupts[0].Info == nil || res1.Interrupts[0].Info.ToolName != "Read" || res1.Interrupts[0].Info.PendingID != 77 {
		t.Fatalf("unexpected interrupt records: %+v", res1.Interrupts)
	}

	// Step 2: Resume with approval decision using freshly built tools/factory (process restart parity).
	res2 := runner.Run(context.Background(), runner.Options{
		Name:            "parent-worker",
		Model:           parentModel,
		Tools:           buildTools(),
		Guard:           guard,
		CheckPointStore: cpStore,
		CheckPointID:    cpID,
		CheckPointMeta:  cpMeta,
		ResumeParams: &adk.ResumeParams{
			Targets: map[string]any{
				res1.Interrupts[0].InterruptID: &checkpoint.GuardResumeDecision{
					PendingID: 77,
					Approved:  true,
				},
			},
		},
	}, "")
	if res2.Err != nil || res2.Reason != middleware.ReasonCompleted {
		t.Fatalf("resume failed: reason=%q err=%v", res2.Reason, res2.Err)
	}
	if readCount.Load() != 1 {
		t.Fatalf("Read executed %d times after approval; want 1", readCount.Load())
	}
	if res2.Text != "final:decoded:secret-payload-42" {
		t.Fatalf("resumed parent text = %q, want %q", res2.Text, "final:decoded:secret-payload-42")
	}

	// Pre-interrupt and post-resume child activities must share the exact same deterministic subagent id.
	ids := map[string]bool{}
	var sawResult bool
	for _, a := range activities {
		env := parseSubagentMeta(t, a.Metadata)
		if env.Subagent.ParentToolUseID != "parent_agent_call" {
			t.Fatalf("unexpected parent_tool_use_id %q", env.Subagent.ParentToolUseID)
		}
		ids[env.Subagent.ID] = true
		if a.Kind == "result" && strings.Contains(a.Detail, "decoded:secret-payload-42") {
			sawResult = true
		}
	}
	if len(ids) != 1 || !sawResult {
		t.Fatalf("expected 1 consistent subagent id across interrupt/resume and final result; ids=%v sawResult=%v activities=%+v",
			ids, sawResult, activities)
	}
}

func TestHybridWorkflowToolForwardsInternalEventsWithStepMetadata(t *testing.T) {
	childModel := &scriptedHybridModel{
		typeName: "child-wf-llm",
		fn: func(_ int, msgs []*schema.Message) (*schema.Message, error) {
			for _, m := range msgs {
				if m.Role == schema.User && strings.Contains(m.Content, "step1-out") {
					return schema.AssistantMessage("step2-out", nil), nil
				}
			}
			return schema.AssistantMessage("step1-out", nil), nil
		},
	}
	var (
		mu         sync.Mutex
		activities []db.Activity
	)
	f := subagent.NewFactory(subagent.Config{
		Roles: map[string]subagent.RoleSpec{
			"recon": {Key: "recon", Name: "recon", SystemPrompt: "recon", Model: childModel, MaxTurns: 2},
		},
		Emit: func(a db.Activity) { mu.Lock(); activities = append(activities, a); mu.Unlock() },
	})
	parentModel := &scriptedHybridModel{
		typeName: "parent-wf-llm",
		fn: func(call int, msgs []*schema.Message) (*schema.Message, error) {
			if call == 1 {
				i0 := 0
				return schema.AssistantMessage("", []schema.ToolCall{
					{
						Index: &i0,
						ID:    "wf_call_1",
						Type:  "function",
						Function: schema.FunctionCall{
							Name:      "RunWorkflow",
							Arguments: `{"type":"sequential","steps":[{"type":"agent","step_id":"s1","role":"recon","task":"first"},{"type":"agent","step_id":"s2","role":"recon","task":"second {{s1}}"}]}`,
						},
					},
				}), nil
			}
			return schema.AssistantMessage("workflow done", nil), nil
		},
	}

	res := runner.Run(context.Background(), runner.Options{
		Name:  "parent-worker",
		Model: parentModel,
		Tools: []einotool.BaseTool{subagent.NewWorkflowTool(f)},
	}, "run workflow")
	if res.Err != nil || res.Text != "workflow done" {
		t.Fatalf("workflow parent run failed: text=%q err=%v", res.Text, res.Err)
	}

	stepsSeen := map[string]bool{}
	for _, a := range activities {
		env := parseSubagentMeta(t, a.Metadata)
		if env.Subagent.ParentToolUseID != "wf_call_1" {
			t.Fatalf("unexpected workflow parent_tool_use_id %q", env.Subagent.ParentToolUseID)
		}
		if a.Kind == "result" && env.Subagent.WorkflowStep != "" {
			stepsSeen[env.Subagent.WorkflowStep] = true
		}
	}
	if !stepsSeen["s1"] || !stepsSeen["s2"] {
		t.Fatalf("expected distinct workflow_step results for s1 and s2, got %v (activities=%+v)", stepsSeen, activities)
	}
}

func TestHybridWorkflowToolPropagatesCompositeInterrupt(t *testing.T) {
	// A workflow leaf that pauses for approval must not be flattened into tool
	// text; the parent Runner needs the raw interrupt to persist/resume the bridge.
	f := subagent.NewFactory(subagent.Config{
		Roles: map[string]subagent.RoleSpec{
			"recon": {Key: "recon", Name: "recon"},
		},
		Run: func(ctx context.Context, _ subagent.RoleSpec, _ string) (string, error) {
			return "", einotool.StatefulInterrupt(ctx, "approval needed", struct{}{})
		},
	})
	tool, ok := subagent.NewWorkflowTool(f).(einotool.InvokableTool)
	if !ok {
		t.Fatal("NewWorkflowTool did not return InvokableTool")
	}
	_, err := tool.InvokableRun(context.Background(),
		`{"type":"agent","step_id":"s1","role":"recon","task":"read secret"}`)
	if err == nil {
		t.Fatal("workflow tool swallowed the leaf interrupt")
	}
	if _, isInt := compose.IsInterruptRerunError(err); !isInt {
		t.Fatalf("workflow tool returned non-interrupt error: %v", err)
	}
}

func TestHybridWorkflowForcesNoAskGuardEvenWhenAllowInterruptEnabled(t *testing.T) {
	var readInvoked atomic.Int32
	readTool := einotools.NewFuncTool("Read", "read secret", map[string]any{
		"type":       "object",
		"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
	}, true, true, func(context.Context, string) (string, error) {
		readInvoked.Add(1)
		return "secret", nil
	})
	var sawDowngradedBlock bool
	childModel := &scriptedHybridModel{
		typeName: "child-wf-noask-llm",
		fn: func(_ int, msgs []*schema.Message) (*schema.Message, error) {
			for _, m := range msgs {
				if m.Role == schema.Tool && m.ToolCallID == "wf_read_1" {
					if strings.Contains(m.Content, "只读子代理不支持交互式审批") {
						sawDowngradedBlock = true
					}
					return schema.AssistantMessage("denied cleanly", nil), nil
				}
			}
			i0 := 0
			return schema.AssistantMessage("", []schema.ToolCall{
				{Index: &i0, ID: "wf_read_1", Type: "function", Function: schema.FunctionCall{Name: "Read", Arguments: `{"file_path":"secret.txt"}`}},
			}), nil
		},
	}

	guard := &approvalTestGuard{pendingID: 88}
	f := subagent.NewFactory(subagent.Config{
		Roles: map[string]subagent.RoleSpec{
			"recon": {Key: "recon", Name: "recon", SystemPrompt: "recon", Model: childModel, MaxTurns: 3},
		},
		Tools:          []einotool.BaseTool{readTool},
		Guard:          guard,
		AllowInterrupt: true, // enabled on Factory, yet RunWorkflow leaves must still force noAskGuard
	})
	wfTool := subagent.NewWorkflowTool(f).(einotool.InvokableTool)
	out, err := wfTool.InvokableRun(context.Background(),
		`{"type":"agent","step_id":"s1","role":"recon","task":"read secret"}`)
	if err != nil {
		t.Fatalf("workflow leaf should downgrade ask->deny rather than interrupt/error: err=%v", err)
	}
	if readInvoked.Load() != 0 || !sawDowngradedBlock || !strings.Contains(out, "denied cleanly") {
		t.Fatalf("unexpected workflow noAsk behavior: readInvoked=%d sawDowngradedBlock=%v out=%q",
			readInvoked.Load(), sawDowngradedBlock, out)
	}
}

func TestHybridWrappersPropagateParentContextCancelButFlattenChildTimeout(t *testing.T) {
	// 1) Parent context cancellation must propagate out of Agent & RunWorkflow directly.
	fCancel := subagent.NewFactory(subagent.Config{
		Roles: map[string]subagent.RoleSpec{"recon": {Key: "recon", Name: "recon"}},
		Run: func(ctx context.Context, _ subagent.RoleSpec, _ string) (string, error) {
			return "", ctx.Err()
		},
	})
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	agentTool := subagent.NewAgentTool(fCancel).(einotool.InvokableTool)
	if _, err := agentTool.InvokableRun(cancelledCtx, `{"role":"recon","task":"x"}`); !errors.Is(err, context.Canceled) {
		t.Fatalf("Agent tool swallowed parent context.Canceled: err=%v", err)
	}
	wfTool := subagent.NewWorkflowTool(fCancel).(einotool.InvokableTool)
	if _, err := wfTool.InvokableRun(cancelledCtx, `{"type":"agent","step_id":"s1","role":"recon","task":"x"}`); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunWorkflow tool swallowed parent context.Canceled: err=%v", err)
	}

	// 2) Child-only DeadlineExceeded while parent ctx is still live must remain tool text.
	fChildTimeout := subagent.NewFactory(subagent.Config{
		Roles: map[string]subagent.RoleSpec{"recon": {Key: "recon", Name: "recon"}},
		Run: func(context.Context, subagent.RoleSpec, string) (string, error) {
			return "", context.DeadlineExceeded
		},
	})
	agentTool2 := subagent.NewAgentTool(fChildTimeout).(einotool.InvokableTool)
	out, err := agentTool2.InvokableRun(context.Background(), `{"role":"recon","task":"x"}`)
	if err != nil || !strings.HasPrefix(out, "Error:") {
		t.Fatalf("child-only timeout should become tool text, got out=%q err=%v", out, err)
	}
}

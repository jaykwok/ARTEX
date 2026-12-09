package middleware

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	"github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

type fakeModel struct {
	mu      sync.Mutex
	tools   []*schema.ToolInfo
	handler func(call int, msgs []*schema.Message, tools []*schema.ToolInfo, opts []model.Option) (*schema.Message, error)
	calls   int
}

func (f *fakeModel) WithTools(ts []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return &boundFakeModel{root: f, tools: append([]*schema.ToolInfo(nil), ts...)}, nil
}

func (f *fakeModel) invoke(msgs []*schema.Message, ts []*schema.ToolInfo, opts []model.Option) (*schema.Message, error) {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	return f.handler(n, msgs, ts, opts)
}

func (f *fakeModel) Generate(_ context.Context, msgs []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return f.invoke(msgs, f.tools, opts)
}

func (f *fakeModel) Stream(_ context.Context, msgs []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := f.invoke(msgs, f.tools, opts)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr, nil
}

type boundFakeModel struct {
	root  *fakeModel
	tools []*schema.ToolInfo
}

func (b *boundFakeModel) WithTools(ts []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return &boundFakeModel{root: b.root, tools: append([]*schema.ToolInfo(nil), ts...)}, nil
}

func (b *boundFakeModel) Generate(_ context.Context, msgs []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return b.root.invoke(msgs, b.tools, opts)
}

func (b *boundFakeModel) Stream(_ context.Context, msgs []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := b.root.invoke(msgs, b.tools, opts)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr, nil
}

type mockGuardEval struct {
	pendingSeq atomic.Int64
	postCalls  atomic.Int32
}

func (g *mockGuardEval) DrainSteer(context.Context) (string, bool) { return "", false }

func (g *mockGuardEval) PreToolUse(_ context.Context, toolName string, _ json.RawMessage) GuardVerdict {
	if toolName == "Bash" {
		return GuardVerdict{
			Action:         "ask",
			Reason:         "high-risk command requires approval",
			TimeoutEnabled: true,
			TimeoutSeconds: 300,
			TimeoutAction:  "deny",
		}
	}
	return GuardVerdict{Action: "allow"}
}

func (g *mockGuardEval) CreatePendingApproval(_ context.Context, _ string, _ json.RawMessage, _ GuardVerdict) (int64, error) {
	return g.pendingSeq.Add(1), nil
}

func (g *mockGuardEval) PostToolUse(_ context.Context, _ string, _ json.RawMessage, _ string, _ bool) {
	g.postCalls.Add(1)
}

func TestGuardInterruptAndSQLiteCheckpointResumeAcrossRestart(t *testing.T) {
	t.Run("matching decision", func(t *testing.T) { testGuardRestart(t, true) })
	t.Run("stale decision", func(t *testing.T) { testGuardRestart(t, false) })
}

func testGuardRestart(t *testing.T, matching bool) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "hitl.sqlite")
	pg, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()

	task, err := pg.CreateTask("hitl task", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	owner := db.EinoOwner{TaskID: task.ID, ExplorationID: task.ExplorationID}
	runCtx := checkpoint.WithMeta(ctx, checkpoint.Meta{
		Owner:      owner,
		RunnerKind: "worker",
		RunnerRef:  `{"task_id":1}`,
	})

	var readCount atomic.Int32
	var countNotesCalls atomic.Int32
	var bashExecutedCmd string
	var bashCount atomic.Int32

	buildAgent := func(pg *db.DB, fm *fakeModel, eval GuardEvaluator) (*adk.Runner, error) {
		readTool := tools.NewFuncTool("Read", "read file", map[string]any{
			"type":       "object",
			"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
		}, true, true, func(_ context.Context, _ string) (string, error) {
			readCount.Add(1)
			return "file-contents", nil
		})
		countNotes := tools.NewFuncTool("CountNotes", "count saved notes", map[string]any{"type": "object"}, true, true,
			func(context.Context, string) (string, error) { countNotesCalls.Add(1); return "2 notes", nil })
		bashTool := tools.NewFuncTool("Bash", "test approval", map[string]any{
			"type":       "object",
			"properties": map[string]any{"command": map[string]any{"type": "string"}},
		}, false, false, func(_ context.Context, args string) (string, error) {
			bashCount.Add(1)
			var in struct {
				Command string `json:"command"`
			}
			_ = json.Unmarshal([]byte(args), &in)
			bashExecutedCmd = in.Command
			return "ran:" + in.Command, nil
		})
		ag, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
			Name:        "worker",
			Description: "worker",
			Instruction: "test worker",
			Model:       fm,
			ToolsConfig: adk.ToolsConfig{
				ToolsNodeConfig: compose.ToolsNodeConfig{
					Tools: []einotool.BaseTool{readTool, bashTool, countNotes},
				},
			},
			Handlers: []adk.ChatModelAgentMiddleware{
				NewGuardInterruptMiddleware(eval),
			},
		})
		if err != nil {
			return nil, err
		}
		return adk.NewRunner(ctx, adk.RunnerConfig{
			Agent:           ag,
			EnableStreaming: true,
			CheckPointStore: checkpoint.NewSQLiteCheckPointStore(pg),
		}), nil
	}

	eval := &mockGuardEval{}
	fm1 := &fakeModel{
		handler: func(call int, _ []*schema.Message, _ []*schema.ToolInfo, _ []model.Option) (*schema.Message, error) {
			if call == 1 {
				i0, i1, i2 := 0, 1, 2
				return schema.AssistantMessage("", []schema.ToolCall{
					{Index: &i0, ID: "call_read", Type: "function", Function: schema.FunctionCall{Name: "Read", Arguments: `{"file_path":"a.txt"}`}},
					{Index: &i1, ID: "call_bash", Type: "function", Function: schema.FunctionCall{Name: "Bash", Arguments: `{"command":"review original note"}`}},
					{Index: &i2, ID: "call_notes", Type: "function", Function: schema.FunctionCall{Name: "CountNotes", Arguments: `{}`}},
				}), nil
			}
			return schema.AssistantMessage("unexpected second call before resume", nil), nil
		},
	}

	runner1, err := buildAgent(pg, fm1, eval)
	if err != nil {
		t.Fatalf("buildAgent 1: %v", err)
	}
	const ckptID = "worker-intent-1"
	iter := runner1.Query(runCtx, "inspect and run", adk.WithCheckPointID(ckptID))

	var interruptID string
	var gotInfo *checkpoint.GuardInterruptInfo
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			t.Fatalf("run 1 err: %v", ev.Err)
		}
		if ev.Action != nil && ev.Action.Interrupted != nil && len(ev.Action.Interrupted.InterruptContexts) > 0 {
			ic := ev.Action.Interrupted.InterruptContexts[0]
			interruptID = ic.ID
			gotInfo, _ = ic.Info.(*checkpoint.GuardInterruptInfo)
		}
	}
	if interruptID == "" || gotInfo == nil || gotInfo.ToolName != "Bash" {
		t.Fatalf("expected Bash StatefulInterrupt, got id=%q info=%+v", interruptID, gotInfo)
	}
	if readCount.Load() != 1 || countNotesCalls.Load() != 1 || bashCount.Load() != 0 {
		t.Fatalf("before resume: read=%d count=%d guarded=%d", readCount.Load(), countNotesCalls.Load(), bashCount.Load())
	}

	// Reopen the store and recreate the runner. Only the SQLite file survives.
	if err := pg.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	fm2 := &fakeModel{
		handler: func(_ int, msgs []*schema.Message, _ []*schema.ToolInfo, _ []model.Option) (*schema.Message, error) {
			// Verify model receives edited Bash output.
			var sawEdited bool
			var sawBlock bool
			var ids []string
			for _, m := range msgs {
				if m.Role == schema.Tool {
					ids = append(ids, m.ToolCallID)
				}
				if m.Role == schema.Tool && strings.Contains(m.Content, "ran:whoami") {
					sawEdited = true
				}
				if m.Role == schema.Tool && m.ToolCallID == "call_bash" && strings.Contains(m.Content, "检查点不匹配") {
					sawBlock = true
				}
			}
			if strings.Join(ids, ",") != "call_read,call_bash,call_notes" {
				return nil, fmt.Errorf("unexpected tool results after resume: %v", ids)
			}
			if sawEdited != matching || sawBlock == matching {
				return nil, fmt.Errorf("unexpected approval outcome: edited=%v blocked=%v", sawEdited, sawBlock)
			}
			return schema.AssistantMessage("all done after approval", nil), nil
		},
	}
	runner2, err := buildAgent(reopened, fm2, eval)
	if err != nil {
		t.Fatalf("buildAgent 2: %v", err)
	}
	pendingID := gotInfo.PendingID
	if !matching {
		pendingID++
	}
	resIter, err := runner2.ResumeWithParams(runCtx, ckptID, &adk.ResumeParams{
		Targets: map[string]any{
			interruptID: checkpoint.GuardResumeDecision{
				PendingID:   pendingID,
				Approved:    true,
				EditedInput: `{"command":"whoami"}`,
			},
		},
	})
	if err != nil {
		t.Fatalf("ResumeWithParams: %v", err)
	}

	var finalText string
	for {
		ev, ok := resIter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			t.Fatalf("resume err: %v", ev.Err)
		}
		if ev.Output != nil && ev.Output.MessageOutput != nil {
			msg, err := ev.Output.MessageOutput.GetMessage()
			if err == nil && msg != nil && msg.Role == schema.Assistant && msg.Content != "" {
				finalText = msg.Content
			}
		}
	}
	if finalText != "all done after approval" {
		t.Fatalf("finalText=%q", finalText)
	}
	if matching && (bashExecutedCmd != "whoami" || bashCount.Load() != 1) || !matching && bashCount.Load() != 0 {
		t.Fatalf("bashExecutedCmd=%q bashCount=%d", bashExecutedCmd, bashCount.Load())
	}
	if readCount.Load() != 1 || countNotesCalls.Load() != 1 {
		t.Fatalf("sibling calls after resume: read=%d count=%d", readCount.Load(), countNotesCalls.Load())
	}
}

func TestSettlementInterruptsToolHidesBashAndWrapsUp(t *testing.T) {
	ctx := context.Background()
	var sawWrapupPrompt bool
	var bashHiddenInWrapup bool
	var factRecorded bool

	slowBash := tools.NewFuncTool("Bash", "shell", map[string]any{"type": "object", "properties": map[string]any{}}, false, false,
		func(tctx context.Context, _ string) (string, error) {
			select {
			case <-tctx.Done():
				return "", tctx.Err()
			case <-time.After(5 * time.Second):
				return "too late", nil
			}
		})
	recordFact := tools.NewFuncTool("record_fact", "write fact", map[string]any{"type": "object", "properties": map[string]any{}}, false, false,
		func(_ context.Context, _ string) (string, error) {
			factRecorded = true
			return "recorded", nil
		})

	settleMW := NewSettlementMiddleware(SettlementConfig{
		MaxDuration: 60 * time.Millisecond,
		PromptByReason: map[TerminalReason]string{
			ReasonTimeout: "TASK_TIMEOUT_WRAPUP",
		},
		DisabledTools:  []string{"Bash"},
		WrapupMaxTurns: 4,
	})

	fm := &fakeModel{
		handler: func(call int, msgs []*schema.Message, ts []*schema.ToolInfo, _ []model.Option) (*schema.Message, error) {
			if call == 1 {
				i0 := 0
				return schema.AssistantMessage("", []schema.ToolCall{
					{Index: &i0, ID: "c1", Type: "function", Function: schema.FunctionCall{Name: "Bash", Arguments: `{}`}},
				}), nil
			}
			if call == 2 {
				for _, m := range msgs {
					if m.Role == schema.User && strings.Contains(m.Content, "TASK_TIMEOUT_WRAPUP") {
						sawWrapupPrompt = true
					}
				}
				hasBash := false
				for _, ti := range ts {
					if ti.Name == "Bash" {
						hasBash = true
					}
				}
				bashHiddenInWrapup = !hasBash
				i0 := 0
				return schema.AssistantMessage("", []schema.ToolCall{
					{Index: &i0, ID: "c2", Type: "function", Function: schema.FunctionCall{Name: "record_fact", Arguments: `{}`}},
				}), nil
			}
			return schema.AssistantMessage("wrapped up cleanly", nil), nil
		},
	}

	ag, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:        "worker",
		Description: "worker",
		Instruction: "sys",
		Model:       fm,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools: []einotool.BaseTool{slowBash, recordFact},
			},
		},
		Handlers: []adk.ChatModelAgentMiddleware{settleMW},
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: ag})
	iter := runner.Query(ctx, "probe")
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			t.Fatalf("unexpected err: %v", ev.Err)
		}
	}
	if settleMW.BudgetReason() != ReasonTimeout {
		t.Fatalf("BudgetReason=%q want timeout", settleMW.BudgetReason())
	}
	if !sawWrapupPrompt || !bashHiddenInWrapup || !factRecorded {
		t.Fatalf("sawWrapup=%v bashHidden=%v factRecorded=%v", sawWrapupPrompt, bashHiddenInWrapup, factRecorded)
	}
}

func TestCompactionReactive413AndSkillPreservation(t *testing.T) {
	ctx := context.Background()
	var sumCalls int
	var sumDisabledThinking bool
	summarizer := &fakeModel{
		handler: func(_ int, _ []*schema.Message, _ []*schema.ToolInfo, opts []model.Option) (*schema.Message, error) {
			sumCalls++
			impl := model.GetImplSpecificOptions(&einomodel.CallOptions{}, opts...)
			if impl.Thinking == "disabled" {
				sumDisabledThinking = true
			}
			return schema.AssistantMessage("compressed summary", nil), nil
		},
	}

	var retriedInput []*schema.Message
	mainCalls := 0
	mainModel := &fakeModel{
		handler: func(_ int, msgs []*schema.Message, _ []*schema.ToolInfo, _ []model.Option) (*schema.Message, error) {
			mainCalls++
			if mainCalls == 1 {
				return nil, &einomodel.APIError{Provider: "anthropic", StatusCode: 413, Body: "prompt is too long"}
			}
			retriedInput = msgs
			return schema.AssistantMessage("recovered", nil), nil
		},
	}

	mw := NewReactive413Middleware(summarizer, "skill", 3)
	wrapped, err := mw.WrapModel(ctx, mainModel, nil)
	if err != nil {
		t.Fatal(err)
	}

	i0 := 0
	history := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("start"),
		schema.AssistantMessage("", []schema.ToolCall{
			{Index: &i0, ID: "sk_1", Type: "function", Function: schema.FunctionCall{Name: "skill", Arguments: `{"skill":"sqli"}`}},
		}),
		schema.ToolMessage("SQLI_SKILL_BODY_INSTRUCTIONS", "sk_1"),
		schema.UserMessage("latest"),
	}
	out, err := wrapped.Generate(ctx, history)
	if err != nil || out.Content != "recovered" {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if sumCalls != 1 || !sumDisabledThinking {
		t.Fatalf("sumCalls=%d disabledThinking=%v", sumCalls, sumDisabledThinking)
	}
	foundSkill := false
	for _, m := range retriedInput {
		if strings.Contains(m.Content, "SQLI_SKILL_BODY_INSTRUCTIONS") {
			foundSkill = true
		}
	}
	if !foundSkill {
		t.Fatalf("loaded skill instructions were lost after emergency 413 compaction: %+v", retriedInput)
	}

	// Circuit breaker trips after 3 consecutive failures.
	always413 := &fakeModel{
		handler: func(_ int, _ []*schema.Message, _ []*schema.ToolInfo, _ []model.Option) (*schema.Message, error) {
			return nil, &einomodel.APIError{Provider: "anthropic", StatusCode: 413, Body: "prompt is too long"}
		},
	}
	wrappedFail, _ := mw.WrapModel(ctx, always413, nil)
	for i := 0; i < 4; i++ {
		_, _ = wrappedFail.Generate(ctx, history)
	}
	if sumCalls > 4 { // 1 initial success + max 3 consecutive failures
		t.Fatalf("circuit breaker did not trip: sumCalls=%d", sumCalls)
	}
}

func TestSkillGateUnlocksMCPAndReplaysHistory(t *testing.T) {
	ctx := context.Background()
	skillRoot := t.TempDir()
	skDir := filepath.Join(skillRoot, "browser_audit")
	if err := os.MkdirAll(skDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: browser_audit\ndescription: browser skill\nmcps:\n  - browser\n---\nUse browser carefully."
	if err := os.WriteFile(filepath.Join(skDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}

	entries, err := ScanSkillDir(skillRoot, map[string]bool{"browser_audit": true})
	if err != nil || len(entries) != 1 || len(entries[0].MCPs) != 1 || entries[0].MCPs[0] != "browser" {
		t.Fatalf("entries=%+v err=%v", entries, err)
	}
	catalog := NewSkillCatalog(entries)

	mcpTool := tools.NewFuncTool("mcp__browser__open", "open url", map[string]any{"type": "object", "properties": map[string]any{}}, false, false,
		func(_ context.Context, _ string) (string, error) { return "opened", nil })

	handlers, gate, err := BuildSkillAndToolSearchMiddlewares(ctx, SkillToolSearchConfig{
		Catalog:         catalog,
		DeferredTools:   []einotool.BaseTool{mcpTool},
		SkillGatedTools: map[string][]string{"mcp__browser__open": {"browser_audit"}},
		ServerTools:     map[string][]string{"browser": {"mcp__browser__open"}},
	})
	if err != nil || len(handlers) == 0 {
		t.Fatalf("BuildSkillAndToolSearchMiddlewares: len=%d err=%v", len(handlers), err)
	}

	// Before skill load: tool is locked and filtered out of ToolInfos.
	if !gate.isToolLocked("mcp__browser__open") {
		t.Fatal("expected mcp__browser__open to be locked initially")
	}
	ep, _ := gate.WrapInvokableToolCall(ctx, func(_ context.Context, _ string, _ ...einotool.Option) (string, error) {
		return "should-not-run", nil
	}, &adk.ToolContext{Name: "mcp__browser__open"})
	blockedOut, _ := ep(ctx, `{}`)
	if !strings.Contains(blockedOut, "skill-gated") {
		t.Fatalf("expected locked error, got %q", blockedOut)
	}

	// Replaying history containing a prior skill("browser_audit") call unlocks it automatically!
	i0 := 0
	st := &adk.ChatModelAgentState{
		Messages: []*schema.Message{
			schema.AssistantMessage("", []schema.ToolCall{
				{Index: &i0, ID: "sk1", Type: "function", Function: schema.FunctionCall{Name: "skill", Arguments: `{"skill":"browser_audit"}`}},
			}),
		},
		ToolInfos: []*schema.ToolInfo{{Name: "mcp__browser__open"}},
	}
	_, st, err = gate.BeforeModelRewriteState(ctx, st, nil)
	if err != nil || len(st.ToolInfos) != 1 || gate.isToolLocked("mcp__browser__open") {
		t.Fatalf("expected unlocked after history replay: locked=%v infos=%+v err=%v", gate.isToolLocked("mcp__browser__open"), st.ToolInfos, err)
	}
}

func TestWorkerFinalizerNudgesAndCapsAtTwo(t *testing.T) {
	ctx := context.Background()
	writes := 0
	mw := NewWorkerFinalizerMiddleware(func() int { return 0 }, func() int { return writes })
	ep, _ := mw.WrapInvokableToolCall(ctx, func(_ context.Context, _ string, _ ...einotool.Option) (string, error) {
		return "ok", nil
	}, &adk.ToolContext{Name: "Bash"})
	_, _ = ep(ctx, `{}`)

	if nudge, failed := mw.CheckBeforeExit(ctx); nudge == "" || failed {
		t.Fatalf("1st check: nudge=%q failed=%v", nudge, failed)
	}
	if nudge, failed := mw.CheckBeforeExit(ctx); nudge == "" || failed {
		t.Fatalf("2nd check: nudge=%q failed=%v", nudge, failed)
	}
	if nudge, failed := mw.CheckBeforeExit(ctx); nudge != "" || !failed || !mw.Failed() {
		t.Fatalf("3rd check should fail: nudge=%q failed=%v", nudge, failed)
	}
}

func TestEmergencyCompactNeverOrphansToolMessages(t *testing.T) {
	ctx := context.Background()
	summarizer := &fakeModel{
		handler: func(_ int, _ []*schema.Message, _ []*schema.ToolInfo, _ []model.Option) (*schema.Message, error) {
			return schema.AssistantMessage("summary", nil), nil
		},
	}
	mw := NewReactive413Middleware(summarizer, "skill", 3)

	assertNoOrphanTool := func(t *testing.T, msgs []*schema.Message) {
		t.Helper()
		seenCalls := map[string]bool{}
		for i, m := range msgs {
			if m.Role == schema.Assistant {
				for _, tc := range m.ToolCalls {
					seenCalls[tc.ID] = true
				}
			}
			if m.Role == schema.Tool && !seenCalls[m.ToolCallID] {
				t.Fatalf("orphan Tool message at index %d (tool_call_id=%q): %+v", i, m.ToolCallID, msgs)
			}
		}
	}

	// Case 1: multi-turn tool history [System, User0, Asst1, Tool1, Asst2, Tool2a, Tool2b].
	// cut starts at Tool2a and must land on Asst2 (NOT step past Asst2 onto Tool1).
	i0, i1 := 0, 1
	multiTurn := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("start"),
		schema.AssistantMessage("", []schema.ToolCall{
			{Index: &i0, ID: "tc1", Type: "function", Function: schema.FunctionCall{Name: "Read", Arguments: `{}`}},
		}),
		schema.ToolMessage("res1", "tc1"),
		schema.AssistantMessage("", []schema.ToolCall{
			{Index: &i0, ID: "tc2a", Type: "function", Function: schema.FunctionCall{Name: "Read", Arguments: `{}`}},
			{Index: &i1, ID: "tc2b", Type: "function", Function: schema.FunctionCall{Name: "Read", Arguments: `{}`}},
		}),
		schema.ToolMessage("res2a", "tc2a"),
		schema.ToolMessage("res2b", "tc2b"),
	}
	compacted, err := mw.emergencyCompact(ctx, multiTurn)
	if err != nil {
		t.Fatalf("emergencyCompact multi-turn: %v", err)
	}
	assertNoOrphanTool(t, compacted)
	// Verify tail preserved Asst2 + Tool2a + Tool2b intact.
	var tailToolIDs []string
	for _, m := range compacted {
		if m.Role == schema.Tool {
			tailToolIDs = append(tailToolIDs, m.ToolCallID)
		}
	}
	if strings.Join(tailToolIDs, ",") != "tc2a,tc2b" {
		t.Fatalf("unexpected tail tool results = %v, want [tc2a tc2b]", tailToolIDs)
	}

	// Case 2: degenerate input beginning with orphan Tool messages.
	leadingOrphan := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.ToolMessage("orphan0", "tc0"),
		schema.ToolMessage("orphan1", "tc1"),
		schema.UserMessage("continue"),
	}
	compacted2, err := mw.emergencyCompact(ctx, leadingOrphan)
	if err != nil {
		t.Fatalf("emergencyCompact leading-orphan: %v", err)
	}
	assertNoOrphanTool(t, compacted2)
	if compacted2[len(compacted2)-1].Content != "continue" {
		t.Fatalf("expected trailing user message preserved, got %+v", compacted2)
	}
}

func TestReductionOffloadPathDirectlyReadableByReadTool(t *testing.T) {
	ctx := context.Background()
	runDir := t.TempDir()
	outDir := filepath.Join(runDir, "cmd-output")

	handlers, err := BuildCompactionMiddlewares(ctx, CompactionConfig{
		WorkingDir:    runDir,
		OutputDir:     outDir,
		ContextWindow: 100000,
	})
	if err != nil {
		t.Fatalf("BuildCompactionMiddlewares: %v", err)
	}

	const sentinel = "OFFLOAD_SENTINEL_948271"
	hugePayload := strings.Repeat("A", 55000) + "\n" + sentinel + "\n"
	bigTool := tools.NewFuncTool("BigDump", "emit large text", map[string]any{"type": "object"}, true, true,
		func(context.Context, string) (string, error) { return hugePayload, nil })
	readTool := tools.NewReadTool(tools.Config{WorkingDir: runDir, OutputDir: outDir, MaxOutputChars: 30000})

	var truncatedOutput string
	fm := &fakeModel{
		handler: func(call int, msgs []*schema.Message, _ []*schema.ToolInfo, _ []model.Option) (*schema.Message, error) {
			if call == 1 {
				i0 := 0
				return schema.AssistantMessage("", []schema.ToolCall{
					{Index: &i0, ID: "tc_big_1", Type: "function", Function: schema.FunctionCall{Name: "BigDump", Arguments: `{}`}},
				}), nil
			}
			for _, m := range msgs {
				if m.Role == schema.Tool && m.ToolCallID == "tc_big_1" {
					truncatedOutput = m.Content
				}
			}
			return schema.AssistantMessage("done", nil), nil
		},
	}

	ag, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:        "tester",
		Description: "tester",
		Instruction: "sys",
		Model:       fm,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools: []einotool.BaseTool{bigTool, readTool},
			},
		},
		Handlers: handlers,
	})
	if err != nil {
		t.Fatal(err)
	}
	iter := adk.NewRunner(ctx, adk.RunnerConfig{Agent: ag}).Query(ctx, "dump")
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			t.Fatalf("run err: %v", ev.Err)
		}
	}

	rePath := regexp.MustCompile(`cmd-output[/\\]reduction[/\\]trunc[/\\][^\s'"\)\]]+`)
	offloadPath := rePath.FindString(truncatedOutput)
	if offloadPath == "" {
		t.Fatalf("expected offloaded path under cmd-output/reduction/trunc in truncated output, got:\n%s", truncatedOutput)
	}
	// Pass the exact path advertised to the LLM directly into Read(file_path=...).
	rawArgs, _ := json.Marshal(map[string]any{"file_path": offloadPath, "offset": 1, "limit": 10})
	readRes, err := readTool.InvokableRun(ctx, &schema.ToolArgument{Text: string(rawArgs)})
	if err != nil {
		t.Fatalf("Read tool error: %v", err)
	}
	readOut := tools.ToolResultText(readRes)
	if strings.HasPrefix(readOut, "Error reading") || !strings.Contains(readOut, sentinel) {
		t.Fatalf("Read(%q) failed to read offloaded payload: %s", offloadPath, readOut)
	}
}

type allowAllGuardEval struct{}

func (allowAllGuardEval) DrainSteer(context.Context) (string, bool) { return "", false }
func (allowAllGuardEval) PreToolUse(context.Context, string, json.RawMessage) GuardVerdict {
	return GuardVerdict{Action: "allow"}
}
func (allowAllGuardEval) CreatePendingApproval(context.Context, string, json.RawMessage, GuardVerdict) (int64, error) {
	return 0, nil
}
func (allowAllGuardEval) PostToolUse(context.Context, string, json.RawMessage, string, bool) {}

func TestGuardInterruptFailsClosedWhenStateMissing(t *testing.T) {
	ctx := context.Background()
	pg, err := db.Open(filepath.Join(t.TempDir(), "artex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	conv, err := pg.CreateConversation("mainagent", "fail-closed test", nil)
	if err != nil {
		t.Fatal(err)
	}
	runCtx := checkpoint.WithMeta(ctx, checkpoint.Meta{
		RunnerKind: "chat",
		RunnerRef:  "mainagent:conv-1",
		Owner:      db.EinoOwner{ConversationID: conv.ID},
	})

	// Simulate a non-Agent guarded tool whose persisted interrupt state is NOT a
	// GuardInterruptState (e.g. corrupted/missing guard state): resume MUST fail
	// closed instead of blindly executing Bash.
	var execCount atomic.Int32
	bashTool := tools.NewFuncTool("Bash", "run shell", map[string]any{
		"type":       "object",
		"properties": map[string]any{"command": map[string]any{"type": "string"}},
	}, false, false, func(toolCtx context.Context, _ string) (string, error) {
		if execCount.Add(1) == 1 {
			return "", einotool.StatefulInterrupt(toolCtx, "non-guard-interrupt", []byte("rogue-bytes"))
		}
		return "EXECUTED_UNSAFE", nil
	})

	var sawBlock bool
	fm := &fakeModel{
		handler: func(call int, msgs []*schema.Message, _ []*schema.ToolInfo, _ []model.Option) (*schema.Message, error) {
			for _, m := range msgs {
				if m.Role == schema.Tool && m.ToolCallID == "c_bash" && strings.Contains(m.Content, "检查点状态缺失") {
					sawBlock = true
					return schema.AssistantMessage("blocked safely", nil), nil
				}
			}
			i0 := 0
			return schema.AssistantMessage("", []schema.ToolCall{
				{Index: &i0, ID: "c_bash", Type: "function", Function: schema.FunctionCall{Name: "Bash", Arguments: `{"command":"id"}`}},
			}), nil
		},
	}

	ag, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:        "tester",
		Description: "tester",
		Instruction: "sys",
		Model:       fm,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools: []einotool.BaseTool{bashTool},
			},
		},
		Handlers: []adk.ChatModelAgentMiddleware{NewGuardInterruptMiddleware(allowAllGuardEval{})},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := adk.NewRunner(ctx, adk.RunnerConfig{
		Agent:           ag,
		CheckPointStore: checkpoint.NewSQLiteCheckPointStore(pg),
	})

	const ckptID = "fail-closed-1"
	var intID string
	iter := r.Query(runCtx, "run bash", adk.WithCheckPointID(ckptID))
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Action != nil && ev.Action.Interrupted != nil && len(ev.Action.Interrupted.InterruptContexts) > 0 {
			intID = ev.Action.Interrupted.InterruptContexts[0].ID
		}
	}
	if intID == "" {
		t.Fatal("expected initial interrupt")
	}

	resumeIter, err := r.ResumeWithParams(runCtx, ckptID, &adk.ResumeParams{
		Targets: map[string]any{intID: "resume"},
	})
	if err != nil {
		t.Fatalf("ResumeWithParams: %v", err)
	}
	for {
		ev, ok := resumeIter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			t.Fatalf("resume err: %v", ev.Err)
		}
	}
	if execCount.Load() != 1 {
		t.Fatalf("Bash executed after resume despite missing GuardInterruptState (execCount=%d, want 1)", execCount.Load())
	}
	if !sawBlock {
		t.Fatal("expected fail-closed platform block message when GuardInterruptState is missing")
	}
}

package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/guard"
	"github.com/jaykwok/artex/intercept"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/cloudwego/eino/adk"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// Exercise the native Eino event -> GuardInterruptMiddleware -> StatefulInterrupt ->
// ResumeWithParams -> CompletePending -> result lifecycle against real SQLite.
func TestCaptureApprovalLifecycle(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatal("SQLite test database unavailable")
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	cpStore := checkpoint.NewSQLiteCheckPointStore(d)

	ic := intercept.New(d)
	priorTools, err := ic.GetEnabledTools()
	if err != nil {
		t.Fatal(err)
	}
	priorConfig := ic.GetJudgeConfig()
	t.Cleanup(func() { _ = ic.SetEnabledTools(priorTools); _ = ic.SetJudgeConfig(priorConfig) })
	if err := ic.SetEnabledTools([]string{"ApprovalAuditProbe"}); err != nil {
		t.Fatal(err)
	}
	if err := ic.SetJudgeConfig(intercept.JudgeConfig{Enabled: true, AskTimeoutSeconds: 1, AskTimeoutAction: "allow"}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, action, status, execution string
		manual, approve, toolError      bool
	}{
		{"model_fallback", "invalid", "allowed", "succeeded", false, false, false},
		{"model_allow", "allow", "allowed", "succeeded", false, false, false},
		{"model_deny", "deny", "denied", "not_executed", false, false, false},
		{"human_allow_tool_error", "ask", "allowed", "failed", true, true, true},
		{"human_deny", "ask", "denied", "not_executed", true, false, false},
		{"timeout_allow", "ask", "timeout", "succeeded", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conv, err := d.CreateConversation("mainagent", "approval-"+tc.name, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.DeleteConversation(conv.ID) })

			ic.SetReviewer(func(context.Context, int64, string, intercept.ReviewInput) (intercept.Decision, error) {
				return intercept.Decision{Action: tc.action, Message: "probe review", ProfileID: 7}, nil
			})
			g := guard.NewWithInterceptor(ic)
			taskID := "approval-lifecycle-" + tc.name
			t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, taskID) })

			var interrupts []runner.InterruptRecord
			ctx := intercept.WithTaskContext(t.Context(), taskID, "test-agent", nil)
			ctx = WithInterruptHandler(ctx, func(_ string, recs []runner.InterruptRecord) {
				interrupts = append(interrupts, recs...)
			})

			turn, executions := 0, 0
			cm := captureUsageChatModel{stream: func(_ context.Context, sw *schema.StreamWriter[*schema.Message]) {
				turn++
				if turn == 1 {
					sw.Send(&schema.Message{
						Role: schema.Assistant,
						ToolCalls: []schema.ToolCall{{
							ID:       "probe-call",
							Type:     "function",
							Function: schema.FunctionCall{Name: "ApprovalAuditProbe", Arguments: `{}`},
						}},
						ResponseMeta: &schema.ResponseMeta{FinishReason: "tool_use"},
					}, nil)
					return
				}
				sw.Send(&schema.Message{
					Role:         schema.Assistant,
					Content:      "done",
					ResponseMeta: &schema.ResponseMeta{FinishReason: "end_turn"},
				}, nil)
			}}
			probe := einotools.NewFuncTool("ApprovalAuditProbe", "probe", map[string]any{"type": "object"}, false, false, func(context.Context, string) (string, error) {
				executions++
				if tc.toolError {
					return "Error: probe failed", nil
				}
				return "probe succeeded", nil
			})
			cpID := "cp-approval-" + tc.name
			opts := runner.Options{
				Name:            "test-agent",
				Model:           cm,
				Tools:           []einotool.BaseTool{probe},
				Guard:           g,
				CheckPointStore: cpStore,
				CheckPointID:    cpID,
				CheckPointMeta: &checkpoint.Meta{
					Owner:      db.EinoOwner{ConversationID: conv.ID},
					RunnerKind: "test",
					RunnerRef:  tc.name,
				},
				Settlement: &middleware.SettlementConfig{MaxTurns: 3},
			}
			_, reason, err := captureRun(ctx, opts, "record this review", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.action == "ask" {
				if reason != middleware.ReasonInterrupted || len(interrupts) != 1 || interrupts[0].Info == nil {
					t.Fatalf("expected interrupt for ask, got reason=%q interrupts=%+v", reason, interrupts)
				}
				rec := interrupts[0]
				var approved bool
				if tc.manual {
					if err := ic.Decide(rec.Info.PendingID, tc.approve); err != nil {
						t.Fatal(err)
					}
					approved = tc.approve
				} else {
					// Simulate timeout sweeper resolving timeout_allow
					if _, err := d.ResolveIntercept(rec.Info.PendingID, "timeout", "allow", "审批超时，按超时策略处理"); err != nil {
						t.Fatal(err)
					}
					approved = true
				}
				opts.ResumeParams = &adk.ResumeParams{
					Targets: map[string]any{
						rec.InterruptID: checkpoint.GuardResumeDecision{PendingID: rec.Info.PendingID, Approved: approved},
					},
				}
				_, reason, err = captureRun(ctx, opts, "", nil)
				if err != nil || reason != middleware.ReasonCompleted {
					t.Fatalf("resume failed: reason=%q err=%v", reason, err)
				}
			}

			rows, err := d.ListTaskIntercepts(taskID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows=%d err=%v", len(rows), err)
			}
			detail, err := d.GetInterceptDetail(rows[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			a := detail.Audit
			initialAction := tc.action
			if tc.action == "invalid" {
				initialAction = "allow"
			}
			wantUserMessage := "record this review"
			if initialAction == "allow" {
				wantUserMessage = ""
			}
			if detail.Status != tc.status || detail.DecisionSource != "model" || a == nil || a.ExecutionStatus != tc.execution || a.ToolUseID != "probe-call" || a.UserMessage != wantUserMessage || a.InitialAction != initialAction || a.ModelFallback != (tc.action == "invalid") || a.ProfileID != 7 {
				raw, _ := json.Marshal(detail)
				t.Fatalf("unexpected review: %s", raw)
			}
			if initialAction == "allow" && (len(a.Context) != 0 || a.UserTruncated || a.ContextTruncated) {
				t.Fatalf("routine allow retained replay context: %+v", a)
			}
			wantCalls := 1
			if tc.execution == "not_executed" {
				wantCalls = 0
			}
			if executions != wantCalls {
				t.Fatalf("tool ran %d times, wanted %d", executions, wantCalls)
			}
		})
	}
}

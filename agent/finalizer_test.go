package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/cloudwego/eino/adk"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func TestGoalProofCoverageAndShellGates(t *testing.T) {
	d := testDB(t)
	defer d.Close()
	task, err := d.CreateTask("verifier", "fixture", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(task.ID)
	ts := d.Exploration(task.ExplorationID)
	tools := NewToolSet(ts, "fixture")
	tools.SetTaskID(task.ID)
	tools.SetAssetStore(d.Assets(), d.Companies())
	a, err := d.Assets().UpsertIP(db.UpsertIPReq{IP: "192.0.2.27", TaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Assets().AddAgentScope(task.ID, "ip", "192.0.2.27", "fixture", "manual"); err != nil {
		t.Fatal(err)
	}
	goal, err := ts.AddGoal(map[string]any{"text": "coverage", "coverage_min_pct": 100}, "human")
	if err != nil {
		t.Fatal(err)
	}
	fact, err := ts.AddNode(db.KindFact, map[string]any{"summary": "observed fixture"}, 0, "confirmed", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	prove := func(g, e int64) bool {
		r, err := tools.proveGoal().(einotool.InvokableTool).InvokableRun(t.Context(), fmt.Sprintf(`{"goal_id":%d,"evidence_id":%d}`, g, e))
		if err != nil {
			t.Fatal(err)
		}
		return !strings.HasPrefix(r, "Error:")
	}
	if prove(goal, fact) {
		t.Fatal("zero coverage proved 100 percent goal")
	}
	if err := ts.Anchor(fact, a); err != nil {
		t.Fatal(err)
	}
	if !prove(goal, fact) {
		t.Fatal("measured 100 percent coverage rejected")
	}
	shell, _ := ts.AddGoal(map[string]any{"text": "shell", "vulnclass": "getshell"}, "human")
	if prove(shell, fact) {
		t.Fatal("fact proved shell goal")
	}
	fn, _ := ts.AddNode(db.KindFinding, map[string]any{"vulnclass": "webshell", "evidence": "fixture interactive command and response"}, 0, "confirmed", "worker", nil)
	fid, err := d.AddFinding(task.ID, fn, "webshell", "fixture", "high", "fixture", "fixture interactive command and response", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	if prove(shell, fn) {
		t.Fatal("pending finding proved shell goal")
	}
	if _, err := d.Exec(`UPDATE findings SET status='confirmed' WHERE id=$1`, fid); err != nil {
		t.Fatal(err)
	}
	if !prove(shell, fn) {
		t.Fatal("confirmed shell evidence rejected")
	}
	if met, err := tools.allGoalsVerified(); err != nil || !met {
		t.Fatal("valid proofs rejected", err)
	}
	if _, err := d.Exec(`UPDATE findings SET status='false_positive' WHERE id=$1`, fid); err != nil {
		t.Fatal(err)
	}
	if met, _ := tools.allGoalsVerified(); met {
		t.Fatal("stale proof accepted after triage changed")
	}
}

func TestWorkerFinalizerBoundedWriteback(t *testing.T) {
	ts := NewToolSet(nil, "fixture")
	f := newWorkerFinalizer(ts, nil)
	if nudge, failed := f.CheckBeforeExit(t.Context()); failed || nudge != "" {
		t.Fatal("empty/non-probing worker blocked")
	}
	ep, err := f.WrapInvokableToolCall(t.Context(), func(context.Context, string, ...einotool.Option) (string, error) {
		return "ok", nil
	}, &adk.ToolContext{Name: "recipe__fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ep(t.Context(), `{}`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if nudge, failed := f.CheckBeforeExit(t.Context()); failed || nudge == "" {
			t.Fatal("missing writeback not nudged")
		}
	}
	if _, failed := f.CheckBeforeExit(t.Context()); !failed {
		t.Fatal("unbounded continuation")
	}
	ts2 := NewToolSet(nil, "fixture")
	ts2.writes.Facts = 1
	f2 := newWorkerFinalizer(ts2, nil)
	ep2, _ := f2.WrapInvokableToolCall(t.Context(), func(context.Context, string, ...einotool.Option) (string, error) {
		return "ok", nil
	}, &adk.ToolContext{Name: "Bash"})
	_, _ = ep2(t.Context(), `{}`)
	if nudge, failed := f2.CheckBeforeExit(t.Context()); failed || nudge != "" {
		t.Fatal("written result blocked")
	}
}

func TestTranscriptRepairKeepsPairsAndDoesNotFabricateSuccess(t *testing.T) {
	msgs := []*schema.Message{
		{
			Role: schema.Assistant,
			ToolCalls: []schema.ToolCall{
				{ID: "done", Function: schema.FunctionCall{Name: "fixture"}},
				{ID: "interrupted", Function: schema.FunctionCall{Name: "fixture"}},
			},
		},
		schema.ToolMessage("actual output", "done", schema.WithToolName("fixture")),
		schema.ToolMessage("orphan output", "orphan", schema.WithToolName("fixture")),
	}
	out := sidequestion.MessagesForAPI(msgs)
	if len(out) != 2 || len(out[0].ToolCalls) != 1 || out[0].ToolCalls[0].ID != "done" || out[1].ToolCallID != "done" {
		t.Fatalf("bad repaired transcript: %+v", out)
	}
	if len(msgs[0].ToolCalls) != 2 || len(msgs) != 3 {
		t.Fatal("audit history was mutated")
	}
}

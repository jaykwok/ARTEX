package agent

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
)

type scriptedDirectChatModel struct {
	calls     atomic.Int32
	responses []*schema.Message
}

var _ model.ToolCallingChatModel = (*scriptedDirectChatModel)(nil)

func (m *scriptedDirectChatModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func (m *scriptedDirectChatModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	idx := int(m.calls.Add(1)) - 1
	if idx < len(m.responses) {
		return m.responses[idx], nil
	}
	return schema.AssistantMessage("unexpected extra turn", nil), nil
}

func (m *scriptedDirectChatModel) Stream(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
}

func newTestExploration(t *testing.T, title string) *db.ExplorationStore {
	t.Helper()
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	expID, err := d.CreateExploration(title, title)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	return d.Exploration(expID)
}

func TestProveGoalDynamicReturnDirectly(t *testing.T) {
	ts := newTestExploration(t, "prove-direct")
	g1, err := ts.AddNode(db.KindGoal, map[string]any{"text": "find flag 1"}, 0, "open", "goals", nil)
	if err != nil {
		t.Fatal(err)
	}
	g2, err := ts.AddNode(db.KindGoal, map[string]any{"text": "find flag 2"}, 0, "open", "goals", nil)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := ts.AddNode(db.KindFact, map[string]any{"summary": "captured both flags"}, 5, "confirmed", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}

	tsx := NewToolSet(ts, "planner")
	mdl := &scriptedDirectChatModel{
		responses: []*schema.Message{
			// Turn 1: proves only goal 1 of 2 -> must NOT return directly.
			schema.AssistantMessage("", []schema.ToolCall{{
				ID: "call-1",
				Function: schema.FunctionCall{
					Name:      "prove_goal",
					Arguments: fmt.Sprintf(`{"goal_id":%d,"evidence_id":%d,"reason":"flag 1 verified"}`, g1, ev),
				},
			}}),
			// Turn 2: proves final goal 2 of 2 -> triggers SetToolReturnDirectly; turn 3 must never run.
			schema.AssistantMessage("", []schema.ToolCall{{
				ID: "call-2",
				Function: schema.FunctionCall{
					Name:      "prove_goal",
					Arguments: fmt.Sprintf(`{"goal_id":%d,"evidence_id":%d,"reason":"flag 2 verified"}`, g2, ev),
				},
			}}),
			schema.AssistantMessage("should not be called", nil),
		},
	}

	res := runner.Run(context.Background(), runner.Options{
		Name:         "planner",
		Model:        mdl,
		Tools:        []einotool.BaseTool{tsx.proveGoal()},
		Settlement:   &middleware.SettlementConfig{MaxTurns: 5},
		NonStreaming: true,
	}, "check goals")

	if res.Err != nil {
		t.Fatalf("runner.Run error = %v", res.Err)
	}
	if !tsx.GoalMet {
		t.Fatalf("expected tsx.GoalMet = true")
	}
	if got := mdl.calls.Load(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (turn 1 partial prove + turn 2 final prove returning directly)", got)
	}
}

func TestGoalMetDynamicReturnDirectlyOnlyWhenVerified(t *testing.T) {
	ts := newTestExploration(t, "goal-met-direct")
	g1, err := ts.AddNode(db.KindGoal, map[string]any{"text": "verify target"}, 0, "open", "goals", nil)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := ts.AddNode(db.KindFact, map[string]any{"summary": "verified"}, 5, "confirmed", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}

	tsx := NewToolSet(ts, "planner")
	mdl := &scriptedDirectChatModel{
		responses: []*schema.Message{
			// Turn 1: goal_met rejected because g1 is not met yet -> must continue to turn 2.
			schema.AssistantMessage("", []schema.ToolCall{{
				ID:       "call-reject",
				Function: schema.FunctionCall{Name: "goal_met", Arguments: `{"reason":"premature"}`},
			}}),
			// Turn 2: prove g1 via direct DB write? Instead prove via DB right before or just prove + goal_met.
			// Here we mark g1 met before turn 2 isn't trivial without a hook, so test pure goal_met
			// after an already-met goal in a second subtest below.
			schema.AssistantMessage("continuing after rejection", nil),
		},
	}

	res := runner.Run(context.Background(), runner.Options{
		Name:         "planner",
		Model:        mdl,
		Tools:        []einotool.BaseTool{tsx.goalMet()},
		Settlement:   &middleware.SettlementConfig{MaxTurns: 5},
		NonStreaming: true,
	}, "finish?")
	if res.Err != nil {
		t.Fatalf("rejected goal_met run error = %v", res.Err)
	}
	if tsx.GoalMet {
		t.Fatalf("expected tsx.GoalMet = false when goal not proved")
	}
	if got := mdl.calls.Load(); got != 2 {
		t.Fatalf("rejected goal_met calls = %d, want 2", got)
	}

	// Now prove the goal in the store and confirm accepted goal_met returns directly in 1 call.
	goalNode, _ := ts.GetNode(g1)
	evNode, _ := ts.GetNode(ev)
	if err := ts.ProveGoal(goalNode, evNode, "proved"); err != nil {
		t.Fatal(err)
	}
	tsx2 := NewToolSet(ts, "planner")
	mdl2 := &scriptedDirectChatModel{
		responses: []*schema.Message{
			schema.AssistantMessage("", []schema.ToolCall{{
				ID:       "call-accept",
				Function: schema.FunctionCall{Name: "goal_met", Arguments: `{"reason":"all goals proved"}`},
			}}),
			schema.AssistantMessage("should not run", nil),
		},
	}
	res2 := runner.Run(context.Background(), runner.Options{
		Name:         "planner",
		Model:        mdl2,
		Tools:        []einotool.BaseTool{tsx2.goalMet()},
		Settlement:   &middleware.SettlementConfig{MaxTurns: 5},
		NonStreaming: true,
	}, "finish now")
	if res2.Err != nil {
		t.Fatalf("accepted goal_met run error = %v", res2.Err)
	}
	if !tsx2.GoalMet || tsx2.Reason != "all goals proved" {
		t.Fatalf("expected GoalMet=true with reason, got met=%v reason=%q", tsx2.GoalMet, tsx2.Reason)
	}
	if got := mdl2.calls.Load(); got != 1 {
		t.Fatalf("accepted goal_met calls = %d, want 1", got)
	}
}

func TestSetGoalsReturnDirectlyScope(t *testing.T) {
	t.Run("goals decomposer returns directly after parallel constraint and goals", func(t *testing.T) {
		ts := newTestExploration(t, "decompose-direct")

		mdl := &scriptedDirectChatModel{
			responses: []*schema.Message{
				schema.AssistantMessage("", []schema.ToolCall{
					{
						ID:       "call-c",
						Function: schema.FunctionCall{Name: "set_constraints", Arguments: `{"type":"deny","text":"do not brute force"}`},
					},
					{
						ID:       "call-g",
						Function: schema.FunctionCall{Name: "set_goals", Arguments: `{"goals":[{"text":"obtain admin session","vulnclass":"AuthBypass"}]}`},
					},
				}),
				schema.AssistantMessage("should not run", nil),
			},
		}

		goals := DecomposeGoalsWithProvider(context.Background(), mdl, t.TempDir(), "get admin session", "no brute force", nil, ts, 0, true, 0, nil)
		if len(goals) != 1 || goals[0].Text != "obtain admin session" {
			t.Fatalf("decomposed goals = %+v", goals)
		}
		if got := mdl.calls.Load(); got != 1 {
			t.Fatalf("decomposer model calls = %d, want 1", got)
		}
		cs, err := ts.ListConstraints()
		if err != nil || len(cs) != 1 {
			t.Fatalf("expected parallel set_constraints to finish before direct return, got %+v err=%v", cs, err)
		}
	})

	t.Run("goals decomposer retries when set_goals fails validation", func(t *testing.T) {
		ts := newTestExploration(t, "decompose-retry")

		mdl := &scriptedDirectChatModel{
			responses: []*schema.Message{
				schema.AssistantMessage("", []schema.ToolCall{{
					ID:       "call-bad",
					Function: schema.FunctionCall{Name: "set_goals", Arguments: `{"text":"   "}`},
				}}),
				schema.AssistantMessage("", []schema.ToolCall{{
					ID:       "call-ok",
					Function: schema.FunctionCall{Name: "set_goals", Arguments: `{"text":"read /flag"}`},
				}}),
				schema.AssistantMessage("should not run", nil),
			},
		}

		goals := DecomposeGoalsWithProvider(context.Background(), mdl, t.TempDir(), "read /flag", "", nil, ts, 0, true, 0, nil)
		if len(goals) != 1 || goals[0].Text != "read /flag" {
			t.Fatalf("decomposed goals = %+v", goals)
		}
		if got := mdl.calls.Load(); got != 2 {
			t.Fatalf("decomposer retry calls = %d, want 2", got)
		}
	})

	t.Run("mainagent set_goals keeps follow-up assistant reply", func(t *testing.T) {
		ts := newTestExploration(t, "mainagent-set-goals")

		tsx := NewToolSet(ts, "mainagent")
		mdl := &scriptedDirectChatModel{
			responses: []*schema.Message{
				schema.AssistantMessage("", []schema.ToolCall{{
					ID:       "call-add",
					Function: schema.FunctionCall{Name: "set_goals", Arguments: `{"text":"check SSRF"}`},
				}}),
				schema.AssistantMessage("已为你新增目标：check SSRF。", nil),
			},
		}

		res := runner.Run(context.Background(), runner.Options{
			Name:         "mainagent",
			Model:        mdl,
			Tools:        []einotool.BaseTool{tsx.setGoals()},
			Settlement:   &middleware.SettlementConfig{MaxTurns: 5},
			NonStreaming: true,
		}, "请加一个 SSRF 目标")
		if res.Err != nil {
			t.Fatalf("mainagent run error = %v", res.Err)
		}
		if got := mdl.calls.Load(); got != 2 {
			t.Fatalf("mainagent calls = %d, want 2 (must produce user-facing reply)", got)
		}
		if res.Text != "已为你新增目标：check SSRF。" {
			t.Fatalf("mainagent reply = %q", res.Text)
		}
	})
}

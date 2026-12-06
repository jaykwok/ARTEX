package server

import (
	"context"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/cloudwego/eino/schema"
)

func TestEngineComposeGraphGateSkipAndGoallessDone(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	e := NewEngine(m)
	task, err := m.CreateTask("graph gate test", "verify goalless branch", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	// 1. Without a configured planner, gate skips cleanly.
	st, err := e.runPlanGraph(t.Context(), task, "manual")
	if err != nil {
		t.Fatalf("runPlanGraph (unconfigured): %v", err)
	}
	if !st.Skip || st.SkipReason != "llm_unconfigured" {
		t.Fatalf("expected skip llm_unconfigured, got %+v", st)
	}

	// 2. With a planner installed but zero open goals and zero active intents,
	// gate enters the goalless branch and marks the task done without invoking LLM.
	called := 0
	pl := agent.NewPlanner(retestProvider{complete: func(context.Context, []*schema.Message) (*schema.Message, error) {
		called++
		return schema.AssistantMessage("should not run", nil), nil
	}}, "test", m.dir, nil, 10000, 1)
	pl.SetNonStreaming(func() bool { return true })
	wk := agent.NewWorker(retestProvider{}, "test", m.dir, nil, 10000, 1)
	e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return pl, wk })

	st, err = e.runPlanGraph(t.Context(), task, "edge")
	if err != nil {
		t.Fatalf("runPlanGraph (goalless): %v", err)
	}
	if !st.Skip || st.SkipReason != "goalless" {
		t.Fatalf("expected skip goalless, got %+v", st)
	}
	if called != 0 {
		t.Fatalf("planner LLM should not run on goalless branch, calls=%d", called)
	}
	if got := m.TaskStatus(task.ID); got != "done" {
		t.Fatalf("goalless task status=%q, want done", got)
	}
}

func TestEngineComposeGraphPlanAndDispatch(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	e := NewEngine(m)
	task, err := m.CreateTask("graph plan dispatch", "find issues", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	if _, err := task.Store.AddNode(db.KindGoal, map[string]any{"text": "verify login flow"}, 0, "open", "system", nil); err != nil {
		t.Fatal(err)
	}
	// Pre-seed an open intent so worker_dispatch observes an active frontier and wakes workers.
	if _, err := task.Store.AddIntent(map[string]any{"action": "probe login"}, 1, nil, "planner"); err != nil {
		t.Fatal(err)
	}

	pl := agent.NewPlanner(retestProvider{complete: func(context.Context, []*schema.Message) (*schema.Message, error) {
		return schema.AssistantMessage("planned next step", nil), nil
	}}, "test", m.dir, nil, 10000, 1)
	pl.SetNonStreaming(func() bool { return true })
	wk := agent.NewWorker(retestProvider{}, "test", m.dir, nil, 10000, 1)
	e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return pl, wk })

	st, err := e.runPlanGraph(t.Context(), task, "edge")
	if err != nil {
		t.Fatalf("runPlanGraph: %v", err)
	}
	if st.Skip || st.GoalMet || st.RoundNum != 1 || !st.Dispatched {
		t.Fatalf("unexpected graph state: %+v", st)
	}
	select {
	case <-e.workWakeChan(task.ID):
	default:
		t.Fatal("worker_dispatch node did not wake workers")
	}
}

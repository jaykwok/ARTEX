package server

import (
	"context"
	"errors"
	"testing"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
)

type recordingToolUsage struct {
	rows []*db.ToolUsage
	err  error
}

func (r *recordingToolUsage) InsertToolUsage(row *db.ToolUsage) error {
	cp := *row
	r.rows = append(r.rows, &cp)
	return r.err
}

func TestMeterToolRecordsAttributionAndDelegates(t *testing.T) {
	calls := 0
	base := einotools.NewFuncTool("record_fact", "", nil, false, false, func(context.Context, string) (string, error) {
		calls++
		return "", nil
	})
	recorder := &recordingToolUsage{}
	ri := agent.RunInfo{TaskID: 42, ExplorationID: 8, IntentID: 9, SessionID: "session-1"}
	wrapped := meterTool(base, recorder, "record_fact", "worker", ri).(einotool.InvokableTool)

	if _, err := wrapped.InvokableRun(context.Background(), `{"secret":"not persisted"}`); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("delegate calls: want 1, got %d", calls)
	}
	if len(recorder.rows) != 1 {
		t.Fatalf("usage rows: want 1, got %d", len(recorder.rows))
	}
	got := recorder.rows[0]
	if got.ToolKey != "record_fact" || got.AgentKey != "worker" || got.TaskID != 42 ||
		got.ExplorationID != 8 || got.IntentID != 9 || got.SessionID != "session-1" {
		t.Fatalf("unexpected attribution: %+v", got)
	}
}

func TestMeterToolFailureDoesNotBreakInvocation(t *testing.T) {
	calls := 0
	base := einotools.NewFuncTool("list_facts", "", nil, true, true, func(context.Context, string) (string, error) {
		calls++
		return "", nil
	})
	recorder := &recordingToolUsage{err: errors.New("ledger unavailable")}
	wrapped := meterTool(base, recorder, "list_facts", "worker", agent.RunInfo{}).(einotool.InvokableTool)

	if _, err := wrapped.InvokableRun(context.Background(), `{}`); err != nil {
		t.Fatalf("metering error leaked into tool call: %v", err)
	}
	if calls != 1 {
		t.Fatalf("delegate calls: want 1, got %d", calls)
	}
}

func TestToolDecoratorPreservesCapabilities(t *testing.T) {
	base := einotools.NewFuncTool("analyze_image", "", nil, true, true, func(context.Context, string) (string, error) {
		return "ok", nil
	})
	scoped := &visionScopedTool{ToolDecorator: einotools.ToolDecorator{Inner: base}}
	if !scoped.ReadOnly() {
		t.Fatal("visionScopedTool dropped ReadOnly capability")
	}
	if !scoped.ConcurrencySafe() {
		t.Fatal("visionScopedTool dropped ConcurrencySafe capability")
	}
	if !scoped.AllowedAgent("worker") || scoped.AllowedAgent("planner") {
		t.Fatal("visionScopedTool AllowedAgent check failed")
	}
	metered := meterTool(scoped, &recordingToolUsage{}, "analyze_image", "worker", agent.RunInfo{})
	if ro, ok := metered.(einotools.ReadOnlyTool); !ok || !ro.ReadOnly() {
		t.Fatal("meteredTool dropped ReadOnly capability")
	}
	if cs, ok := metered.(einotools.ConcurrencySafeTool); !ok || !cs.ConcurrencySafe() {
		t.Fatal("meteredTool dropped ConcurrencySafe capability")
	}
	if sc, ok := metered.(einotools.AgentScopedTool); !ok || !sc.AllowedAgent("worker") || sc.AllowedAgent("planner") {
		t.Fatal("meteredTool dropped AllowedAgent capability")
	}
}

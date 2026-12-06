package agent

import (
	"context"
	"strings"
	"testing"

	einotools "github.com/Autumn-27/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
)

func TestDomainToolsSurviveNilStores(t *testing.T) {
	inputs := []string{
		`{}`,
		`{"id":379,"asset_id":1,"goal_id":1,"evidence_id":1,"intent_id":1,"node_id":1,"work_id":1,` +
			`"summary":"x","reason":"x","name":"x","severity":"low","vulnclass":"x","text":"x","q":"x"}`,
	}
	for _, tool := range NewToolSet(nil, "").AllDomainTools() {
		name := einotools.ToolName(tool)
		inv := tool.(einotool.InvokableTool)
		for _, in := range inputs {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("%s panicked with nil stores on %s: %v", name, in, r)
					}
				}()
				if _, err := inv.InvokableRun(context.Background(), in); err != nil {
					t.Fatalf("%s returned a transport error: %v", name, err)
				}
			}()
		}
	}
}

func TestExplorationToolRefusesWithoutTask(t *testing.T) {
	ts := NewToolSet(nil, "")
	res, err := ts.NodeDetailTool().(einotool.InvokableTool).InvokableRun(context.Background(), `{"id":379}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(res, "Error:") || !strings.Contains(res, "任务上下文") {
		t.Fatalf("want an explanatory tool error, got %q", res)
	}
}

func TestGuardPanicConvertsPanicToToolError(t *testing.T) {
	boom := einotools.NewFuncTool("boom", "boom", map[string]any{"type": "object"}, false, false, func(context.Context, string) (string, error) {
		panic("nil map write")
	})
	res, err := guardPanic(boom).(einotool.InvokableTool).InvokableRun(context.Background(), `{}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res, "nil map write") {
		t.Fatalf("want the panic reported as a tool error, got %q", res)
	}
}

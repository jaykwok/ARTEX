package agent

import (
	"context"
	"testing"

	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func TestWithSubagentToolsMountScope(t *testing.T) {
	tools := []einotool.BaseTool{
		einotools.NewFuncTool("Read", "read", map[string]any{"type": "object"}, true, true,
			func(context.Context, string) (string, error) { return "", nil }),
		einotools.NewFuncTool("Bash", "bash", map[string]any{"type": "object"}, false, false,
			func(context.Context, string) (string, error) { return "", nil }),
	}
	prov := captureUsageChatModel{stream: func(context.Context, *schema.StreamWriter[*schema.Message]) {}}

	got := withSubagentTools(context.Background(), "worker", tools, prov, nil, nil, false, 0)
	if len(got) != 2 {
		t.Fatalf("worker got %d subagent tools, want 2", len(got))
	}
	if n0, n1 := einotools.ToolName(got[0]), einotools.ToolName(got[1]); n0 != "Agent" || n1 != "RunWorkflow" {
		t.Fatalf("tool names = %q, %q", n0, n1)
	}
	for _, key := range []string{"planner", "goals", "recon", "traffic_analyst"} {
		if extra := withSubagentTools(context.Background(), key, tools, prov, nil, nil, false, 0); len(extra) != 0 {
			t.Fatalf("%s must not receive subagent tools, got %d", key, len(extra))
		}
	}
}

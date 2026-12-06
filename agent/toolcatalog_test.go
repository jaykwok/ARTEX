package agent

import (
	"context"
	"encoding/json"
	"testing"

	einotools "github.com/Autumn-27/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
)

func TestBuiltinToolSeeds(t *testing.T) {
	seeds := BuiltinToolSeeds()
	if len(seeds) == 0 {
		t.Fatal("no seeds")
	}
	byKey := map[string]ToolSeed{}
	for _, s := range seeds {
		if s.Key == "" || s.Desc == "" {
			t.Errorf("seed %q missing key/desc", s.Key)
		}
		byKey[s.Key] = s
	}
	rf, ok := byKey["record_fact"]
	hasWorker := false
	for _, a := range rf.Agents {
		if a == "worker" {
			hasWorker = true
		}
	}
	if !ok || !hasWorker {
		t.Errorf("record_fact agents = %v, want to include worker", rf.Agents)
	}
	if ts, ok := byKey["add_task_scope"]; !ok || len(ts.Agents) == 0 {
		t.Errorf("add_task_scope not seeded / has no agent binding: %v", ts.Agents)
	}
	for _, k := range []string{"Bash", "Read", "Write", "Edit", "Grep", "sleep"} {
		if _, ok := byKey[k]; ok {
			t.Errorf("SDK tool %q should not be seeded", k)
		}
	}
}

func TestDecorateToolInjectsDefaults(t *testing.T) {
	var seen map[string]any
	base := einotools.NewFuncTool("probe", "orig", map[string]any{"type": "object"}, false, false, func(_ context.Context, in string) (string, error) {
		_ = json.Unmarshal([]byte(in), &seen)
		return "ok", nil
	})
	schemaMap := map[string]any{"type": "object", "properties": map[string]any{
		"limit": map[string]any{"type": "integer", "description": "n", "default": float64(3)},
		"q":     map[string]any{"type": "string", "description": "query"},
	}}
	dec := DecorateTool(base, "new desc", schemaMap)
	_, desc, _ := ToolMeta(dec)
	if desc != "new desc" {
		t.Errorf("description = %q", desc)
	}

	inv := dec.(einotool.InvokableTool)
	if _, err := inv.InvokableRun(context.Background(), `{"q":"x"}`); err != nil {
		t.Fatal(err)
	}
	if seen["limit"] != float64(3) || seen["q"] != "x" {
		t.Errorf("injected = %v, want limit=3 q=x", seen)
	}

	if _, err := inv.InvokableRun(context.Background(), `{"limit":9}`); err != nil {
		t.Fatal(err)
	}
	if seen["limit"] != float64(9) {
		t.Errorf("limit = %v, want 9 (no override)", seen["limit"])
	}
}

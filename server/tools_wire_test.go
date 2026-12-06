package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	einotools "github.com/Autumn-27/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
)

func names(tools []einotool.BaseTool) map[string]einotool.BaseTool {
	m := map[string]einotool.BaseTool{}
	for _, t := range tools {
		m[einotools.ToolName(t)] = t
	}
	return m
}

// TestWireTools verifies end-to-end against SQLite: wireTools seeds the catalog,
// ToolResolve keeps record_fact for worker but drops it for planner (not bound),
// and an edited description + injected default flow through.
func TestWireTools(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatalf("no database config (%v)", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("SQLite unavailable (%v)", err)
	}
	defer pg.Close()

	wireTools(pg, nil)
	t.Cleanup(func() { agent.ToolResolve = nil })
	t.Setenv("AGENT_CORE_DISABLE_INTERACTIVE_SHELL", "1")

	rf, err := pg.GetTool("record_fact")
	if err != nil || rf == nil {
		t.Fatalf("record_fact not seeded: %v", err)
	}

	ts := agent.NewToolSet(nil, "")
	base := append(ts.WorkerTools(), einotools.DefaultTools(einotools.Config{})...)
	ctx := context.Background()

	worker := names(agent.ToolResolve(ctx, "worker", base))
	if _, ok := worker["record_fact"]; !ok {
		t.Error("worker lost record_fact")
	}
	if bash, ok := worker["Bash"]; !ok {
		t.Error("worker lost Bash (should pass through)")
	} else {
		_, gotDesc, _ := agent.ToolMeta(bash)
		_, wantDesc, _ := agent.ToolMeta(einotools.NewBashTool(einotools.Config{}))
		if gotDesc != wantDesc {
			t.Error("Bash should pass through undecorated, but description changed")
		}
	}
	planner := names(agent.ToolResolve(ctx, "planner", base))
	if _, ok := planner["record_fact"]; ok {
		t.Error("planner should not get record_fact (not bound)")
	}

	t.Cleanup(func() { _ = pg.UpsertToolForce(rf.Key, rf.Description, rf.Schema, mustJSON(rf.Agents)) })
	var scMap map[string]any
	_ = json.Unmarshal(rf.Schema, &scMap)
	if props, ok := scMap["properties"].(map[string]any); ok {
		if conf, ok := props["confidence"].(map[string]any); ok {
			conf["default"] = "inferred"
		}
	}
	edited := mustJSON(scMap)
	if err := pg.UpdateTool(rf.Key, "EDITED DESC", edited, mustJSON([]string{"worker"}), true); err != nil {
		t.Fatal(err)
	}

	worker2 := names(agent.ToolResolve(ctx, "worker", base))
	got := worker2["record_fact"]
	if got == nil {
		t.Fatal("record_fact missing after edit")
	}
	_, gotDesc, gotSchema := agent.ToolMeta(got)
	if gotDesc != "EDITED DESC" {
		t.Errorf("description = %q, want EDITED DESC", gotDesc)
	}
	props := gotSchema["properties"].(map[string]any)
	conf := props["confidence"].(map[string]any)
	if conf["default"] != "inferred" {
		t.Errorf("confidence.default = %v, want inferred", conf["default"])
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

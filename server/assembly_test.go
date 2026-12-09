package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
)

// TestAssembleVisibleSkill verifies a filesystem skill made visible to an agent is
// loaded into DeferredInfo.SkillCatalog via the wired ToolAugment hook. Skills
// live on disk under skillDir; visibility is a per-agent (agent × skill_name)
// row keyed by the skill's directory name.
func TestAssembleVisibleSkill(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatalf("no database config (%v)", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("SQLite unavailable (%v)", err)
	}
	defer pg.Close()

	skillDir := t.TempDir()
	const skillName = "t-assemble"
	if err := os.MkdirAll(filepath.Join(skillDir, skillName), 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: t-assemble\ndescription: do the thing\n---\ndo the thing"
	if err := os.WriteFile(filepath.Join(skillDir, skillName, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}

	augment := buildAgentAugment(pg, skillDir, newMCPSchemaStore(), nil)
	ctx := agent.WithRuntimeHooks(context.Background(), &agent.RuntimeHooks{ToolAugment: augment})

	ag, _ := pg.GetAgentByKey("planner")
	if ag == nil {
		t.Fatal("planner agent missing")
	}

	orig, _ := pg.AgentSkillNames(ag.ID)
	if err := pg.SetAgentSkillVisibility(ag.ID, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.SetAgentSkillVisibility(ag.ID, orig) })

	// before: skill not visible -> no SkillCatalog entry
	_, def, cleanup := augment(ctx, "planner")
	cleanup()
	if def.SkillCatalog != nil && len(def.SkillCatalog.Entries()) > 0 {
		t.Fatalf("expected no visible skills before toggle, got %d", len(def.SkillCatalog.Entries()))
	}

	// make the skill visible to planner
	if err := pg.ToggleSkillVisibility(ag.ID, skillName, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.ToggleSkillVisibility(ag.ID, skillName, false) })

	// after: skill appears in SkillCatalog
	_, def, cleanup = augment(ctx, "planner")
	defer cleanup()
	if def.SkillCatalog == nil {
		t.Fatalf("expected SkillCatalog after making the skill visible")
	}
	if _, ok := def.SkillCatalog.Entry(skillName); !ok {
		t.Fatalf("expected %q in SkillCatalog", skillName)
	}

	// AugmentTools propagates SkillCatalog cleanly
	_, def2, c2 := agent.AugmentTools(ctx, "planner", nil)
	defer c2()
	if def2.SkillCatalog == nil {
		t.Fatalf("AugmentTools should surface SkillCatalog")
	}
	if _, ok := def2.SkillCatalog.Entry(skillName); !ok {
		t.Fatalf("AugmentTools SkillCatalog missing %q", skillName)
	}
}

package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/einoruntime/middleware"
	"github.com/Autumn-27/artex/internal/toolrun"
)

func (t *ToolSet) verifyGoal(goal, ev *db.Node) error {
	if ev.State != "confirmed" {
		return fmt.Errorf("evidence must be confirmed; task roots and dismissed nodes are not proof")
	}
	if ev.Kind == db.KindFinding {
		confirmed, err := t.ts.FindingConfirmed(ev.ID)
		if err != nil {
			return err
		}
		if !confirmed {
			return fmt.Errorf("finding evidence must have confirmed status and recorded evidence")
		}
	}
	var g struct {
		VulnClass string   `json:"vulnclass"`
		Coverage  *float64 `json:"coverage_min_pct"`
	}
	if err := json.Unmarshal(goal.Payload, &g); err != nil {
		return fmt.Errorf("invalid goal payload: %w", err)
	}
	if g.Coverage != nil {
		if *g.Coverage < 0 || *g.Coverage > 100 {
			return fmt.Errorf("coverage_min_pct must be between 0 and 100")
		}
		if t.as == nil || t.taskID <= 0 || t.coverageDisabled || !t.as.CoverageEnabled(t.taskID) {
			return fmt.Errorf("coverage verification unavailable or disabled")
		}
		cov, err := t.as.TaskCoverageWithSources(t.taskID)
		if err != nil {
			return fmt.Errorf("coverage lookup: %w", err)
		}
		if cov.Pct == nil {
			return fmt.Errorf("coverage scope has no assets; cannot verify")
		}
		if *cov.Pct*100+1e-9 < *g.Coverage {
			return fmt.Errorf("asset coverage %.2f%% is below required %.2f%%", *cov.Pct*100, *g.Coverage)
		}
	}
	if shellClass(g.VulnClass) {
		var e struct {
			VulnClass string `json:"vulnclass"`
			Evidence  string `json:"evidence"`
		}
		if json.Unmarshal(ev.Payload, &e) != nil || ev.Kind != db.KindFinding || !shellClass(e.VulnClass) || strings.TrimSpace(e.Evidence) == "" {
			return fmt.Errorf("shell goal requires a shell finding with recorded interactive evidence; a fact, RCE or upload alone is insufficient")
		}
	}
	return nil
}

func shellClass(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "getshell", "webshell", "reverse_shell":
		return true
	}
	return false
}

// Recheck proofs at whole-task completion: scope, direct-source links or finding
// triage can change after an earlier goal was marked met.
func (t *ToolSet) allGoalsVerified() (bool, error) {
	met, err := t.ts.GoalsMet()
	if err != nil || !met {
		return false, err
	}
	goals, err := t.ts.ListByKind(db.KindGoal, 10000)
	if err != nil {
		return false, err
	}
	for _, goal := range goals {
		ids, err := t.ts.GoalEvidenceIDs(goal.ID)
		if err != nil {
			return false, err
		}
		valid := false
		for _, id := range ids {
			ev, err := t.ts.GetNodeWithSources(id)
			if err != nil {
				return false, err
			}
			if ev != nil && (ev.Kind == db.KindFact || ev.Kind == db.KindFinding) && t.verifyGoal(goal, ev) == nil {
				valid = true
				break
			}
		}
		if !valid {
			return false, nil
		}
	}
	return len(goals) > 0, nil
}

// newWorkerFinalizer builds the Eino WorkerFinalizerMiddleware enforcing that
// background tools have settled and probe findings/facts were written back
// before a worker cleanly exits (max 2 nudges).
func newWorkerFinalizer(tools *ToolSet, runs *toolrun.Manager) *middleware.WorkerFinalizerMiddleware {
	return middleware.NewWorkerFinalizerMiddleware(
		func() int {
			if runs == nil {
				return 0
			}
			return runs.Pending()
		},
		func() int {
			if tools == nil {
				return 0
			}
			return tools.Writes().Total()
		},
	)
}

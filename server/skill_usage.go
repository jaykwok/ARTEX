package server

import (
	"log"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/einoruntime/middleware"
)

// maxLedgerSkillName caps the skill name stored for a MISS — that string comes
// straight from the model and is otherwise unbounded.
const maxLedgerSkillName = 128

// skillAttemptRecorder returns an OnSkillAttempt callback that appends one
// skill_usage ledger row per skill invocation attempt (both hits and misses).
func skillAttemptRecorder(pg *db.DB, agentKey string, ri agent.RunInfo) func(name string, argsLen int, found bool, entry middleware.SkillEntry) {
	if pg == nil {
		return nil
	}
	return func(rawName string, argsLen int, found bool, entry middleware.SkillEntry) {
		name := strings.TrimSpace(rawName)
		if name == "" {
			return
		}
		// Resolve to the directory name so the ledger keys match
		// agent_skill_visibility and the skills page.
		if found && entry.Dir != "" {
			name = filepath.Base(entry.Dir)
		}
		if len(name) > maxLedgerSkillName {
			name = name[:maxLedgerSkillName]
		}
		if err := pg.InsertSkillUsage(&db.SkillUsage{
			Skill:         name,
			AgentKey:      agentKey,
			TaskID:        ri.TaskID,
			ExplorationID: ri.ExplorationID,
			IntentID:      ri.IntentID,
			SessionID:     ri.SessionID,
			ArgsLen:       argsLen,
			Found:         found,
		}); err != nil {
			log.Printf("[skillusage] insert: %v", err)
		}
	}
}

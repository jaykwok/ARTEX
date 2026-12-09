// Package checkpoint persists Eino ADK interrupt checkpoints and conversation
// histories into ARTEX's single SQLite database with explicit task/conversation
// ownership so deletion and archive/restore stay atomic.
package checkpoint

import (
	"encoding/json"
	"time"

	"github.com/cloudwego/eino/schema"
)

// GuardInterruptInfo is the user-facing interrupt payload emitted when a tool
// call triggers an "ask" approval rule.
type GuardInterruptInfo struct {
	PendingID     int64           `json:"pending_id"`
	ToolName      string          `json:"tool_name"`
	ToolInput     json.RawMessage `json:"tool_input"`
	Reason        string          `json:"reason"`
	TimeoutAction string          `json:"timeout_action"`
	ExpiresAt     *time.Time      `json:"expires_at,omitempty"`
}

// GuardInterruptState is the internal state persisted inside Eino's checkpoint
// when a tool call pauses for approval.
type GuardInterruptState struct {
	PendingID     int64
	ToolName      string
	OriginalInput string
	EditedInput   string
	Reason        string
}

// GuardResumeDecision is supplied to adk.Runner.ResumeWithParams when a user
// approves, denies, edits arguments, or when the timeout sweeper resolves a
// pending approval.
type GuardResumeDecision struct {
	PendingID   int64  `json:"pending_id"`
	Approved    bool   `json:"approved"`
	EditedInput string `json:"edited_input,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func init() {
	schema.RegisterName[*GuardInterruptInfo]("artex_guard_interrupt_info")
	schema.RegisterName[*GuardInterruptState]("artex_guard_interrupt_state")
	schema.RegisterName[*GuardResumeDecision]("artex_guard_resume_decision")
}

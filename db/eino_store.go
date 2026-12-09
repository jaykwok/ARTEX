package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// EinoOwner identifies the owning task+exploration OR standalone conversation
// for an eino_sessions or eino_checkpoints row. Exactly one ownership branch
// must be set.
type EinoOwner struct {
	TaskID         int64
	ExplorationID  int64
	ConversationID int64
}

// Validate ensures the owner unambiguously targets either a task or a conversation.
func (o EinoOwner) Validate() error {
	hasTask := o.TaskID > 0 || o.ExplorationID > 0
	hasConv := o.ConversationID > 0
	if hasTask && hasConv {
		return errors.New("eino owner cannot reference both task and conversation")
	}
	if hasTask {
		if o.TaskID <= 0 || o.ExplorationID <= 0 {
			return errors.New("task-owned eino record requires both task_id and exploration_id")
		}
		return nil
	}
	if !hasConv {
		return errors.New("eino record requires either (task_id, exploration_id) or conversation_id")
	}
	return nil
}

func (o EinoOwner) sqlArgs() (taskID, expID, convID any) {
	if o.ConversationID > 0 {
		return nil, nil, o.ConversationID
	}
	return o.TaskID, o.ExplorationID, nil
}

// SaveEinoCheckpoint upserts an Eino checkpoint with explicit task/conversation ownership.
func (d *DB) SaveEinoCheckpoint(ctx context.Context, id string, owner EinoOwner, runnerKind, runnerRef string, data []byte) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("checkpoint id is empty")
	}
	if err := owner.Validate(); err != nil {
		return err
	}
	if data == nil {
		data = []byte{}
	}
	tid, eid, cid := owner.sqlArgs()
	_, err := d.ExecContext(ctx, `
INSERT INTO eino_checkpoints (id, task_id, exploration_id, conversation_id, runner_kind, runner_ref, data, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, now())
ON CONFLICT (id) DO UPDATE SET
	task_id = excluded.task_id,
	exploration_id = excluded.exploration_id,
	conversation_id = excluded.conversation_id,
	runner_kind = excluded.runner_kind,
	runner_ref = excluded.runner_ref,
	data = excluded.data,
	updated_at = now()`,
		id, tid, eid, cid, runnerKind, runnerRef, data)
	return err
}

// LoadEinoCheckpoint reads checkpoint bytes by id.
func (d *DB) LoadEinoCheckpoint(ctx context.Context, id string) ([]byte, bool, error) {
	var data []byte
	err := d.QueryRowContext(ctx, `SELECT data FROM eino_checkpoints WHERE id=$1`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// DeleteEinoCheckpoint removes a single checkpoint after terminal completion or cancellation.
func (d *DB) DeleteEinoCheckpoint(ctx context.Context, id string) error {
	_, err := d.ExecContext(ctx, `DELETE FROM eino_checkpoints WHERE id=$1`, id)
	return err
}

// PauseIntentAwaitingApproval stops a parked worker only while its checkpoint
// still has a pending decision. Conversation history is retained.
func (s *ExplorationStore) PauseIntentAwaitingApproval(ctx context.Context, intentID int64) (bool, error) {
	ref := fmt.Sprintf("exp%d-worker-i%d", s.expID, intentID)
	// The state-change trigger revokes pending decisions and deletes their
	// checkpoint within this UPDATE, including when a live worker parks itself.
	res, err := s.db.ExecContext(ctx, `UPDATE exploration_nodes SET state='paused', blocked_reason=NULL,
content_version=content_version+1, completed_at=NULL
WHERE exploration_id=?1 AND id=?3 AND kind='intent' AND state='running'
AND EXISTS (SELECT 1 FROM intercept_pending p JOIN eino_checkpoints c ON c.id=p.checkpoint_id
WHERE c.exploration_id=?1 AND c.runner_kind='worker' AND c.runner_ref=?2 AND p.status='pending')`,
		s.expID, ref, intentID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RevokeConversationApprovals denies pending approvals and drops checkpoints
// for one conversation (used when a chat turn is manually stopped, including
// turns already parked on human approval). Returns true if any pending approval
// or checkpoint was removed.
func (d *DB) RevokeConversationApprovals(convID int64) (bool, error) {
	tx, err := d.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res1, err := tx.Exec(`UPDATE intercept_pending SET status='denied', decided_at=now(),
	audit=CASE WHEN audit IS NULL THEN NULL ELSE json_merge(audit, json_object('effective_action','deny','execution_status','not_executed')) END
WHERE status='pending' AND (conversation_id=$1
	OR checkpoint_id IN (SELECT id FROM eino_checkpoints WHERE conversation_id=$1))`, convID)
	if err != nil {
		return false, err
	}
	res2, err := tx.Exec(`DELETE FROM eino_checkpoints WHERE conversation_id=$1`, convID)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	n1, _ := res1.RowsAffected()
	n2, _ := res2.RowsAffected()
	return n1 > 0 || n2 > 0, nil
}

// RevokeTaskRunnerApprovals denies pending approvals for one runner kind on a
// task (e.g. a stopped main-agent turn) and drops its checkpoints. Returns true
// if any pending approval or checkpoint was removed.
func (d *DB) RevokeTaskRunnerApprovals(taskID, runnerKind string) (bool, error) {
	tx, err := d.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res1, err := tx.Exec(`UPDATE intercept_pending SET status='denied', decided_at=now(),
	audit=CASE WHEN audit IS NULL THEN NULL ELSE json_merge(audit, json_object('effective_action','deny','execution_status','not_executed')) END
WHERE status='pending' AND (
	(task_id=$1 AND runner_kind=$2)
	OR checkpoint_id IN (SELECT id FROM eino_checkpoints WHERE runner_kind=$2 AND task_id=CAST($1 AS INTEGER))
)`, taskID, runnerKind)
	if err != nil {
		return false, err
	}
	res2, err := tx.Exec(`DELETE FROM eino_checkpoints WHERE runner_kind=$2 AND task_id=CAST($1 AS INTEGER)`, taskID, runnerKind)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	n1, _ := res1.RowsAffected()
	n2, _ := res2.RowsAffected()
	return n1 > 0 || n2 > 0, nil
}

// SaveEinoSession upserts serialized Eino []*schema.Message JSON with explicit ownership.
func (d *DB) SaveEinoSession(ctx context.Context, sessionID string, owner EinoOwner, messagesJSON []byte) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("session_id is empty")
	}
	if err := owner.Validate(); err != nil {
		return err
	}
	if len(messagesJSON) == 0 {
		messagesJSON = []byte("[]")
	}
	tid, eid, cid := owner.sqlArgs()
	_, err := d.ExecContext(ctx, `
INSERT INTO eino_sessions (session_id, task_id, exploration_id, conversation_id, messages, updated_at)
VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (session_id) DO UPDATE SET
	task_id = excluded.task_id,
	exploration_id = excluded.exploration_id,
	conversation_id = excluded.conversation_id,
	messages = excluded.messages,
	updated_at = now()`,
		sessionID, tid, eid, cid, string(messagesJSON))
	return err
}

// LoadEinoSession reads a session's serialized message array JSON.
func (d *DB) LoadEinoSession(ctx context.Context, sessionID string) (json.RawMessage, bool, error) {
	var raw string
	err := d.QueryRowContext(ctx, `SELECT messages FROM eino_sessions WHERE session_id=$1`, sessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return json.RawMessage(raw), true, nil
}

// InterceptCheckpointMeta describes checkpoint resume metadata on an intercept_pending row.
type InterceptCheckpointMeta struct {
	PendingID     int64
	CheckpointID  string
	InterruptID   string
	RunnerKind    string
	RunnerRef     string
	TimeoutAction string
	ExpiresAt     *time.Time
	Status        string
	ToolName      string
	ToolInput     json.RawMessage
}

// AttachInterceptCheckpoint records Eino Interrupt/Resume metadata on a pending approval row.
func (d *DB) AttachInterceptCheckpoint(
	pendingID int64,
	checkpointID, interruptID, runnerKind, runnerRef, timeoutAction string,
	expiresAt *time.Time,
) error {
	if timeoutAction == "" {
		timeoutAction = "deny"
	}
	_, err := d.Exec(`
UPDATE intercept_pending
SET checkpoint_id=$2, interrupt_id=$3, runner_kind=$4, runner_ref=$5, timeout_action=$6, expires_at=$7
WHERE id=$1`,
		pendingID, checkpointID, interruptID, runnerKind, runnerRef, timeoutAction, expiresAt)
	return err
}

// GetInterceptCheckpointMeta reads checkpoint metadata for a pending approval row.
func (d *DB) GetInterceptCheckpointMeta(pendingID int64) (*InterceptCheckpointMeta, error) {
	var m InterceptCheckpointMeta
	var toolInput string
	err := d.QueryRow(`
SELECT id, checkpoint_id, interrupt_id, runner_kind, runner_ref, timeout_action, expires_at, status, tool_name, tool_input
FROM intercept_pending WHERE id=$1`, pendingID).Scan(
		&m.PendingID, &m.CheckpointID, &m.InterruptID, &m.RunnerKind, &m.RunnerRef,
		&m.TimeoutAction, &m.ExpiresAt, &m.Status, &m.ToolName, &toolInput,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.ToolInput = json.RawMessage(toolInput)
	return &m, nil
}

// ClaimInterceptDecision atomically transitions an intercept_pending row from
// 'pending' to targetStatus. Returns claimed=true only for the winning caller,
// preventing a race between a user decision click and the timeout sweeper.
func (d *DB) ClaimInterceptDecision(pendingID int64, targetStatus string) (bool, error) {
	action := "deny"
	switch targetStatus {
	case "allowed":
		action = "allow"
	case "denied":
		action = "deny"
	case "timeout":
		// The effective action for a timeout is the rule's configured fallback.
		var ta string
		_ = d.QueryRow(`SELECT timeout_action FROM intercept_pending WHERE id=$1`, pendingID).Scan(&ta)
		if ta == "allow" {
			action = "allow"
		}
	}
	// ClaimInterceptDecision bypasses ResolveIntercept; without mirroring its audit
	// patch, CompleteIntercept's effective_action/execution_status predicate never
	// matches and the approval detail page stays at "not_started".
	res, err := d.Exec(`UPDATE intercept_pending SET status=$2, decided_at=now(),
		audit=CASE WHEN audit IS NULL THEN NULL ELSE json_merge(audit, json_object(
			'effective_action', $3,
			'execution_status', CASE
				WHEN $3='allow' AND audit->>'correlation' IS DISTINCT FROM 'exact' THEN 'unknown'
				WHEN $3='allow' THEN 'awaiting_result'
				ELSE 'not_executed' END)) END
		WHERE id=$1 AND status='pending'`, pendingID, targetStatus, action)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListExpiredPendingIntercepts returns pending checkpoint-backed approvals whose
// expires_at has elapsed.
func (d *DB) ListExpiredPendingIntercepts(now time.Time) ([]InterceptCheckpointMeta, error) {
	rows, err := d.Query(`
SELECT id, checkpoint_id, interrupt_id, runner_kind, runner_ref, timeout_action, expires_at, status, tool_name, tool_input
FROM intercept_pending
WHERE status='pending' AND checkpoint_id<>'' AND expires_at IS NOT NULL AND expires_at <= $1
ORDER BY expires_at ASC`, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InterceptCheckpointMeta
	for rows.Next() {
		var m InterceptCheckpointMeta
		var toolInput string
		if err := rows.Scan(
			&m.PendingID, &m.CheckpointID, &m.InterruptID, &m.RunnerKind, &m.RunnerRef,
			&m.TimeoutAction, &m.ExpiresAt, &m.Status, &m.ToolName, &toolInput,
		); err != nil {
			return nil, err
		}
		m.ToolInput = json.RawMessage(toolInput)
		out = append(out, m)
	}
	return out, rows.Err()
}

// migrateV1ToV2 upgrades an existing v1 SQLite database in place to v2.
func migrateV1ToV2(tx *sql.Tx) error {
	addColIfMissing := func(table, col, ddl string) error {
		has, err := tableHasColumn(tx, table, col)
		if err != nil || has {
			return err
		}
		_, err = tx.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col, ddl))
		return err
	}
	if err := addColIfMissing("conversation_activities", "metadata", "JSON CHECK (json_valid(metadata)) NOT NULL DEFAULT '{}'"); err != nil {
		return err
	}
	for _, c := range []struct{ name, ddl string }{
		{"checkpoint_id", "TEXT NOT NULL DEFAULT ''"},
		{"interrupt_id", "TEXT NOT NULL DEFAULT ''"},
		{"runner_kind", "TEXT NOT NULL DEFAULT ''"},
		{"runner_ref", "TEXT NOT NULL DEFAULT ''"},
		{"timeout_action", "TEXT NOT NULL DEFAULT 'deny'"},
		{"expires_at", "DATETIME"},
	} {
		if err := addColIfMissing("intercept_pending", c.name, c.ddl); err != nil {
			return err
		}
	}
	// Extend agents_role_ck to include 'subagent' if the existing table lacks it.
	var createSQL string
	if err := tx.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='agents'`).Scan(&createSQL); err != nil {
		return err
	}
	if !strings.Contains(createSQL, "'subagent'") {
		if err := rebuildAgentsTableWithSubagentRole(tx); err != nil {
			return err
		}
	}
	return nil
}

func tableHasColumn(tx *sql.Tx, table, col string) (bool, error) {
	rows, err := tx.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid     int
			name    string
			typ     string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

func rebuildAgentsTableWithSubagentRole(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE agents_new (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			key               TEXT NOT NULL UNIQUE CHECK (key GLOB '[a-z]*' AND key NOT GLOB '*[^a-z0-9_]*'),
			name              TEXT NOT NULL,
			description       TEXT,
			role              TEXT NOT NULL,
			builtin           BOOLEAN NOT NULL DEFAULT true,
			enabled           BOOLEAN NOT NULL DEFAULT true,
			llm_profile_id    INTEGER REFERENCES llm_profiles(id) ON DELETE SET NULL,
			current_prompt_id INTEGER,
			max_turns         INTEGER NOT NULL DEFAULT 0,
			run_seconds       INTEGER NOT NULL DEFAULT 1200,
			web_search        BOOLEAN NOT NULL DEFAULT false,
			interactive_shell BOOLEAN NOT NULL DEFAULT false,
			wrapup_prompt     TEXT NOT NULL DEFAULT '',
			wrapup_max_turns  INTEGER NOT NULL DEFAULT 0,
			task_timeout_wrapup_prompt    TEXT NOT NULL DEFAULT '',
			task_timeout_wrapup_max_turns INTEGER NOT NULL DEFAULT 0,
			trigger_run_mode     TEXT    NOT NULL DEFAULT 'serial'  CHECK (trigger_run_mode IN ('serial','parallel')),
			trigger_merge_mode   TEXT    NOT NULL DEFAULT 'all' CHECK (trigger_merge_mode IN ('by_task','all','none')),
			trigger_max_parallel INTEGER NOT NULL DEFAULT 5,
			created_at        DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f','now') || '000000+00:00'),
			updated_at        DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f','now') || '000000+00:00'),
			CONSTRAINT agents_role_ck CHECK (role IN ('goals','main','planner','worker','assistant','subagent'))
		)`,
		`INSERT INTO agents_new SELECT * FROM agents`,
		`DROP TABLE agents`,
		`ALTER TABLE agents_new RENAME TO agents`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

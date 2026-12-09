package db

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestEinoOwnerConstraintAndSameTxDeletion(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	// 1. Orphan or dual-owner rows must be rejected by both Go validation and SQLite CHECK.
	if err := d.SaveEinoSession(ctx, "bad-empty", EinoOwner{}, []byte(`[]`)); err == nil {
		t.Fatal("expected error for empty owner")
	}
	if _, err := d.Exec(`INSERT INTO eino_sessions (session_id, messages) VALUES ('raw-orphan', '[]')`); err == nil {
		t.Fatal("SQLite CHECK constraint failed to reject orphan eino_sessions row")
	}
	if _, err := d.Exec(`INSERT INTO eino_checkpoints (id, data) VALUES ('raw-orphan', X'01')`); err == nil {
		t.Fatal("SQLite CHECK constraint failed to reject orphan eino_checkpoints row")
	}

	// 2. Task deletion cleans up owned sessions and checkpoints in the same transaction
	// while preserving another task's records.
	t1, err := d.CreateTask("t1 desc", "t1 goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := d.CreateTask("t2 desc", "t2 goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	owner1 := EinoOwner{TaskID: t1.ID, ExplorationID: t1.ExplorationID}
	owner2 := EinoOwner{TaskID: t2.ID, ExplorationID: t2.ExplorationID}

	if err := d.SaveEinoSession(ctx, "exp-t1-worker-i1", owner1, []byte(`[{"role":"user","content":"probe"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveEinoCheckpoint(ctx, "ckpt-t1", owner1, "worker", "{}", []byte("blob1")); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveEinoSession(ctx, "exp-t2-worker-i1", owner2, []byte(`[{"role":"user","content":"keep"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveEinoCheckpoint(ctx, "ckpt-t2", owner2, "worker", "{}", []byte("blob2")); err != nil {
		t.Fatal(err)
	}

	if _, err := d.DeleteTaskCascade(t1.ID, false, false, false); err != nil {
		t.Fatalf("DeleteTaskCascade: %v", err)
	}
	if _, ok, err := d.LoadEinoSession(ctx, "exp-t1-worker-i1"); err != nil || ok {
		t.Fatalf("t1 session survived task deletion: ok=%v err=%v", ok, err)
	}
	if _, ok, err := d.LoadEinoCheckpoint(ctx, "ckpt-t1"); err != nil || ok {
		t.Fatalf("t1 checkpoint survived task deletion: ok=%v err=%v", ok, err)
	}
	if _, ok, err := d.LoadEinoSession(ctx, "exp-t2-worker-i1"); err != nil || !ok {
		t.Fatalf("t2 session was unexpectedly deleted: ok=%v err=%v", ok, err)
	}
	if _, ok, err := d.LoadEinoCheckpoint(ctx, "ckpt-t2"); err != nil || !ok {
		t.Fatalf("t2 checkpoint was unexpectedly deleted: ok=%v err=%v", ok, err)
	}

	// 3. Standalone conversation deletion (single and batch) cleans up owned sessions & checkpoints.
	c1, err := d.CreateConversation("mainagent", "chat 1", nil)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := d.CreateConversation("mainagent", "chat 2", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SaveEinoSession(ctx, "conv-s1", EinoOwner{ConversationID: c1.ID}, []byte(`[{"role":"user","content":"c1"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveEinoCheckpoint(ctx, "ckpt-c1", EinoOwner{ConversationID: c1.ID}, "chat", "{}", []byte("c1")); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveEinoSession(ctx, "conv-s2", EinoOwner{ConversationID: c2.ID}, []byte(`[{"role":"user","content":"c2"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveEinoCheckpoint(ctx, "ckpt-c2", EinoOwner{ConversationID: c2.ID}, "chat", "{}", []byte("c2")); err != nil {
		t.Fatal(err)
	}

	if err := d.DeleteConversation(c1.ID); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}
	if _, ok, err := d.LoadEinoSession(ctx, "conv-s1"); err != nil || ok {
		t.Fatalf("c1 session survived DeleteConversation: ok=%v err=%v", ok, err)
	}
	if _, ok, err := d.LoadEinoCheckpoint(ctx, "ckpt-c1"); err != nil || ok {
		t.Fatalf("c1 checkpoint survived DeleteConversation: ok=%v err=%v", ok, err)
	}

	if _, err := d.DeleteConversations([]int64{c2.ID}); err != nil {
		t.Fatalf("DeleteConversations: %v", err)
	}
	if _, ok, err := d.LoadEinoSession(ctx, "conv-s2"); err != nil || ok {
		t.Fatalf("c2 session survived DeleteConversations: ok=%v err=%v", ok, err)
	}
	if _, ok, err := d.LoadEinoCheckpoint(ctx, "ckpt-c2"); err != nil || ok {
		t.Fatalf("c2 checkpoint survived DeleteConversations: ok=%v err=%v", ok, err)
	}
}

func TestEinoSessionArchiveRestoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	task, err := d.CreateTask("archive-eino desc", "archive-eino goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}

	owner := EinoOwner{TaskID: task.ID, ExplorationID: task.ExplorationID}
	wantMsgs := `[{"role":"user","content":"check auth"},{"role":"assistant","content":"found cookie issue"}]`
	sessionID := "exp-archive-worker-i1"
	if err := d.SaveEinoSession(ctx, sessionID, owner, []byte(wantMsgs)); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveEinoCheckpoint(ctx, "ckpt-archive", owner, "worker", "{}", []byte("transient-ckpt")); err != nil {
		t.Fatal(err)
	}

	// Step 1: Queue, claim, and snapshot (online tables must still be intact before CompleteTaskArchive).
	archive, err := d.QueueTaskArchive(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := d.ClaimTaskArchiveJob(ctx)
	if err != nil || claimed == nil || claimed.State != Archiving {
		t.Fatalf("claim=%+v err=%v", claimed, err)
	}
	var llmBuf bytes.Buffer
	snapshot, err := d.SnapshotTaskArchiveWithLLMRecords(task.ID, &llmBuf)
	if err != nil {
		t.Fatalf("SnapshotTaskArchiveWithLLMRecords: %v", err)
	}
	if snapshot.DataCounts["eino_sessions"] != 1 {
		t.Fatalf("snapshot eino_sessions count=%d want 1", snapshot.DataCounts["eino_sessions"])
	}
	// Online session must still exist until CompleteTaskArchive executes cleanup.
	if _, ok, err := d.LoadEinoSession(ctx, sessionID); err != nil || !ok {
		t.Fatalf("online session deleted prematurely before CompleteTaskArchive: ok=%v err=%v", ok, err)
	}

	// Step 2: Complete archive -> cleans up hot eino_sessions and eino_checkpoints.
	if err := d.CompleteTaskArchive(archive.ID, snapshot, "/tmp/eino-archive.tar.zst", "sha", 100, 50); err != nil {
		t.Fatalf("CompleteTaskArchive: %v", err)
	}
	if _, ok, err := d.LoadEinoSession(ctx, sessionID); err != nil || ok {
		t.Fatalf("hot eino_sessions not cleaned after CompleteTaskArchive: ok=%v err=%v", ok, err)
	}
	if _, ok, err := d.LoadEinoCheckpoint(ctx, "ckpt-archive"); err != nil || ok {
		t.Fatalf("hot eino_checkpoints not cleaned after CompleteTaskArchive: ok=%v err=%v", ok, err)
	}

	// Step 3: Restore archive -> eino_sessions history must be restored losslessly.
	if _, err := d.QueueTaskArchiveRestore(archive.ID); err != nil {
		t.Fatal(err)
	}
	claimedRestore, err := d.ClaimTaskArchiveJob(ctx)
	if err != nil || claimedRestore == nil || claimedRestore.State != Restoring {
		t.Fatalf("claim restore=%+v err=%v", claimedRestore, err)
	}
	if _, err := d.RestoreTaskArchiveWithLLMRecords(archive.ID, snapshot, 0, bytes.NewReader(llmBuf.Bytes())); err != nil {
		t.Fatalf("RestoreTaskArchiveWithLLMRecords: %v", err)
	}

	gotRaw, ok, err := d.LoadEinoSession(ctx, sessionID)
	if err != nil || !ok {
		t.Fatalf("restored eino_sessions missing: ok=%v err=%v", ok, err)
	}
	var gotVal, wantVal any
	if err := json.Unmarshal(gotRaw, &gotVal); err != nil {
		t.Fatalf("decode restored messages: %v", err)
	}
	_ = json.Unmarshal([]byte(wantMsgs), &wantVal)
	gotNorm, _ := json.Marshal(gotVal)
	wantNorm, _ := json.Marshal(wantVal)
	if string(gotNorm) != string(wantNorm) {
		t.Fatalf("restored session mismatch:\n got: %s\nwant: %s", gotNorm, wantNorm)
	}
	// Transient checkpoints are not snapshotted and stay absent after restore.
	if _, ok, err := d.LoadEinoCheckpoint(ctx, "ckpt-archive"); err != nil || ok {
		t.Fatalf("transient checkpoint should not be restored: ok=%v err=%v", ok, err)
	}
}

func TestInterceptCheckpointAtomicClaimAndExpiry(t *testing.T) {
	d := openTestDB(t)
	id, err := d.CreateInterceptPending(0, 0, "42", "worker", "Bash", json.RawMessage(`{"command":"id"}`), "ask rule")
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-10 * time.Second)
	if err := d.AttachInterceptCheckpoint(id, "ckpt-42", "intr-1", "worker", `{"task_id":42}`, "deny", &past); err != nil {
		t.Fatal(err)
	}
	expired, err := d.ListExpiredPendingIntercepts(time.Now().UTC())
	if err != nil || len(expired) != 1 || expired[0].CheckpointID != "ckpt-42" || expired[0].InterruptID != "intr-1" {
		t.Fatalf("expired=%+v err=%v", expired, err)
	}
	won1, err := d.ClaimInterceptDecision(id, "timeout")
	if err != nil || !won1 {
		t.Fatalf("first claim won=%v err=%v", won1, err)
	}
	won2, err := d.ClaimInterceptDecision(id, "allowed")
	if err != nil || won2 {
		t.Fatalf("second claim should lose race: won=%v err=%v", won2, err)
	}
}

func TestMigrateV1ToV2PreservesAgentPromptsAndAllowsSubagentRole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.sqlite")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an existing v1 DB: downgrade user_version=1 and check prompts survive re-open.
	a, err := d.GetAgentByKey("worker")
	if err != nil || a == nil {
		t.Fatalf("worker agent missing: %v", err)
	}
	if err := d.SeedPromptIfEmpty(a.ID, "custom worker prompt v1"); err != nil {
		t.Fatal(err)
	}
	// Force old agents CHECK constraint without 'subagent' to exercise rebuild path.
	if _, err := d.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`CREATE TABLE agents_old (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		key TEXT NOT NULL UNIQUE,
		name TEXT NOT NULL,
		description TEXT,
		role TEXT NOT NULL,
		builtin BOOLEAN NOT NULL DEFAULT true,
		enabled BOOLEAN NOT NULL DEFAULT true,
		llm_profile_id INTEGER,
		current_prompt_id INTEGER,
		max_turns INTEGER NOT NULL DEFAULT 0,
		run_seconds INTEGER NOT NULL DEFAULT 1200,
		web_search BOOLEAN NOT NULL DEFAULT false,
		interactive_shell BOOLEAN NOT NULL DEFAULT false,
		wrapup_prompt TEXT NOT NULL DEFAULT '',
		wrapup_max_turns INTEGER NOT NULL DEFAULT 0,
		task_timeout_wrapup_prompt TEXT NOT NULL DEFAULT '',
		task_timeout_wrapup_max_turns INTEGER NOT NULL DEFAULT 0,
		trigger_run_mode TEXT NOT NULL DEFAULT 'serial',
		trigger_merge_mode TEXT NOT NULL DEFAULT 'all',
		trigger_max_parallel INTEGER NOT NULL DEFAULT 5,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		CONSTRAINT agents_role_ck CHECK (role IN ('goals','main','planner','worker','assistant'))
	)`); err != nil {
		t.Fatal(err)
	}
	// A v1 database predates the 'subagent' role, so drop the built-in read-only
	// roles before recreating the old CHECK constraint.
	if _, err := d.Exec(`DELETE FROM agents WHERE role='subagent'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO agents_old SELECT * FROM agents; DROP TABLE agents; ALTER TABLE agents_old RENAME TO agents; PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	// Re-open triggers v1->v2 migration.
	d2, err := Open(path)
	if err != nil {
		t.Fatalf("re-open v1->v2: %v", err)
	}
	defer d2.Close()

	var promptCount int
	if err := d2.QueryRow(`SELECT count(*) FROM agent_prompts WHERE agent_id=$1`, a.ID).Scan(&promptCount); err != nil {
		t.Fatal(err)
	}
	if promptCount == 0 {
		t.Fatal("agent_prompts were cascade-deleted during v1->v2 agents rebuild!")
	}
	if _, err := d2.Exec(`INSERT INTO agents(key, name, role, description) VALUES ('recon_test', 'Recon', 'subagent', 'read-only')`); err != nil {
		t.Fatalf("insert subagent role failed after migration: %v", err)
	}
}

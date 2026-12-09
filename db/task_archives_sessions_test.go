package db

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestArchiveV4SessionRestoreRollsBackAndRetries(t *testing.T) {
	d := openTestDB(t)
	ctx := t.Context()
	task, err := d.CreateTask("archive", "test", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	owner := EinoOwner{TaskID: task.ID, ExplorationID: task.ExplorationID}
	want := "[\n  {\"content\":\"\\u4e2d" + strings.Repeat("x", 70000) + "\", \"n\":9007199254740993}\n]\n"
	for _, id := range []string{"s1", "s2"} {
		if err := d.SaveEinoSession(ctx, id, owner, []byte(want)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.SnapshotTaskArchiveWithStreams(task.ID, io.Discard, archiveFailWriter{}); err == nil {
		t.Fatal("session export ignored write error")
	}
	if raw, ok, err := d.LoadEinoSession(ctx, "s1"); err != nil || !ok || string(raw) != want {
		t.Fatal("failed export changed live session", err)
	}
	job, err := d.QueueTaskArchive(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.ClaimTaskArchiveJob(ctx); err != nil {
		t.Fatal(err)
	}
	var llm, sessions bytes.Buffer
	snap, err := d.SnapshotTaskArchiveWithStreams(task.ID, &llm, &sessions)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.CompleteTaskArchive(job.ID, snap, "archive", "digest", 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := d.QueueTaskArchiveRestore(job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ClaimTaskArchiveJob(ctx); err != nil {
		t.Fatal(err)
	}
	rows := bytes.SplitAfter(sessions.Bytes(), []byte("\n"))
	if len(rows) != 3 {
		t.Fatalf("expected 2 NDJSON rows, got %d", len(rows)-1)
	}
	var other archivedSession
	if err := json.Unmarshal(rows[1], &other); err != nil {
		t.Fatal(err)
	}
	other.TaskID++
	foreign, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string][]byte{
		"truncated": rows[0], "malformed": bytes.Join([][]byte{rows[0], []byte("{")}, nil),
		"duplicate": bytes.Repeat(rows[0], 2), "wrong owner": bytes.Join([][]byte{rows[0], foreign}, nil),
		"extra": bytes.Join([][]byte{sessions.Bytes(), rows[0]}, nil),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := d.RestoreTaskArchiveWithStreams(job.ID, snap, 0, bytes.NewReader(llm.Bytes()), bytes.NewReader(bad)); err == nil {
				t.Fatal("damaged stream accepted")
			}
			if _, ok, err := d.LoadEinoSession(ctx, "s1"); err != nil || ok {
				t.Fatal("partial session restore", ok, err)
			}
			if task, err := d.GetTask(owner.TaskID); err != nil || task != nil {
				t.Fatal("partial task visible", err)
			}
		})
	}
	if _, err := d.RestoreTaskArchiveWithStreams(job.ID, snap, 0, bytes.NewReader(llm.Bytes()), bytes.NewReader(sessions.Bytes())); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2"} {
		if raw, ok, err := d.LoadEinoSession(ctx, id); err != nil || !ok || string(raw) != want {
			t.Fatal("session bytes changed", id, err)
		}
	}
}

type archiveFailWriter struct{}

func (archiveFailWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestSessionArchiveManifestValidation(t *testing.T) {
	valid := func() *TaskArchiveSnapshot {
		return &TaskArchiveSnapshot{FormatVersion: 4, StreamedTables: map[string]string{"llm_records": TaskArchiveLLMRecordsPath, "eino_sessions": TaskArchiveEinoSessionsPath}, DataCounts: map[string]int64{"llm_records": 0, "eino_sessions": 0}}
	}
	for version := 1; version <= 4; version++ {
		s := valid()
		s.FormatVersion = version
		if version < 4 {
			delete(s.StreamedTables, "eino_sessions")
		}
		if version < 2 {
			delete(s.StreamedTables, "llm_records")
		}
		if err := s.ValidateStreams(); err != nil {
			t.Fatalf("v%d: %v", version, err)
		}
	}
	for i, modify := range []func(*TaskArchiveSnapshot){
		func(s *TaskArchiveSnapshot) { s.FormatVersion = 3 },
		func(s *TaskArchiveSnapshot) { delete(s.DataCounts, "eino_sessions") },
		func(s *TaskArchiveSnapshot) { delete(s.StreamedTables, "eino_sessions") },
		func(s *TaskArchiveSnapshot) { s.StreamedTables["eino_sessions"] = "../foreign" },
		func(s *TaskArchiveSnapshot) {
			s.Tables = map[string]json.RawMessage{"eino_sessions": json.RawMessage("[]")}
		},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			s := valid()
			modify(s)
			if !errors.Is(s.ValidateStreams(), ErrTaskArchiveFormatMismatch) {
				t.Fatal("accepted invalid manifest")
			}
		})
	}
}

func TestInlineSessionArchiveChecksOwnershipAndCount(t *testing.T) {
	for name, tc := range map[string]struct {
		raw    string
		count  int64
		reason string
	}{
		"other task":               {`[{"task_id":2,"exploration_id":3}]`, 1, "owner"},
		"other exploration":        {`[{"task_id":1,"exploration_id":4}]`, 1, "owner"},
		"independent conversation": {`[{"conversation_id":1}]`, 1, "owner"},
		"missing row":              {`[]`, 1, "count"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &TaskArchiveSnapshot{Tables: map[string]json.RawMessage{"eino_sessions": json.RawMessage(tc.raw)}, DataCounts: map[string]int64{"eino_sessions": tc.count}}
			if err := restoreInlineSessions(nil, s, 1, 3); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected %s error, got %v", tc.reason, err)
			}
		})
	}
}

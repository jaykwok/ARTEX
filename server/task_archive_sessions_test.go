package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
)

func TestArchiveV4SessionPackageRoundTrip(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	t.Setenv("ARTEX_DB_PATH", filepath.Join(dir, "test.sqlite"))
	m, err := NewManager(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s := &Server{ctx: ctx, m: m, engine: NewEngine(m)}
	task, err := m.pg.CreateTask("archive sessions", "test", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SetPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	o := db.EinoOwner{TaskID: task.ID, ExplorationID: task.ExplorationID}
	want := "[\n {\"role\": \"user\", \"content\": \"只读记录\\n\"}\n]"
	if err := m.pg.SaveEinoSession(ctx, "task-session", o, []byte(want)); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SaveEinoCheckpoint(ctx, "transient", o, "chat", "", []byte("temp")); err != nil {
		t.Fatal(err)
	}
	conv, err := m.pg.CreateConversation("mainagent", "independent", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SaveEinoSession(ctx, "independent", db.EinoOwner{ConversationID: conv.ID}, []byte("[]")); err != nil {
		t.Fatal(err)
	}
	job, err := m.pg.QueueTaskArchive(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.runOneTaskArchiveJob(); err != nil {
		t.Fatal(err)
	}
	job, err = m.pg.GetTaskArchive(job.ID)
	if err != nil || job == nil || job.FormatVersion != 4 || job.State != db.ArchiveReady {
		t.Fatalf("archive: %+v, %v", job, err)
	}
	extracted := t.TempDir()
	if err := extractTaskArchivePackage(job.ArchivePath, job.SHA256, extracted); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(extracted, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var snap db.TaskArchiveSnapshot
	if err := json.Unmarshal(manifest, &snap); err != nil {
		t.Fatal(err)
	}
	if err := snap.ValidateStreams(); err != nil || snap.FormatVersion != 4 || snap.DataCounts["eino_sessions"] != 1 {
		t.Fatalf("manifest: %v, %v", snap.DataCounts, err)
	}
	stream, err := os.ReadFile(filepath.Join(extracted, filepath.FromSlash(db.TaskArchiveEinoSessionsPath)))
	if err != nil {
		t.Fatal(err)
	}
	var row struct{ Messages string }
	if err := json.Unmarshal(stream, &row); err != nil || row.Messages != want {
		t.Fatalf("streamed messages: %q, %v", row.Messages, err)
	}
	if _, ok, err := m.pg.LoadEinoSession(ctx, "task-session"); err != nil || ok {
		t.Fatal("hot session after archive", err)
	}
	if _, ok, err := m.pg.LoadEinoSession(ctx, "independent"); err != nil || !ok {
		t.Fatal("independent session changed", err)
	}
	if _, err := m.pg.QueueTaskArchiveRestore(job.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := m.pg.ClaimTaskArchiveJob(ctx)
	if err != nil || claimed == nil || claimed.ID != job.ID || claimed.State != db.Restoring {
		t.Fatalf("restore claim: %+v, %v", claimed, err)
	}
	// Damage only the extracted copy. A failed import must retain the original
	// verified package so retry can extract it again from scratch.
	if err := os.Truncate(filepath.Join(extracted, filepath.FromSlash(db.TaskArchiveEinoSessionsPath)), 0); err != nil {
		t.Fatal(err)
	}
	if err := s.restoreTaskArchivePayload(claimed, &snap, extracted); err == nil {
		t.Fatal("missing session row accepted")
	}
	if _, err := os.Stat(job.ArchivePath); err != nil {
		t.Fatal("original package not available for retry", err)
	}
	if _, ok, err := m.pg.LoadEinoSession(ctx, "task-session"); err != nil || ok {
		t.Fatal("damaged stream exposed a partial restore", err)
	}
	if err := s.restoreTaskArchive(claimed); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := m.pg.LoadEinoSession(ctx, "task-session"); err != nil || !ok || string(got) != want {
		t.Fatalf("restored messages: %q, %v", got, err)
	}
	history, err := checkpoint.NewSessionStore(m.pg).Load(ctx, "task-session")
	if err != nil || len(history) != 1 || history[0].Content != "只读记录\n" || history[0].Role != "user" {
		t.Fatalf("restored Eino history: %+v, %v", history, err)
	}
	if _, ok, err := m.pg.LoadEinoCheckpoint(ctx, "transient"); err != nil || ok {
		t.Fatal("checkpoint unexpectedly restored", err)
	}
	if _, err := os.Stat(job.ArchivePath); !os.IsNotExist(err) {
		t.Fatal("package was not consumed", err)
	}
}

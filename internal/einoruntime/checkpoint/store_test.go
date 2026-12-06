package checkpoint

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/cloudwego/eino/schema"
)

func TestSQLiteCheckPointAndSessionStores(t *testing.T) {
	ctx := context.Background()
	pg, err := db.Open(filepath.Join(t.TempDir(), "ckpt.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()

	task, err := pg.CreateTask("ckpt-task desc", "ckpt-task goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	owner := db.EinoOwner{TaskID: task.ID, ExplorationID: task.ExplorationID}

	cpStore := NewSQLiteCheckPointStore(pg)
	// Missing owner metadata must fail cleanly.
	if err := cpStore.Set(ctx, "cp-1", []byte("abc")); err == nil {
		t.Fatal("expected error without WithMeta")
	}

	mctx := WithMeta(ctx, Meta{Owner: owner, RunnerKind: "worker", RunnerRef: `{"intent_id":1}`})
	if err := cpStore.Set(mctx, "cp-1", []byte("state-bytes")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, ok, err := cpStore.Get(ctx, "cp-1")
	if err != nil || !ok || string(got) != "state-bytes" {
		t.Fatalf("Get=(%q,%v,%v)", got, ok, err)
	}
	if err := cpStore.Delete(ctx, "cp-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := cpStore.Get(ctx, "cp-1"); err != nil || ok {
		t.Fatalf("expected deleted checkpoint, got ok=%v err=%v", ok, err)
	}

	sessStore := NewSessionStore(pg)
	msgs := []*schema.Message{
		schema.UserMessage("inspect"),
		{Role: schema.Assistant, Content: "found", ReasoningContent: "thought"},
	}
	if err := sessStore.Save(ctx, "exp1-worker-i1", owner, msgs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := sessStore.Load(ctx, "exp1-worker-i1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded) != 2 || loaded[1].Content != "found" || loaded[1].ReasoningContent != "thought" {
		t.Fatalf("loaded=%+v", loaded)
	}
}

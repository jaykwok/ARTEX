package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	"github.com/cloudwego/eino/schema"
)

func isolationFixture(t *testing.T) (*Server, *Task) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ARTEX_DB_PATH", filepath.Join(dir, "isolated.sqlite"))
	m, err := NewManager(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := &Server{m: m, engine: NewEngine(m), ctx: ctx}
	task, err := m.CreateTask("Review saved notes", "Read existing notes", nil, 0, 0)
	t.Cleanup(func() {
		cancel()
		if task != nil {
			wait, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			if err := s.waitTaskQuiescent(wait, task.ID); err != nil {
				t.Error(err)
			}
		}
		m.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, task
}

func TestIntentPauseSteerAndConversationIsolation(t *testing.T) {
	s, task := isolationFixture(t)
	deadline, stop := context.WithTimeout(s.ctx, 10*time.Second)
	defer stop()
	store := checkpoint.NewSessionStore(s.m.pg)
	tid, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	add := func(label string) int64 {
		t.Helper()
		id, err := task.Store.AddNode(db.KindIntent, map[string]any{"summary": "Read note " + label}, 1, "paused", "human", nil)
		if err != nil {
			t.Fatal(err)
		}
		err = store.Save(deadline, agent.WorkerSessionID(task.ExpID, id), db.EinoOwner{TaskID: tid, ExplorationID: task.ExpID}, []*schema.Message{
			schema.UserMessage("saved-note-" + label), schema.AssistantMessage("acknowledged "+label, nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b := add("A"), add("B")
	type call struct {
		ctx        context.Context
		transcript string
		finish     chan struct{}
	}
	calls := make(chan call, 4)
	p := retestProvider{complete: func(ctx context.Context, msgs []*schema.Message) (*schema.Message, error) {
		var history strings.Builder
		for _, m := range msgs {
			if m != nil && m.Role != schema.System {
				history.WriteString(m.Content)
				history.WriteByte('\n')
			}
		}
		c := call{ctx, history.String(), make(chan struct{})}
		select {
		case calls <- c:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case <-c.finish:
			return schema.AssistantMessage("Notes read.", nil), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	w := agent.NewWorker(p, s.m.dir, store, 10000, 4)
	w.SetNonStreaming(func() bool { return true })
	s.engine.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return nil, w })
	send := func(id int64, request string) call {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"message": request, "request_id": request})
		r := httptest.NewRequest("POST", "/", strings.NewReader(string(body)))
		r.SetPathValue("id", task.ID)
		r.SetPathValue("iid", fmt.Sprint(id))
		resp := httptest.NewRecorder()
		s.sendWorkerMessage(resp, r)
		if resp.Code != 200 {
			t.Fatalf("message %s: %d %s", request, resp.Code, resp.Body)
		}
		select {
		case c := <-calls:
			return c
		case <-deadline.Done():
			t.Fatal(deadline.Err())
			return call{}
		}
	}
	first, sibling := send(a, "read-A"), send(b, "read-B")
	if err := s.engine.SteerWork(a, "review only A"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.engine.drainSteer(b); ok {
		t.Fatal("B received A's correction")
	}
	if msg, ok := s.engine.drainSteer(a); !ok || msg != "review only A" {
		t.Fatal("A did not receive its correction")
	}
	result, err := s.applyIntentControl(deadline, task, a, "pause", "", "")
	if err != nil || result.State != "paused" {
		t.Fatalf("pause A: %+v, %v", result, err)
	}
	if first.ctx.Err() == nil || sibling.ctx.Err() != nil {
		t.Fatal("pause did not isolate A")
	}
	bNode, err := task.Store.GetNode(b)
	if err != nil || bNode == nil || bNode.State != "running" {
		t.Fatalf("B after pause: %+v, %v", bNode, err)
	}
	resumed := send(a, "follow-up-A")
	if !strings.Contains(resumed.transcript, "saved-note-A") || !strings.Contains(resumed.transcript, "follow-up-A") || strings.Contains(resumed.transcript, "saved-note-B") {
		t.Fatalf("unexpected conversation on resume: %s", resumed.transcript)
	}
	close(sibling.finish)
	close(resumed.finish)
	if err := s.waitTaskQuiescent(deadline, task.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{a, b} {
		n, err := task.Store.GetNode(id)
		if err != nil || n == nil || n.State != "done" {
			t.Fatalf("final intent %d: %+v, %v", id, n, err)
		}
	}
}

func TestLateApprovalCannotReviveIntent(t *testing.T) {
	s, task := isolationFixture(t)
	for _, state := range []string{"paused", "open", "done", "deleted"} {
		id, err := task.Store.AddNode(db.KindIntent, map[string]any{"summary": "saved note"}, 1, state, "human", nil)
		if err != nil {
			t.Fatal(err)
		}
		err = s.engine.resumeInterruptedIntent(s.ctx, task, id, "stale", nil)
		if !errors.Is(err, db.ErrIntentStateConflict) {
			t.Fatalf("%s: %v", state, err)
		}
		n, err := task.Store.GetNode(id)
		if err != nil || n == nil || n.State != state {
			t.Fatalf("stale approval changed %s: %+v, %v", state, n, err)
		}
	}
}

func TestPauseWhileAwaitingApprovalIsScopedAndAtomic(t *testing.T) {
	s, task := isolationFixture(t)
	pg := s.m.pg
	id, _ := strconv.ParseInt(task.ID, 10, 64)
	owner := db.EinoOwner{TaskID: id, ExplorationID: task.ExpID}
	type parked struct {
		intent, pending     int64
		checkpoint, session string
	}
	park := func() parked {
		t.Helper()
		iid, err := task.Store.AddNode(db.KindIntent, map[string]any{"summary": "Review a saved note"}, 1, "running", "human", nil)
		if err != nil {
			t.Fatal(err)
		}
		ref := agent.WorkerSessionID(task.ExpID, iid)
		cp := "worker:" + ref
		if err := pg.SaveEinoSession(s.ctx, ref, owner, []byte("[]")); err != nil {
			t.Fatal(err)
		}
		if err := pg.SaveEinoCheckpoint(s.ctx, cp, owner, "worker", ref, []byte("fixture")); err != nil {
			t.Fatal(err)
		}
		p, err := pg.CreateInterceptPending(0, 0, task.ID, "worker", "read_note", nil, "test")
		if err != nil {
			t.Fatal(err)
		}
		if err := pg.AttachInterceptCheckpoint(p, cp, "interrupt", "worker", ref, "deny", nil); err != nil {
			t.Fatal(err)
		}
		return parked{iid, p, cp, ref}
	}
	check := func(p parked, state, status string, checkpointPresent bool) {
		t.Helper()
		n, err := task.Store.GetNode(p.intent)
		if err != nil || n == nil || n.State != state {
			t.Fatalf("intent %d: %+v, %v", p.intent, n, err)
		}
		meta, err := pg.GetInterceptCheckpointMeta(p.pending)
		if err != nil || meta == nil || meta.Status != status {
			t.Fatalf("approval %d: %+v, %v", p.pending, meta, err)
		}
		if _, found, err := pg.LoadEinoCheckpoint(s.ctx, p.checkpoint); err != nil || found != checkpointPresent {
			t.Fatalf("checkpoint %s present=%v, %v", p.checkpoint, found, err)
		}
		if _, found, err := pg.LoadEinoSession(s.ctx, p.session); err != nil || !found {
			t.Fatalf("lost session %s: %v", p.session, err)
		}
	}
	a, b := park(), park()
	if _, err := pg.Exec(`CREATE TRIGGER fixture_checkpoint_delete BEFORE DELETE ON eino_checkpoints BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.applyIntentControl(s.ctx, task, a.intent, "pause", "", ""); err == nil {
		t.Fatal("expected rollback")
	}
	check(a, "running", "pending", true)
	if _, err := pg.Exec(`DROP TRIGGER fixture_checkpoint_delete`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.applyIntentControl(s.ctx, task, a.intent, "pause", "", ""); err != nil {
		t.Fatal(err)
	}
	check(a, "paused", "denied", false)
	check(b, "running", "pending", true)
	if claimed, err := pg.ClaimInterceptDecision(a.pending, "allowed"); err != nil || claimed {
		t.Fatal("stale approval won", err)
	}
	c := park()
	if _, err := s.applyIntentControl(s.ctx, task, c.intent, "cancel", "withdraw note review", "soft"); err != nil {
		t.Fatal(err)
	}
	check(c, "deleted", "denied", false)
	check(b, "running", "pending", true)
	if err := s.m.ApplyTaskPause(task.ID); err != nil {
		t.Fatal(err)
	}
	check(b, "paused", "denied", false)
	if claimed, err := pg.ClaimInterceptDecision(b.pending, "timeout"); err != nil || claimed {
		t.Fatal("timeout won after pause", err)
	}
}

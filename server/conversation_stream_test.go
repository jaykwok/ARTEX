package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/intercept"
	"github.com/jaykwok/artex/internal/einoruntime/trace"
)

func TestConversationStreamReplayLiveAndStatus(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	e := NewEngine(m)
	s := &Server{
		m:        m,
		engine:   e,
		ctx:      context.Background(),
		chatBusy: map[string]bool{},
	}

	c, err := m.pg.CreateConversation("mainagent", "SSE test", nil)
	if err != nil {
		t.Fatal(err)
	}
	firstID, err := m.pg.AppendConvActivity(c.ID, db.Activity{
		Worker:  "mainagent",
		Kind:    "user",
		Summary: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/conversations/{id}/stream", s.pgStreamConversationMessages)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/conversations/%d/stream?since=0", ts.URL, c.ID), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type=%q, want text/event-stream", ct)
	}

	type sseFrame struct {
		event string
		id    string
		data  string
	}
	frames := make(chan sseFrame, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		var cur sseFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur.data != "" {
					frames <- cur
				}
				cur = sseFrame{}
			case strings.HasPrefix(line, "event: "):
				cur.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				cur.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				cur.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	nextFrame := func() sseFrame {
		t.Helper()
		select {
		case f := <-frames:
			return f
		case <-ctx.Done():
			t.Fatal("timed out waiting for SSE frame")
			return sseFrame{}
		}
	}

	// 1) Backlog replay of first message.
	f1 := nextFrame()
	if f1.id != fmt.Sprintf("%d", firstID) || !strings.Contains(f1.data, `"summary":"hello"`) {
		t.Fatalf("unexpected backlog frame: %+v", f1)
	}

	// 2) Initial status snapshot (running: false).
	f2 := nextFrame()
	if f2.event != "status" || f2.data != `{"running":false}` {
		t.Fatalf("unexpected initial status frame: %+v", f2)
	}

	// 3) Live status transition + transient delta + persisted activity push + completion status.
	s.publishConvStatus(c.ID, true)
	f3 := nextFrame()
	if f3.event != "status" || f3.data != `{"running":true}` {
		t.Fatalf("unexpected running=true frame: %+v", f3)
	}

	s.publishConvDelta(c.ID, "mainagent", "text", "wor")
	fd := nextFrame()
	if fd.event != "delta" || fd.id != "" {
		t.Fatalf("unexpected delta frame metadata: %+v", fd)
	}
	var deltaDTO StreamDeltaPayload
	if err := json.Unmarshal([]byte(fd.data), &deltaDTO); err != nil {
		t.Fatalf("unmarshal delta frame: %v (%s)", err, fd.data)
	}
	if deltaDTO.Worker != "mainagent" || deltaDTO.Kind != "text" || deltaDTO.Delta != "wor" {
		t.Fatalf("unexpected delta payload: %+v", deltaDTO)
	}

	secondID, err := s.appendConvActivity(c.ID, db.Activity{
		Worker:  "mainagent",
		Kind:    "text",
		Summary: "world",
	})
	if err != nil {
		t.Fatal(err)
	}
	f4 := nextFrame()
	var dto struct {
		Seq     int64  `json:"seq"`
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(f4.data), &dto); err != nil {
		t.Fatalf("unmarshal live frame: %v (%s)", err, f4.data)
	}
	if dto.Seq != secondID || dto.Summary != "world" {
		t.Fatalf("unexpected live step: %+v", dto)
	}

	// Verify transient delta did NOT pollute SQLite conversation_activities.
	rows, _, err := m.pg.ConvActivityList(c.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected exactly 2 persisted rows (user + text), got %d", len(rows))
	}

	s.publishConvStatus(c.ID, false)
	f5 := nextFrame()
	if f5.event != "status" || f5.data != `{"running":false}` {
		t.Fatalf("unexpected running=false frame: %+v", f5)
	}
}

func TestBroadcasterPublishDeltaProtectsPersistedEvents(t *testing.T) {
	b := NewBroadcaster()
	ch, unsub := b.Subscribe("t1")
	defer unsub()

	// Fill half the channel with persisted events.
	for i := 1; i <= 128; i++ {
		b.Publish("t1", db.Activity{ID: int64(i), Kind: "text", Summary: "persisted"})
	}
	// Transient delta must be skipped once buffer hits 50% capacity.
	b.PublishDelta("t1", StreamDeltaPayload{Kind: "text", Delta: "drop-me"})
	// Persisted event must still be accepted cleanly.
	b.Publish("t1", db.Activity{ID: 129, Kind: "result", Summary: "final"})

	if got := len(ch); got != 129 {
		t.Fatalf("channel len = %d, want 129 (transient dropped, persisted kept)", got)
	}
}

func TestBroadcasterEvictsSlowSubscriberOnPersistedOverflow(t *testing.T) {
	b := NewBroadcaster()
	ch, unsub := b.Subscribe("t1")
	defer unsub()

	// Fill the entire 256-slot buffer with persisted activities.
	for i := 1; i <= 256; i++ {
		b.Publish("t1", db.Activity{ID: int64(i), Kind: "text", Summary: "persisted"})
	}
	// Publishing #257 must evict & close the slow subscriber rather than
	// silently skipping #257 and later delivering #258 with a gap.
	b.Publish("t1", db.Activity{ID: 257, Kind: "result", Summary: "overflow"})
	// A subsequent publish after draining must NOT reach the evicted subscriber.
	count := 0
	for range ch {
		count++
	}
	if count != 256 {
		t.Fatalf("drained %d events before close, want 256", count)
	}
	// Unsubscribing an already-evicted subscriber must be idempotent (no double-close panic).
	unsub()
}

func TestSSEDisconnectsOnPasswordChangeAndOfflineReset(t *testing.T) {
	t.Setenv("ARTEX_DB_PATH", filepath.Join(t.TempDir(), "auth-sse.db"))
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	s := &Server{
		m:                    m,
		engine:               NewEngine(m),
		ctx:                  context.Background(),
		jwtKey:               []byte("0123456789abcdef0123456789abcdef"),
		chatBusy:             map[string]bool{},
		sseAuthCheckInterval: 25 * time.Millisecond,
	}

	// Initialize password and mint a valid JWT.
	initReq := httptest.NewRequest(http.MethodPost, "/api/auth/init", strings.NewReader(`{"password":"oldpassword123"}`))
	initRec := httptest.NewRecorder()
	s.authInit(initRec, initReq)
	if initRec.Code != 200 {
		t.Fatalf("authInit status=%d body=%s", initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil || initResp.Token == "" {
		t.Fatalf("bad authInit body: %s", initRec.Body.String())
	}

	c, err := m.pg.CreateConversation("mainagent", "revocation test", nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	openSSE := func(tok string) (*http.Response, chan struct{}) {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/conversations/%d/stream?since=0", ts.URL, c.ID), nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("open SSE: %v", err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("SSE status=%d, want 200", resp.StatusCode)
		}
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			defer resp.Body.Close()
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
			}
		}()
		return resp, closed
	}

	// 1) In-process password change must terminate an existing live SSE stream immediately.
	_, closed1 := openSSE(initResp.Token)
	chgReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/change-password",
		strings.NewReader(`{"old_password":"oldpassword123","new_password":"newpassword456"}`))
	chgReq.Header.Set("Authorization", "Bearer "+initResp.Token)
	chgResp, err := http.DefaultClient.Do(chgReq)
	if err != nil || chgResp.StatusCode != 200 {
		t.Fatalf("change-password err=%v status=%v", err, chgResp)
	}
	chgResp.Body.Close()
	select {
	case <-closed1:
	case <-time.After(2 * time.Second):
		t.Fatal("existing SSE connection stayed open after in-process password change")
	}

	// 2) Login with new password, open a fresh SSE, then simulate out-of-process reset in SQLite.
	loginReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login",
		strings.NewReader(`{"username":"ARTEX","password":"newpassword456"}`))
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil || loginResp.StatusCode != 200 {
		t.Fatalf("login err=%v status=%v", err, loginResp)
	}
	var loginBody struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginBody)
	loginResp.Body.Close()

	_, closed2 := openSSE(loginBody.Token)
	if err := m.pg.SetSetting(authPassKey, "$2a$10$outofprocessresethashplaceholder000000000000000000000"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed2:
	case <-time.After(2 * time.Second):
		t.Fatal("existing SSE connection stayed open after out-of-process password reset")
	}
}

func TestCompareAndSetSettingPreventsConcurrentPasswordOverwrite(t *testing.T) {
	t.Setenv("ARTEX_DB_PATH", filepath.Join(t.TempDir(), "auth-cas.db"))
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	if err := m.pg.SetSetting(authPassKey, "hash-v1"); err != nil {
		t.Fatal(err)
	}
	// Simulate concurrent offline reset to hash-v2 before CAS runs with stale hash-v1.
	if err := m.pg.SetSetting(authPassKey, "hash-v2"); err != nil {
		t.Fatal(err)
	}
	updated, err := m.pg.CompareAndSetSetting(authPassKey, "hash-v1", "hash-stale-overwrite")
	if err != nil {
		t.Fatal(err)
	}
	if updated {
		t.Fatal("CompareAndSetSetting succeeded with stale expected value")
	}
	got, _, err := m.pg.GetSetting(authPassKey)
	if err != nil || got != "hash-v2" {
		t.Fatalf("password hash = %q err=%v, want hash-v2", got, err)
	}
}

func TestGetTracesEndpoint(t *testing.T) {
	trace.Default().Record(trace.Span{
		TraceID:   "tr_http_test",
		SpanID:    "sp_http_1",
		TaskID:    "999",
		SessionID: "conv-999",
		Component: "Agent",
		Name:      "test-agent",
		Status:    "ok",
	})
	s := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/api/traces?trace_id=tr_http_test&task=999", nil)
	rec := httptest.NewRecorder()
	s.getTraces(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200", rec.Code)
	}
	var body struct {
		Traces []trace.Span `json:"traces"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode traces response: %v", err)
	}
	if len(body.Traces) != 1 || body.Traces[0].SpanID != "sp_http_1" {
		t.Fatalf("unexpected traces payload: %+v", body.Traces)
	}
}

func TestStandaloneConversationApprovalCardPublishesOverSSE(t *testing.T) {
	t.Setenv("ARTEX_DB_PATH", filepath.Join(t.TempDir(), "conv-approval-sse.db"))
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	s := &Server{
		m:        m,
		engine:   NewEngine(m),
		ctx:      context.Background(),
		chatBusy: map[string]bool{},
	}
	c, err := m.pg.CreateConversation("pentest", "approval sse test", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Subscribe to the conversation SSE stream BEFORE the approval request happens.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", fmt.Sprint(c.ID))
		s.pgStreamConversationMessages(w, r)
	}))
	t.Cleanup(ts.Close)

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"?since=0", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open conv SSE: %v", err)
	}
	defer resp.Body.Close()

	events := make(chan ActivityDTO, 8)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var dto ActivityDTO
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &dto) == nil && dto.Kind != "" {
				events <- dto
			}
		}
	}()

	// Wait briefly until the subscriber is registered, then trigger CreatePending
	// through the same WithConvID + WithTaskContext(emit) wiring used by conversations.go.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s.engine.bc.SubscriberCount(s.convStreamKey(c.ID)) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	emit := func(rec db.Activity) {
		if rec.Worker == "" {
			rec.Worker = c.AgentKey
		}
		if _, err := s.appendConvActivity(c.ID, rec); err != nil {
			t.Errorf("appendConvActivity: %v", err)
		}
	}
	ctx := intercept.WithConvID(context.Background(), c.ID)
	ctx = intercept.WithTaskContext(ctx, "", c.AgentKey, emit)
	ic := intercept.New(m.pg)
	pendingID, err := ic.CreatePending(ctx, c.ID, intercept.Decision{Action: "ask", Message: "need approval"}, "Bash", []byte(`{"command":"id"}`))
	if err != nil {
		t.Fatalf("CreatePending: %v", err)
	}

	select {
	case dto := <-events:
		if dto.Kind != "intercept_request" || dto.Tool != "Bash" || dto.Worker != "pentest" {
			t.Fatalf("unexpected approval SSE event: %+v", dto)
		}
		var meta map[string]any
		if err := json.Unmarshal(dto.Metadata, &meta); err != nil || int64(meta["intercept_id"].(float64)) != pendingID {
			t.Fatalf("missing structured intercept_id=%d in metadata=%s", pendingID, string(dto.Metadata))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live intercept_request approval card over SSE")
	}
}

func TestSSEDisconnectsWhenAuthDataSourceUnavailable(t *testing.T) {
	t.Setenv("ARTEX_DB_PATH", filepath.Join(t.TempDir(), "sse-auth-db-fail.db"))
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	s := &Server{
		m:                    m,
		engine:               NewEngine(m),
		ctx:                  context.Background(),
		jwtKey:               []byte("0123456789abcdef0123456789abcdef"),
		chatBusy:             map[string]bool{},
		sseAuthCheckInterval: 25 * time.Millisecond,
	}
	initRec := httptest.NewRecorder()
	s.authInit(initRec, httptest.NewRequest(http.MethodPost, "/api/auth/init", strings.NewReader(`{"password":"validpassword123"}`)))
	if initRec.Code != 200 {
		t.Fatalf("authInit status=%d body=%s", initRec.Code, initRec.Body.String())
	}
	var initBody struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(initRec.Body.Bytes(), &initBody)

	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/logs/stream?since=0", nil)
	req.Header.Set("Authorization", "Bearer "+initBody.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("open logs SSE err=%v resp=%v", err, resp)
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
		}
	}()

	// Close the auth DB pool to simulate an unreadable authorization database.
	if err := m.pg.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("live logs SSE stream remained open after auth DB became unavailable")
	}
}

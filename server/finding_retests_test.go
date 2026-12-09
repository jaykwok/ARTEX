package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/guard"
	"github.com/jaykwok/artex/intercept"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

type retestProvider struct {
	complete func(context.Context, []*schema.Message) (*schema.Message, error)
}

func (p retestProvider) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return p, nil
}
func (p retestProvider) Generate(ctx context.Context, msgs []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	return p.complete(ctx, msgs)
}
func (p retestProvider) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("test expects non-streaming")
}

func newRetestServer(t *testing.T) (*Server, int64) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatal("SQLite test database unavailable")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	td := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{ctx: ctx, m: &Manager{pg: pg, dir: td, tasks: map[string]*Task{}},
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	if err := s.seedFindingRetester(); err != nil {
		t.Fatal(err)
	}
	fid, err := pg.AddFinding(0, 0, "retest-server", "复测测试", "high", "summary", "original proof", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.agentHooks = &agent.RuntimeHooks{
		ToolAugment: func(context.Context, string) ([]einotool.BaseTool, agent.DeferredInfo, func()) {
			return s.findingRetestTools(), agent.DeferredInfo{}, func() {}
		},
		AgentPolicy: func(string) agent.AgentPolicy {
			return agent.AgentPolicy{Prompt: agent.RetesterDefaultPrompt}
		},
	}
	t.Cleanup(func() {
		cancel()
		waitRetestIdle(t, s)
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN (SELECT conversation_id FROM finding_retests WHERE finding_id=$1)`, fid)
		_, _ = pg.DeleteFinding(fid)
		pg.Close()
	})
	return s, fid
}

func setRetestProvider(s *Server, p retestProvider) {
	s.chatAgent = agent.NewChatAgent(p, s.m.dir, nil, 10000)
	s.chatAgent.SetHooks(s.agentHooks)
	s.chatAgent.SetNonStreaming(func() bool { return true })
}

func retestRequest(handler http.HandlerFunc, method string, id int64, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/", strings.NewReader(body))
	r.SetPathValue("id", strconv.FormatInt(id, 10))
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

func waitRetestIdle(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.chatMu.Lock()
		n := len(s.chatBusy)
		s.chatMu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("conversation did not become idle")
}

func TestRetestActiveStatusLifecycle(t *testing.T) {
	s, fid := newRetestServer(t)
	check := func(want string, conversationID int64) {
		t.Helper()
		w := retestRequest(s.listActiveFindingRetests, http.MethodGet, 0, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var body struct {
			Retests []db.ActiveFindingRetest `json:"retests"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		var matches []db.ActiveFindingRetest
		for _, item := range body.Retests {
			if item.FindingID == fid {
				matches = append(matches, item)
			}
		}
		if want == "" {
			if len(matches) != 0 {
				t.Fatalf("terminal retest still active: %+v", matches)
			}
		} else if len(matches) != 1 || matches[0].Status != want || matches[0].ConversationID != conversationID {
			t.Fatalf("active=%+v want status=%s conversation=%d", matches, want, conversationID)
		}
		for _, field := range []string{`"snapshot"`, `"evidence"`, `"notes"`, `"summary"`} {
			if strings.Contains(w.Body.String(), field) {
				t.Fatalf("status response leaks %s", field)
			}
		}
	}
	check("", 0)
	for _, terminal := range []string{"completed", "failed", "stopped"} {
		r, c, _, err := s.m.pg.CreateFindingRetest(t.Context(), fid, "private notes")
		if err != nil {
			t.Fatal(err)
		}
		check("pending", c.ID)
		if _, err := s.m.pg.StartFindingRetest(t.Context(), r.ID); err != nil {
			t.Fatal(err)
		}
		check("running", c.ID)
		if terminal == "completed" {
			if err := s.m.pg.RecordFindingRetestResult(t.Context(), c.ID, "fixed", "summary", "proof"); err != nil {
				t.Fatal(err)
			}
			check("running", c.ID) // A staged verdict is still running until the turn ends.
		}
		if err := s.m.pg.FinishFindingRetest(r.ID, terminal, ""); err != nil {
			t.Fatal(err)
		}
		check("", 0)
	}
}

func TestRetestHTTPThroughConversationAndTools(t *testing.T) {
	s, fid := newRetestServer(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	setRetestProvider(s, retestProvider{complete: func(ctx context.Context, msgs []*schema.Message) (*schema.Message, error) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		name, input := "get_finding_retest_context", `{}`
		if n == 2 {
			serialized, _ := json.Marshal(msgs)
			if !bytes.Contains(serialized, []byte("original proof")) {
				t.Error("agent did not receive source evidence")
			}
			name, input = "record_finding_retest_result", `{"verdict":"inconclusive","summary":"缺少测试登录态","evidence":"已检查原证据；当前缺少有效登录态，无法确认修复状态。"}`
		}
		if n > 2 {
			return schema.AssistantMessage("复测结论已保存", nil), nil
		}
		return &schema.Message{
			Role: schema.Assistant,
			ToolCalls: []schema.ToolCall{{
				ID:       strconv.Itoa(int(n)),
				Function: schema.FunctionCall{Name: name, Arguments: input},
			}},
		}, nil
	}})
	w := retestRequest(s.startFindingRetest, "POST", fid, `{"notes":"仅验证原接口"}`)
	if w.Code != 202 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("provider not called")
	}
	dup := retestRequest(s.startFindingRetest, "POST", fid, `{}`)
	if dup.Code != 200 || !strings.Contains(dup.Body.String(), `"created":false`) {
		t.Fatalf("duplicate %d %s", dup.Code, dup.Body)
	}
	close(release)
	waitRetestIdle(t, s)
	rows, err := s.m.pg.ListFindingRetests(fid)
	if err != nil || len(rows) != 1 || rows[0].Status != "completed" || rows[0].Verdict != "inconclusive" {
		t.Fatalf("history=%+v err=%v", rows, err)
	}
	if calls.Load() != 3 {
		t.Fatal("unexpected LLM calls", calls.Load())
	}
	f, _ := s.m.pg.GetFinding(fid)
	if f.Status != db.FindingPending || f.Evidence != "original proof" {
		t.Fatal("source modified")
	}
	listing := retestRequest(s.listFindingRetests, "GET", fid, "")
	if listing.Code != 200 || strings.Contains(listing.Body.String(), `"snapshot"`) {
		t.Fatalf("history %d %s", listing.Code, listing.Body)
	}
	res, err := s.findingRetestTools()[1].(einotool.InvokableTool).InvokableRun(intercept.WithConvID(t.Context(), *rows[0].ConversationID), `{"verdict":"fixed","summary":"bad overwrite","evidence":"bad"}`)
	if err != nil || !strings.HasPrefix(res, "Error:") {
		t.Fatal("sealed result accepted", res, err)
	}
}

func TestRetestStopsFailuresAndNoVerdict(t *testing.T) {
	for _, mode := range []string{"stop", "failure", "no_verdict"} {
		t.Run(mode, func(t *testing.T) {
			s, fid := newRetestServer(t)
			setRetestProvider(s, retestProvider{complete: func(ctx context.Context, _ []*schema.Message) (*schema.Message, error) {
				if mode == "stop" {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				if mode == "failure" {
					return nil, errors.New("test model failed")
				}
				return schema.AssistantMessage("未保存结论", nil), nil
			}})
			w := retestRequest(s.startFindingRetest, "POST", fid, `{}`)
			if w.Code != 202 {
				t.Fatalf("create %d %s", w.Code, w.Body)
			}
			if mode == "stop" {
				var body struct {
					Retest db.FindingRetest `json:"retest"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &body)
				stop := retestRequest(s.pgStopConversation, "POST", *body.Retest.ConversationID, `{}`)
				if stop.Code != 200 || !strings.Contains(stop.Body.String(), "stopping") {
					t.Fatalf("immediate stop: %d %s", stop.Code, stop.Body)
				}
			}
			waitRetestIdle(t, s)
			rows, _ := s.m.pg.ListFindingRetests(fid)
			want := "failed"
			if mode == "stop" {
				want = "stopped"
			}
			if len(rows) != 1 || rows[0].Status != want || rows[0].Error == "" {
				t.Fatalf("expected %s: %+v", want, rows)
			}
		})
	}
}

func TestRetestFixedUpdatesFindingThroughConversation(t *testing.T) {
	s, fid := newRetestServer(t)
	var calls atomic.Int32
	setRetestProvider(s, retestProvider{complete: func(context.Context, []*schema.Message) (*schema.Message, error) {
		if calls.Add(1) == 1 {
			return &schema.Message{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					ID:       "fixed-result",
					Function: schema.FunctionCall{Name: "record_finding_retest_result", Arguments: `{"verdict":"fixed","summary":"修复生效","evidence":"原触发条件失效，正常对照仍可用。"}`},
				}},
			}, nil
		}
		return schema.AssistantMessage("结论已保存", nil), nil
	}})
	w := retestRequest(s.startFindingRetest, "POST", fid, `{}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	waitRetestIdle(t, s)
	f, err := s.m.pg.GetFinding(fid)
	if err != nil || f.Status != db.FindingFixed || f.Evidence != "original proof" {
		t.Fatalf("fixed finding=%+v err=%v", f, err)
	}
	// The new manual status is also accepted by the existing update API.
	w = retestRequest(s.patchFinding, "PATCH", fid, `{"status":"fixed"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"fixed"`) {
		t.Fatalf("manual fixed: %d %s", w.Code, w.Body)
	}
}

func TestRetestValidationSeedingAndScope(t *testing.T) {
	s, fid := newRetestServer(t)
	for _, tc := range []struct {
		id   int64
		body string
		code int
	}{{0, `{}`, 400}, {fid, `{`, 400}, {fid, `{"notes":"` + strings.Repeat("文", 4001) + `"}`, 400}, {999999999, `{}`, 404}, {fid, `{}`, 503}} {
		w := retestRequest(s.startFindingRetest, "POST", tc.id, tc.body)
		if w.Code != tc.code {
			t.Fatalf("code=%d want=%d %s", w.Code, tc.code, w.Body)
		}
	}
	rows, _ := s.m.pg.ListFindingRetests(fid)
	if len(rows) != 0 {
		t.Fatal("invalid request created state")
	}
	for _, tool := range s.findingRetestTools() {
		res, err := tool.(einotool.InvokableTool).InvokableRun(t.Context(), `{"verdict":"fixed","summary":"x","evidence":"y"}`)
		if err != nil || !strings.HasPrefix(res, "Error:") {
			t.Fatal("unassociated conversation accepted", einotools.ToolName(tool), res, err)
		}
	}
	a, _ := s.m.pg.GetAgentByKey(db.FindingRetestAgentKey)
	if a == nil || a.Builtin {
		t.Fatal("missing editable retester")
	}
	var triggers int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM agent_triggers WHERE agent_key=$1`, db.FindingRetestAgentKey).Scan(&triggers); err != nil || triggers != 0 {
		t.Fatal("unexpected automatic trigger", triggers, err)
	}
	if _, err := s.m.pg.SavePrompt(a.ID, "customized retest prompt", "test", "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.seedFindingRetester(); err != nil {
		t.Fatal(err)
	}
	var prompt string
	if err := s.m.pg.QueryRow(`SELECT p.template_text FROM agent_prompts p JOIN agents a ON a.current_prompt_id=p.id WHERE a.key=$1`, a.Key).Scan(&prompt); err != nil || prompt != "customized retest prompt" {
		t.Fatal("seed overwrote prompt", prompt, err)
	}
	_, _ = s.m.pg.SavePrompt(a.ID, agent.RetesterDefaultPrompt, "restore", "test")
}

func TestRetestApprovalResumeSealsRunningRetest(t *testing.T) {
	s, fid := newRetestServer(t)
	ic := intercept.New(s.m.pg)
	oldTools, _ := ic.GetEnabledTools()
	if err := ic.SetEnabledTools([]string{"record_finding_retest_result"}); err != nil {
		t.Fatal(err)
	}
	rule, err := s.m.pg.CreateInterceptRule("retest-ask-fixture", "tool_name", "string", "record_finding_retest_result", "ask", "confirm retest verdict", 1, true, false, 0, "deny")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM intercept_rules WHERE id=$1`, rule.ID)
		_ = ic.SetEnabledTools(oldTools)
	})

	var calls atomic.Int32
	p := retestProvider{complete: func(context.Context, []*schema.Message) (*schema.Message, error) {
		if calls.Add(1) == 1 {
			return &schema.Message{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					ID:       "retest-approve-call",
					Function: schema.FunctionCall{Name: "record_finding_retest_result", Arguments: `{"verdict":"fixed","summary":"审批后确认修复","evidence":"复测对照组有效"}`},
				}},
			}, nil
		}
		return schema.AssistantMessage("复测审批后完成", nil), nil
	}}
	s.chatAgent = agent.NewChatAgent(p, s.m.dir, checkpoint.NewSessionStore(s.m.pg), 10000)
	s.chatAgent.SetHooks(s.agentHooks)
	s.chatAgent.SetNonStreaming(func() bool { return true })
	s.chatAgent.SetCheckPointStore(checkpoint.NewSQLiteCheckPointStore(s.m.pg))
	s.chatAgent.SetGuard(guard.NewWithInterceptor(ic))

	w := retestRequest(s.startFindingRetest, http.MethodPost, fid, `{}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("startFindingRetest: %d %s", w.Code, w.Body)
	}
	waitRetestIdle(t, s)

	// The retest must remain active ("running") while parked on approval.
	rows, err := s.m.pg.ListFindingRetests(fid)
	if err != nil || len(rows) != 1 || rows[0].Status != "running" {
		t.Fatalf("expected running parked retest, got %+v err=%v", rows, err)
	}
	convID := rows[0].ConversationID
	var pendingID int64
	if err := s.m.pg.QueryRow(`SELECT id FROM intercept_pending WHERE conversation_id=$1 AND status='pending'`, convID).Scan(&pendingID); err != nil {
		t.Fatalf("expected pending approval for conv %d: %v", convID, err)
	}
	meta, err := s.m.pg.GetInterceptCheckpointMeta(pendingID)
	if err != nil || meta == nil || meta.CheckpointID == "" {
		t.Fatalf("checkpoint meta=%+v err=%v", meta, err)
	}
	claimed, err := s.m.pg.ClaimInterceptDecision(pendingID, "allowed")
	if err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}

	s.resumeInterceptCheckpoint(meta, true, "", "approved")
	waitRetestIdle(t, s)

	rows, err = s.m.pg.ListFindingRetests(fid)
	if err != nil || len(rows) != 1 || rows[0].Status != "completed" {
		t.Fatalf("expected completed retest after approval resume, got %+v err=%v", rows, err)
	}
	f, err := s.m.pg.GetFinding(fid)
	if err != nil || f.Status != db.FindingFixed {
		t.Fatalf("expected finding fixed after approval resume, got %+v err=%v", f, err)
	}
}

func TestStopConversationAndTaskChatRevokeParkedApprovals(t *testing.T) {
	s, fid := newRetestServer(t)
	ctx := context.Background()

	// 1. Parked finding retest conversation (no goroutine in chatCancel).
	rt, conv, _, err := s.m.pg.CreateFindingRetest(ctx, fid, "parked stop test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.pg.StartFindingRetest(ctx, rt.ID); err != nil {
		t.Fatal(err)
	}
	convRef := s.convBusyKey(conv.ID)
	convCP := "chat:" + convRef
	if err := s.m.pg.SaveEinoCheckpoint(ctx, convCP, db.EinoOwner{ConversationID: conv.ID}, "chat", conv.AgentKey+":"+convRef, []byte("ckpt")); err != nil {
		t.Fatal(err)
	}
	convPID, err := s.m.pg.CreateInterceptPending(0, conv.ID, "", conv.AgentKey, "Bash", []byte(`{}`), "ask")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.m.pg.AttachInterceptCheckpoint(convPID, convCP, "intr-stop-conv", "chat", convRef, "deny", nil); err != nil {
		t.Fatal(err)
	}

	w := retestRequest(s.pgStopConversation, http.MethodPost, conv.ID, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"stopping"`) {
		t.Fatalf("stop parked conv: %d %s", w.Code, w.Body)
	}
	if m, _ := s.m.pg.GetInterceptCheckpointMeta(convPID); m == nil || m.Status != "denied" {
		t.Fatalf("conv pending not denied: %+v", m)
	}
	if _, ok, _ := s.m.pg.LoadEinoCheckpoint(ctx, convCP); ok {
		t.Fatal("conv checkpoint survived stop")
	}
	if got, _ := s.m.pg.FindingRetestForConversation(ctx, conv.ID); got == nil || got.Status != "stopped" {
		t.Fatalf("parked retest not sealed as stopped: %+v", got)
	}
	w = retestRequest(s.pgStopConversation, http.MethodPost, conv.ID, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"idle"`) {
		t.Fatalf("second stop should be idle: %d %s", w.Code, w.Body)
	}

	// 2. Parked task mainagent turn (no goroutine in chatCancel).
	taskRow, err := s.m.pg.CreateTask("stop-main-parked", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskIDStr := strconv.FormatInt(taskRow.ID, 10)
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, taskRow.ID)
	})
	s.m.tasks[taskIDStr] = &Task{ID: taskIDStr}
	mainRef := "exp" + strconv.FormatInt(taskRow.ExplorationID, 10) + "-main"
	mainCP := "main:" + mainRef
	if err := s.m.pg.SaveEinoCheckpoint(ctx, mainCP, db.EinoOwner{TaskID: taskRow.ID, ExplorationID: taskRow.ExplorationID}, "mainagent", mainRef, []byte("mckpt")); err != nil {
		t.Fatal(err)
	}
	mainPID, err := s.m.pg.CreateInterceptPending(0, 0, taskIDStr, "mainagent", "Bash", []byte(`{}`), "ask")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.m.pg.AttachInterceptCheckpoint(mainPID, mainCP, "intr-stop-main", "mainagent", mainRef, "deny", nil); err != nil {
		t.Fatal(err)
	}

	w = retestRequest(s.stopChat, http.MethodPost, taskRow.ID, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"stopping"`) {
		t.Fatalf("stop parked task chat: %d %s", w.Code, w.Body)
	}
	if m, _ := s.m.pg.GetInterceptCheckpointMeta(mainPID); m == nil || m.Status != "denied" {
		t.Fatalf("mainagent pending not denied: %+v", m)
	}
	if _, ok, _ := s.m.pg.LoadEinoCheckpoint(ctx, mainCP); ok {
		t.Fatal("mainagent checkpoint survived stopChat")
	}
	w = retestRequest(s.stopChat, http.MethodPost, taskRow.ID, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"idle"`) {
		t.Fatalf("second stopChat should be idle: %d %s", w.Code, w.Body)
	}
}

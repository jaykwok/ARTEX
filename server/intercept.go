package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/guard"
	"github.com/jaykwok/artex/intercept"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
	"github.com/jaykwok/artex/internal/einoruntime/trace"
	"github.com/jaykwok/artex/llmrec"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// judgeWorkerLane is the usage-ledger "worker" label for intercept fallback-judge
// calls, so judge spend can be queried apart from the worker/planner/main lanes.
const judgeWorkerLane = "judge"

// chatGuard returns a guard wired with the manager's interceptor, used for chat
// conversations. Called once per applyLLM so a new LLM config always gets a fresh guard.
func (s *Server) chatGuard() *guard.Guard {
	return guard.NewWithInterceptor(s.m.interceptor)
}

// wireInterceptReviewer installs the LLM fallback judge into the interceptor. The
// judge runs only on tool calls that matched no rule (see intercept.Judge). It
// resolves the configured judge profile (0 → active/default), builds a provider,
// runs a one-shot JSON classification with an explanation for every verdict.
func (s *Server) wireInterceptReviewer() {
	s.m.interceptor.SetReviewer(func(ctx context.Context, profileID int64, prompt string, input intercept.ReviewInput) (intercept.Decision, error) {
		if profileID == 0 {
			if p, err := s.m.pg.ActiveProfile(); err == nil && p != nil {
				profileID = p.ID
			}
		}
		if profileID == 0 {
			return intercept.Decision{}, fmt.Errorf("未配置可用的裁判模型")
		}
		prov, _, ok := s.providerForProfile(profileID)
		if !ok {
			return intercept.Decision{ProfileID: profileID}, fmt.Errorf("裁判模型 profile %d 不可用", profileID)
		}
		// Tag this call's usage as the "judge" lane so the config page can report
		// how much the fallback approval has spent, separate from model profiles.
		ctx = llmrec.WithWorker(ctx, judgeWorkerLane)
		text, err := reviewCompletion(ctx, prov, prompt, input)
		if err != nil {
			return intercept.Decision{ProfileID: profileID}, err
		}
		v := intercept.ParseVerdict(text)
		if v.Action == "" {
			return intercept.Decision{ProfileID: profileID}, fmt.Errorf("模型裁决格式无效，必须包含裁决、实际操作、成功后的后果和命中规则")
		}
		return intercept.Decision{Action: v.Action, Message: v.Reason, ProfileID: profileID, EditedArguments: v.EditedArguments, RuleCode: v.RuleCode}, nil
	})
}

func reviewCompletion(ctx context.Context, prov model.ToolCallingChatModel, prompt string, input intercept.ReviewInput) (string, error) {
	user, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	return streamCollectText(ctx, prov, prompt, string(user))
}

// streamCollectText runs a single completion (thinking off, low temperature,
// bounded output) and returns the concatenated text.
func streamCollectText(ctx context.Context, prov model.ToolCallingChatModel, system, user string) (string, error) {
	msgs := []*schema.Message{
		schema.SystemMessage(system),
		schema.UserMessage(user),
	}
	sr, err := prov.Stream(ctx, msgs,
		model.WithMaxTokens(1024),
		model.WithTemperature(0),
		einomodel.WithThinking("disabled"),
	)
	if err != nil {
		return "", err
	}
	defer sr.Close()
	var sb strings.Builder
	for {
		chunk, rErr := sr.Recv()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			return "", rErr
		}
		if chunk != nil && chunk.Content != "" {
			sb.WriteString(chunk.Content)
		}
	}
	return sb.String(), nil
}

// --- intercept rule CRUD ---

func (s *Server) interceptListRules(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	rules, err := pg.ListInterceptRules()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rules == nil {
		rules = []db.InterceptRule{}
	}
	writeJSON(w, 200, map[string]any{"rules": rules})
}

func (s *Server) interceptCreateRule(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req interceptRuleReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := validateInterceptRuleReq(req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	rule, err := pg.CreateInterceptRule(req.Name, req.MatchTarget, req.MatchType, req.Pattern, req.Action, req.Message, req.Priority, req.Enabled, req.TimeoutEnabled, req.TimeoutSeconds, req.TimeoutAction)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.interceptor.Invalidate()
	writeJSON(w, 200, rule)
}

func (s *Server) interceptUpdateRule(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad rule id")
		return
	}
	var req interceptRuleReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := validateInterceptRuleReq(req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	rule, err := pg.UpdateInterceptRule(id, req.Name, req.MatchTarget, req.MatchType, req.Pattern, req.Action, req.Message, req.Priority, req.Enabled, req.TimeoutEnabled, req.TimeoutSeconds, req.TimeoutAction)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.interceptor.Invalidate()
	writeJSON(w, 200, rule)
}

func (s *Server) interceptDeleteRule(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad rule id")
		return
	}
	if err := pg.DeleteInterceptRule(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.interceptor.Invalidate()
	writeJSON(w, 200, map[string]any{"deleted": id})
}

func (s *Server) interceptToggleRule(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad rule id")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := pg.ToggleInterceptRule(id, req.Enabled); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.m.interceptor.Invalidate()
	writeJSON(w, 200, map[string]any{"ok": true, "enabled": req.Enabled})
}

// --- pending (ask) ---

func (s *Server) interceptListPending(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	pending, err := pg.ListPendingIntercepts()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if pending == nil {
		pending = []db.InterceptPending{}
	}
	writeJSON(w, 200, map[string]any{"pending": pending})
}

func (s *Server) interceptGetOne(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad pending id")
		return
	}
	p, err := pg.GetInterceptPending(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if p == nil {
		writeErr(w, 404, "not found")
		return
	}
	writeJSON(w, 200, p)
}

func (s *Server) interceptListTaskItems(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	taskID := r.PathValue("taskID")
	if taskID == "" {
		writeErr(w, 400, "bad task id")
		return
	}
	q := r.URL.Query()
	filter, err := interceptFilterParams(q)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if q.Get("page") == "" && q.Get("size") == "" && filter == (db.InterceptApprovalFilter{}) {
		items, err := pg.ListTaskIntercepts(taskID)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if items == nil {
			items = []db.InterceptApprovalRow{}
		}
		writeJSON(w, 200, map[string]any{"items": items, "total": len(items)})
		return
	}
	page, size := interceptPageParams(q)
	items, total, err := pg.ListTaskInterceptsPage(taskID, page, size, filter)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if items == nil {
		items = []db.InterceptApprovalRow{}
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total, "page": page, "page_size": size})
}

func (s *Server) interceptHistory(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	filter, err := interceptFilterParams(q)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if q.Get("page") == "" && q.Get("size") == "" && filter == (db.InterceptApprovalFilter{}) {
		items, err := pg.ListAllIntercepts(200)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if items == nil {
			items = []db.InterceptApprovalRow{}
		}
		writeJSON(w, 200, map[string]any{"items": items, "total": len(items)})
		return
	}
	page, size := interceptPageParams(q)
	items, total, err := pg.ListAllInterceptsPage(page, size, filter)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if items == nil {
		items = []db.InterceptApprovalRow{}
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total, "page": page, "page_size": size})
}

func interceptFilterParams(q url.Values) (db.InterceptApprovalFilter, error) {
	filter := db.InterceptApprovalFilter{Status: q.Get("status"), DecisionSource: q.Get("decision_source")}
	switch filter.Status {
	case "", "pending", "allowed", "denied", "timeout":
	default:
		return filter, fmt.Errorf("status 必须是 pending、allowed、denied 或 timeout")
	}
	switch filter.DecisionSource {
	case "", "model", "rule", "unknown":
	default:
		return filter, fmt.Errorf("decision_source 必须是 model、rule 或 unknown")
	}
	return filter, nil
}

func interceptPageParams(q url.Values) (int, int) {
	page := atoiDefault(q.Get("page"), 1)
	size := atoiDefault(q.Get("size"), 20)
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	return page, size
}

func (s *Server) interceptDecide(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad pending id")
		return
	}
	var req struct {
		Decision    string `json:"decision"`     // "allowed" | "denied"
		EditedInput string `json:"edited_input"` // optional JSON override when allowed
		Reason      string `json:"reason"`       // optional human note
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.Decision != "allowed" && req.Decision != "denied" {
		writeErr(w, 400, "decision 必须是 allowed 或 denied")
		return
	}
	// Checkpoint-backed Eino interrupt approval: atomically claim via CAS and
	// resume the interrupted agent from SQLite checkpoint.
	if s.m != nil && s.m.pg != nil {
		if meta, err := s.m.pg.GetInterceptCheckpointMeta(id); err == nil && meta != nil && meta.CheckpointID != "" && meta.InterruptID != "" {
			if err := s.validateCheckpointApprovalTarget(meta); err != nil {
				writeErr(w, 409, err.Error())
				return
			}
			claimed, claimErr := s.m.pg.ClaimInterceptDecision(id, req.Decision)
			if claimErr != nil {
				writeErr(w, 500, claimErr.Error())
				return
			}
			if !claimed {
				writeErr(w, 409, intercept.ErrAlreadyDecided.Error())
				return
			}
			go s.resumeInterceptCheckpoint(meta, req.Decision == "allowed", req.EditedInput, req.Reason)
			writeJSON(w, 200, map[string]any{"ok": true})
			return
		}
	}
	if err := s.m.interceptor.Decide(id, req.Decision == "allowed"); err != nil {
		if errors.Is(err, intercept.ErrAlreadyDecided) {
			writeErr(w, 409, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// attachInterruptHandler installs the server's Eino checkpoint recorder onto ctx.
func (s *Server) attachInterruptHandler(ctx context.Context) context.Context {
	return agent.WithInterruptHandler(ctx, s.recordInterruptCheckpoints)
}

func parseCheckpointKindRef(cpID string) (kind, ref string) {
	prefix, rest, ok := strings.Cut(cpID, ":")
	if !ok {
		return "", cpID
	}
	switch prefix {
	case "worker":
		return "worker", rest
	case "main":
		return "mainagent", rest
	case "chat":
		return "chat", rest
	default:
		return prefix, rest
	}
}

func (s *Server) recordInterruptCheckpoints(cpID string, recs []runner.InterruptRecord) {
	if s == nil || s.m == nil || s.m.pg == nil || cpID == "" {
		return
	}
	kind, ref := parseCheckpointKindRef(cpID)
	for _, rec := range recs {
		if rec.Info == nil || rec.Info.PendingID <= 0 {
			continue
		}
		if err := s.m.pg.AttachInterceptCheckpoint(
			rec.Info.PendingID, cpID, rec.InterruptID, kind, ref,
			rec.Info.TimeoutAction, rec.Info.ExpiresAt,
		); err != nil {
			log.Printf("[intercept] attach checkpoint pending=%d cp=%s: %v", rec.Info.PendingID, cpID, err)
		}
	}
}

// runInterceptTimeoutSweeper polls expired checkpoint-backed pending approvals
// every 5 seconds and atomically claims & resumes them using their TimeoutAction.
func (s *Server) runInterceptTimeoutSweeper() {
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			expired, err := s.m.pg.ListExpiredPendingIntercepts(time.Now().UTC())
			if err != nil {
				log.Printf("[intercept] sweep expired: %v", err)
				continue
			}
			for i := range expired {
				meta := expired[i]
				claimed, cErr := s.m.pg.ClaimInterceptDecision(meta.PendingID, "timeout")
				if cErr != nil || !claimed {
					continue
				}
				approved := meta.TimeoutAction == "allow"
				reason := "审批超时自动拒绝"
				if approved {
					reason = "审批超时自动放行"
				}
				go s.resumeInterceptCheckpoint(&meta, approved, "", reason)
			}
		}
	}
}

func (e *Engine) taskAcceptsApproval(t *Task) bool {
	if t == nil {
		return false
	}
	state := t.lifecycleSnapshot()
	return !state.Paused && !state.Queued && !isTerminalStatus(state.Status) &&
		!e.IsPaused(t.ID) && !e.IsDeleting(t.ID) && !e.isSettling(t.ID)
}

func (s *Server) acquireCheckpointResume(cpID string) (func(), bool) {
	if cpID == "" {
		return func() {}, true
	}
	s.resumeMu.Lock()
	if s.resumingCP == nil {
		s.resumingCP = map[string]bool{}
	}
	if s.resumingCP[cpID] {
		s.resumeMu.Unlock()
		return nil, false
	}
	s.resumingCP[cpID] = true
	s.resumeMu.Unlock()
	return func() {
		s.resumeMu.Lock()
		delete(s.resumingCP, cpID)
		s.resumeMu.Unlock()
	}, true
}

func (s *Server) findTaskByExpID(expID int64) *Task {
	for _, t := range s.m.List() {
		if t.ExpID == expID {
			return t
		}
	}
	return nil
}

func (s *Server) validateCheckpointApprovalTarget(meta *db.InterceptCheckpointMeta) error {
	if meta == nil || s.engine == nil {
		return nil
	}
	switch meta.RunnerKind {
	case "worker":
		var expID, intentID int64
		if _, err := fmt.Sscanf(meta.RunnerRef, "exp%d-worker-i%d", &expID, &intentID); err != nil || expID <= 0 || intentID <= 0 {
			return fmt.Errorf("审批检查点关联的意图无效")
		}
		task := s.findTaskByExpID(expID)
		if !s.engine.taskAcceptsApproval(task) {
			return fmt.Errorf("任务已暂停、结束或正在删除，无法继续执行审批")
		}
	case "mainagent":
		var expID int64
		var mainSeg int
		if _, err := fmt.Sscanf(meta.RunnerRef, "exp%d-main-s%d", &expID, &mainSeg); err != nil {
			if _, err2 := fmt.Sscanf(meta.RunnerRef, "exp%d-main", &expID); err2 != nil || expID <= 0 {
				return fmt.Errorf("审批检查点关联的任务无效")
			}
		}
		task := s.findTaskByExpID(expID)
		if !s.engine.taskAcceptsApproval(task) {
			return fmt.Errorf("任务已暂停、结束或正在删除，无法继续执行审批")
		}
	}
	return nil
}

func (s *Server) resumeInterceptCheckpoint(meta *db.InterceptCheckpointMeta, approved bool, editedInput, reason string) {
	if meta == nil || s == nil || s.ctx.Err() != nil {
		return
	}
	releaseCP, ok := s.acquireCheckpointResume(meta.CheckpointID)
	if !ok {
		log.Printf("[intercept] duplicate concurrent resume skipped for checkpoint=%s pending=%d", meta.CheckpointID, meta.PendingID)
		return
	}
	defer releaseCP()

	resumeParams := &adk.ResumeParams{
		Targets: map[string]any{
			meta.InterruptID: &checkpoint.GuardResumeDecision{
				PendingID:   meta.PendingID,
				Approved:    approved,
				EditedInput: editedInput,
				Reason:      reason,
			},
		},
	}
	switch meta.RunnerKind {
	case "worker":
		var expID, intentID int64
		if _, err := fmt.Sscanf(meta.RunnerRef, "exp%d-worker-i%d", &expID, &intentID); err != nil || expID <= 0 || intentID <= 0 {
			log.Printf("[intercept] resume worker: invalid ref %q", meta.RunnerRef)
			return
		}
		task := s.findTaskByExpID(expID)
		if task == nil {
			log.Printf("[intercept] resume worker: task for exp=%d not found", expID)
			return
		}
		if err := s.engine.resumeInterruptedIntent(s.ctx, task, intentID, meta.CheckpointID, resumeParams); err != nil {
			log.Printf("[intercept] resume worker exp=%d intent=%d: %v", expID, intentID, err)
			// Avoid leaving an approval-claimed intent stranded forever in state='running'.
			if task.Store != nil && !s.engine.IsDeleting(task.ID) {
				if node, nErr := task.Store.GetNode(intentID); nErr == nil && node != nil && node.State == "running" {
					_ = task.Store.SetNodeState(intentID, "paused")
				}
			}
		}
	case "mainagent":
		var expID int64
		var mainSeg int
		if _, err := fmt.Sscanf(meta.RunnerRef, "exp%d-main-s%d", &expID, &mainSeg); err != nil {
			if _, err2 := fmt.Sscanf(meta.RunnerRef, "exp%d-main", &expID); err2 != nil || expID <= 0 {
				log.Printf("[intercept] resume mainagent: invalid ref %q", meta.RunnerRef)
				return
			}
		}
		task := s.findTaskByExpID(expID)
		if !s.engine.taskAcceptsApproval(task) || !s.taskRuntimeAvailable(task, "mainagent") {
			return
		}
		if !s.engine.beginTaskOperation(task.ID) {
			return
		}
		defer s.engine.decInflight(task.ID)
		ma := s.agentsForTask(task).main
		if ma == nil {
			return
		}
		seg := mainSeg
		segPtr := &seg
		ctx, cancel := context.WithCancelCause(s.ctx)
		ctx = s.attachInterruptHandler(ctx)
		s.chatMu.Lock()
		if s.chatBusy[task.ID] {
			s.chatMu.Unlock()
			cancel(agent.AbortChatTurnFinished)
			log.Printf("[intercept] resume mainagent skipped: task %s chat already busy", task.ID)
			return
		}
		s.chatBusy[task.ID] = true
		s.chatCancel[task.ID] = cancel
		s.chatMu.Unlock()
		defer s.finishTaskChat(task.ID, cancel)
		emit := func(rec db.Activity) {
			rec.MainSeg = segPtr
			s.engine.emitActivity(task, rec)
		}
		maTaskID, _ := strconv.ParseInt(task.ID, 10, 64)
		ctx = trace.WithRoot(ctx, trace.RootMeta{
			TaskID:    task.ID,
			SessionID: fmt.Sprintf("main:%d", mainSeg),
		})
		ctx = agent.WithDeltaSink(ctx, func(kind, delta string) {
			s.engine.publishTaskDelta(task.ID, "mainagent", nil, segPtr, kind, delta)
		})
		s.engine.BeginLLMCall(task.ID)
		_, err := ma.Resume(ctx, maTaskID, mainSeg, s.m.Assets(), task.Store, task.Goal, meta.CheckpointID, resumeParams, emit, task.Notify, func() { s.reviveTask(task) }, task.NotifyGoal, task.NotifyHint)
		s.engine.EndLLMCall(task.ID)
		if err != nil && ctx.Err() == nil {
			s.engine.emitActivity(task, db.Activity{Worker: "mainagent", Kind: "text", IsError: true, Summary: "（主 Agent 审批恢复出错：" + err.Error() + "）", MainSeg: segPtr})
		}
	case "chat":
		var convID int64
		// chat RunnerRef is "<agentKey>:conv-<id>" (see agent/chat.go); older
		// rows may hold the bare session id.
		ref := meta.RunnerRef
		if i := strings.LastIndex(ref, "conv-"); i >= 0 {
			ref = ref[i:]
		}
		if _, err := fmt.Sscanf(ref, "conv-%d", &convID); err != nil || convID <= 0 {
			log.Printf("[intercept] resume chat: invalid ref %q", meta.RunnerRef)
			return
		}
		pg := s.m.pg
		c, err := pg.GetConversation(convID)
		if err != nil || c == nil {
			return
		}
		ca := s.resolveChatAgent(c)
		if ca == nil {
			return
		}
		busyKey := s.convBusyKey(c.ID)
		ctx, cancel := context.WithCancelCause(s.ctx)
		ctx = s.attachInterruptHandler(ctx)
		s.chatMu.Lock()
		if s.chatBusy[busyKey] {
			s.chatMu.Unlock()
			cancel(agent.AbortChatTurnFinished)
			log.Printf("[intercept] resume chat skipped: conv %d already busy", c.ID)
			return
		}
		s.chatBusy[busyKey] = true
		s.chatCancel[busyKey] = cancel
		s.chatMu.Unlock()
		s.publishConvStatus(c.ID, true)
		defer func() {
			cancel(agent.AbortChatTurnFinished)
			s.chatMu.Lock()
			delete(s.chatBusy, busyKey)
			delete(s.chatCancel, busyKey)
			s.chatMu.Unlock()
			s.publishConvStatus(c.ID, false)
		}()
		maxTurns := s.agentMaxTurns(c.AgentKey)
		maxDuration := time.Duration(s.agentRunSeconds(c.AgentKey)) * time.Second
		webSearch := false
		if a, err := pg.GetAgentByKey(c.AgentKey); err == nil && a != nil {
			webSearch = a.WebSearch
		}
		emit := func(rec db.Activity) {
			if rec.Worker == "" {
				rec.Worker = c.AgentKey
			}
			if _, err := s.appendConvActivity(c.ID, rec); err != nil {
				log.Printf("[conv %d] append activity failed: %v", c.ID, err)
			}
		}
		ctx = intercept.WithConvID(ctx, c.ID)
		ctx = intercept.WithTaskContext(ctx, "", c.AgentKey, emit)
		ctx = trace.WithRoot(ctx, trace.RootMeta{SessionID: busyKey})
		ctx = agent.WithDeltaSink(ctx, func(kind, delta string) {
			s.publishConvDelta(c.ID, c.AgentKey, kind, delta)
		})
		_, reason, err := ca.Resume(ctx, c.AgentKey, busyKey, meta.CheckpointID, resumeParams, maxTurns, maxDuration, webSearch, emit)
		// Seal a finding retest only after the resumed turn actually ends (it may
		// park on a second approval, in which case this defer-equivalent waits).
		if reason != middleware.ReasonInterrupted && c.AgentKey == db.FindingRetestAgentKey {
			if r, rErr := pg.FindingRetestForConversation(context.Background(), c.ID); rErr == nil && r != nil && (r.Status == "running" || r.Status == "pending") {
				status, why := "completed", ""
				if ctx.Err() != nil {
					status, why = "stopped", "复测已停止或服务已关闭"
				} else if err != nil {
					status, why = "failed", err.Error()
				}
				s.finishRetest(r.ID, status, why)
			}
		}
		if err != nil && ctx.Err() == nil && reason != middleware.ReasonInterrupted {
			_, _ = s.appendConvActivity(c.ID, db.Activity{Worker: c.AgentKey, Kind: "text", IsError: true,
				Summary: "（审批恢复出错：" + err.Error() + "）", Detail: err.Error()})
		}
		_ = pg.TouchConversation(c.ID)
	}
}

// --- tool-config (全局工具拦截范围) ---

// interceptGetToolConfig returns the list of tool names that are currently
// configured to enter the intercept rule system.
func (s *Server) interceptGetToolConfig(w http.ResponseWriter, r *http.Request) {
	tools, err := s.m.interceptor.GetEnabledTools()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"enabled_tools": tools})
}

// interceptSetToolConfig replaces the list of tool names that should enter
// the intercept rule system.
func (s *Server) interceptSetToolConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		EnabledTools []string `json:"enabled_tools"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.EnabledTools == nil {
		req.EnabledTools = []string{}
	}
	if err := s.m.interceptor.SetEnabledTools(req.EnabledTools); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// --- LLM fallback judge config (全局模型兜底) ---

// interceptGetJudgeConfig returns the resolved judge configuration. Prompt is the
// effective prompt (built-in template when unset), so the UI can prefill it.
func (s *Server) interceptGetJudgeConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.m.interceptor.GetJudgeConfig())
}

// interceptSetJudgeConfig persists the judge configuration.
func (s *Server) interceptSetJudgeConfig(w http.ResponseWriter, r *http.Request) {
	var req intercept.JudgeConfig
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	switch req.FailAction {
	case "allow", "ask", "deny":
	default:
		writeErr(w, 400, "fail_action 必须是 allow、ask 或 deny")
		return
	}
	switch req.AskTimeoutAction {
	case "allow", "deny":
	default:
		writeErr(w, 400, "ask_timeout_action 必须是 allow 或 deny")
		return
	}
	if err := s.m.interceptor.SetJudgeConfig(req); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// interceptJudgeUsage returns the fallback judge's cumulative token spend plus a
// recent daily series, for the config page. ?days bounds the daily series (default 30).
func (s *Server) interceptJudgeUsage(w http.ResponseWriter, r *http.Request) {
	pg := s.m.PG()
	if pg == nil {
		writeJSON(w, 200, db.JudgeUsage{Daily: []db.JudgeDayUsage{}})
		return
	}
	days := atoiDefault(r.URL.Query().Get("days"), 30)
	usage, err := pg.JudgeUsageStats(days)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, usage)
}

// --- helpers ---

type interceptRuleReq struct {
	Name           string `json:"name"`
	Enabled        bool   `json:"enabled"`
	Priority       int    `json:"priority"`
	MatchTarget    string `json:"match_target"`
	MatchType      string `json:"match_type"`
	Pattern        string `json:"pattern"`
	Action         string `json:"action"`
	Message        string `json:"message"`
	TimeoutEnabled bool   `json:"timeout_enabled"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	TimeoutAction  string `json:"timeout_action"`
}

func validateInterceptRuleReq(req interceptRuleReq) error {
	if req.Name == "" {
		return fmt.Errorf("name 不能为空")
	}
	switch req.MatchTarget {
	case "tool_name", "tool_input":
	default:
		return fmt.Errorf("match_target 必须是 tool_name 或 tool_input")
	}
	switch req.MatchType {
	case "string", "regex":
	default:
		return fmt.Errorf("match_type 必须是 string 或 regex")
	}
	if req.Pattern == "" {
		return fmt.Errorf("pattern 不能为空")
	}
	switch req.Action {
	case "allow", "deny", "ask":
	default:
		return fmt.Errorf("action 必须是 allow、deny 或 ask")
	}
	if req.MatchType == "regex" {
		if _, err := regexp.Compile(req.Pattern); err != nil {
			return fmt.Errorf("pattern 不是有效正则：%w", err)
		}
	}
	return nil
}

func (s *Server) interceptDetail(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "bad approval id")
		return
	}
	detail, err := pg.GetInterceptDetail(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if detail == nil {
		writeErr(w, 404, "not found")
		return
	}
	writeJSON(w, 200, detail)
}

// The navigation endpoint returns only the original call and its paired result.
func (s *Server) interceptExecution(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "bad approval id")
		return
	}
	target, err := pg.GetInterceptExecution(id)
	if errors.Is(err, db.ErrInterceptTaskDeleted) || errors.Is(err, db.ErrInterceptSessionDeleted) {
		writeErr(w, http.StatusGone, err.Error())
		return
	}
	if errors.Is(err, db.ErrInterceptExecutionUnavailable) {
		writeErr(w, 409, err.Error())
		return
	}
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if target == nil {
		// Conversation deletion cascades approval rows. A stale source link still
		// carries its conversation ID, allowing a precise message without retaining
		// deleted conversations or changing their deletion semantics.
		if convID, parseErr := strconv.ParseInt(r.URL.Query().Get("conversation"), 10, 64); parseErr == nil && convID > 0 {
			conv, getErr := pg.GetConversation(convID)
			if getErr != nil {
				writeErr(w, 500, getErr.Error())
				return
			}
			if conv == nil {
				writeErr(w, http.StatusGone, "对话已被删除")
				return
			}
		}
		writeErr(w, 404, "审批记录已被删除或不存在")
		return
	}
	writeJSON(w, 200, map[string]any{"conversation_id": target.ConversationID, "task_id": target.TaskID, "session": target.Session, "seq": target.Seq, "items": activityDTOs(target.Items)})
}

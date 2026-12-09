package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	"github.com/jaykwok/artex/llmrec"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type taskAgentBundle struct {
	runtime *taskLLMRuntime // goal decomposition runtime
	pl      *agent.Planner
	wk      *agent.Worker
	main    *agent.MainAgent
}

type llmAuditProfile struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Format string `json:"format"`
	Model  string `json:"model"`
}

type llmTransitionAudit struct {
	Mode     string           `json:"mode"` // automatic | manual | exhausted
	Reason   string           `json:"reason"`
	Previous *llmAuditProfile `json:"previous,omitempty"`
	Next     *llmAuditProfile `json:"next,omitempty"`
}

type llmActivityMetadata struct {
	LLMTransition llmTransitionAudit `json:"llm_transition"`
}

type taskLLMRuntime struct {
	s        *Server
	taskID   string
	agentKey string
	tools    []*schema.ToolInfo
}

var _ model.ToolCallingChatModel = (*taskLLMRuntime)(nil)

type taskLLMError struct {
	taskID         string
	chainExhausted bool
	cause          error
}

func (e *taskLLMError) Error() string {
	if e.chainExhausted {
		return fmt.Sprintf("task %s LLM profile chain exhausted: %v", e.taskID, e.cause)
	}
	return e.cause.Error()
}

func (e *taskLLMError) Unwrap() error { return e.cause }

func isTaskLLMRuntimeError(err error) bool {
	var target *taskLLMError
	return errors.As(err, &target)
}

func isTaskLLMChainExhausted(err error) bool {
	var target *taskLLMError
	return errors.As(err, &target) && target.chainExhausted
}

// isQuotaExhaustedError is intentionally strict. A generic 429, auth error,
// network failure, or 5xx does not rotate providers; the response must explicitly
// identify quota, credits, billing balance, or payment exhaustion.
func isQuotaExhaustedError(err error) bool {
	return einomodel.IsQuotaExhausted(err)
}

type taskLLMSelection struct {
	task      *Task
	profileID int64
	revision  int64
	provider  model.ToolCallingChatModel
	// retry 是这次选中的配置解析出来的重试参数(profile 覆盖 → 全局策略 → 内置默认)。
	retry agent.RetryConfig
}

type taskLLMStreamHooks struct {
	current    func() (taskLLMSelection, error)
	exhaust    func(taskLLMSelection, error) (db.TaskLLMTransition, error)
	transition func(taskLLMSelection, db.TaskLLMTransition, error)
}

// current resolves the provider this role runs on, by precedence:
// Agent 绑定 → 任务 LLM 配置链 → 全局/环境配置。
func (r *taskLLMRuntime) current() (taskLLMSelection, error) {
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return taskLLMSelection{}, err
	}
	pt, err := r.s.m.pg.GetTask(taskNum)
	if err != nil {
		return taskLLMSelection{}, err
	}
	if pt == nil {
		return taskLLMSelection{}, fmt.Errorf("task %s not found", r.taskID)
	}
	r.s.syncTaskLLMState(pt)
	t, _ := r.s.m.Task(r.taskID)
	sel := taskLLMSelection{task: t, revision: pt.LLMChainRevision}
	if prov, cfg, ok := r.s.agentBindingProvider(r.agentKey); ok {
		sel.provider, sel.retry = prov, cfg.Retry
		return sel, nil
	}
	if len(pt.LLMProfileIDs) > 0 {
		if pt.ActiveLLMProfileID == nil {
			return sel, &taskLLMError{taskID: r.taskID, chainExhausted: true, cause: errors.New("all selected profiles are quota exhausted")}
		}
		sel.profileID = *pt.ActiveLLMProfileID
		prov, cfg, ok := r.s.providerForProfile(sel.profileID)
		if !ok {
			return sel, fmt.Errorf("LLM profile #%d is missing or invalid", sel.profileID)
		}
		sel.provider, sel.retry = prov, cfg.Retry
		return sel, nil
	}
	prov, cfg, ok := r.s.globalProvider()
	if !ok {
		return sel, fmt.Errorf("task %s has no available fallback LLM provider", r.taskID)
	}
	sel.provider, sel.retry = prov, cfg.Retry
	return sel, nil
}

func (r *taskLLMRuntime) activeCfg() (agent.Config, bool) {
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return agent.Config{}, false
	}
	pt, err := r.s.m.pg.GetTask(taskNum)
	if err != nil || pt == nil {
		return agent.Config{}, false
	}
	if _, cfg, ok := r.s.agentBindingProvider(r.agentKey); ok {
		return cfg, true
	}
	if len(pt.LLMProfileIDs) > 0 && pt.ActiveLLMProfileID != nil {
		if _, cfg, ok := r.s.providerForProfile(*pt.ActiveLLMProfileID); ok {
			return cfg, true
		}
	}
	if _, cfg, ok := r.s.globalProvider(); ok {
		return cfg, true
	}
	return agent.Config{}, false
}

func (r *taskLLMRuntime) nonStreaming() bool {
	cfg, ok := r.activeCfg()
	return ok && !cfg.Stream
}

func (r *taskLLMRuntime) maxTokens() int {
	cfg, _ := r.activeCfg()
	return cfg.MaxTokens
}

func (r *taskLLMRuntime) supportsVision() bool {
	cfg, ok := r.activeCfg()
	return !ok || !cfg.DisableVision
}

func parseTaskID(id string) (int64, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid task id %q", id)
	}
	return n, nil
}

func (r *taskLLMRuntime) streamHooks() taskLLMStreamHooks {
	return taskLLMStreamHooks{
		current: r.current,
		exhaust: func(selection taskLLMSelection, cause error) (db.TaskLLMTransition, error) {
			taskNum, _ := parseTaskID(r.taskID)
			transition, err := r.s.m.pg.MarkTaskLLMProfileQuotaExhaustedAtRevision(taskNum, selection.profileID, selection.revision, cause.Error())
			if err != nil {
				return transition, err
			}
			if pt, getErr := r.s.m.pg.GetTask(taskNum); getErr == nil && pt != nil {
				r.s.syncTaskLLMState(pt)
			}
			return transition, nil
		},
		transition: func(selection taskLLMSelection, transition db.TaskLLMTransition, cause error) {
			r.s.emitTaskLLMTransition(selection.task, transition, cause)
		},
	}
}

func (r *taskLLMRuntime) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	cp := *r
	cp.tools = append([]*schema.ToolInfo(nil), tools...)
	return &cp, nil
}

func (r *taskLLMRuntime) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	ctx = llmrec.WithTaskID(ctx, r.taskID)
	return streamTaskLLM(ctx, r.taskID, input, r.tools, opts, r.streamHooks())
}

func (r *taskLLMRuntime) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	ctx = llmrec.WithTaskID(ctx, r.taskID)
	return completeTaskLLM(ctx, r.taskID, input, r.tools, opts, r.streamHooks())
}

func bindSelectionTools(cm model.ToolCallingChatModel, tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	if len(tools) == 0 {
		return cm, nil
	}
	return cm.WithTools(tools)
}

func completeTaskLLM(ctx context.Context, taskID string, input []*schema.Message, tools []*schema.ToolInfo, opts []model.Option, hooks taskLLMStreamHooks) (*schema.Message, error) {
	for {
		selection, err := hooks.current()
		if err != nil {
			return nil, err
		}
		cm, err := bindSelectionTools(selection.provider, tools)
		if err != nil {
			return nil, err
		}
		var (
			msg     *schema.Message
			callErr error
		)
		retries, backoffOf := sameProviderRetryPolicy(selection.retry)
		for attempt := 0; ; attempt++ {
			msg, callErr = cm.Generate(ctx, input, opts...)
			if callErr != nil && ctx.Err() == nil &&
				attempt < retries && isRetryableStreamError(callErr) {
				backoff := backoffOf(attempt)
				log.Printf("[task-llm] task %s 非流式调用失败,%v 后同 provider 重试 (%d/%d): %v",
					taskID, backoff, attempt+1, retries, callErr)
				if sleepCtx(ctx, backoff) {
					break
				}
				continue
			}
			break
		}
		if callErr == nil {
			return msg, nil
		}
		if selection.profileID == 0 || !isQuotaExhaustedError(callErr) {
			return nil, callErr
		}
		transition, markErr := hooks.exhaust(selection, callErr)
		if markErr != nil {
			return nil, fmt.Errorf("mark profile quota exhausted after %v: %w", callErr, markErr)
		}
		if transition.Advanced && !transition.Stale && hooks.transition != nil {
			hooks.transition(selection, transition, callErr)
		}
		if !transition.Stale && transition.NextProfileID == nil {
			return nil, &taskLLMError{taskID: taskID, chainExhausted: transition.ChainExhausted, cause: callErr}
		}
	}
}

func streamTaskLLM(ctx context.Context, taskID string, input []*schema.Message, tools []*schema.ToolInfo, opts []model.Option, hooks taskLLMStreamHooks) (*schema.StreamReader[*schema.Message], error) {
	for {
		selection, err := hooks.current()
		if err != nil {
			return nil, err
		}
		cm, err := bindSelectionTools(selection.provider, tools)
		if err != nil {
			return nil, err
		}
		retries, backoffOf := sameProviderRetryPolicy(selection.retry)
		var (
			streamErr error
			pending   []*schema.Message
		)
		for attempt := 0; ; attempt++ {
			streamErr = nil
			pending = nil
			sr, openErr := cm.Stream(ctx, input, opts...)
			if openErr != nil {
				streamErr = openErr
			} else {
				var committed bool
				for {
					chunk, rErr := sr.Recv()
					if errors.Is(rErr, io.EOF) {
						sr.Close()
						return schema.StreamReaderFromArray(pending), nil
					}
					if rErr != nil {
						sr.Close()
						streamErr = rErr
						break
					}
					pending = append(pending, chunk)
					if msgCommitsOutput(chunk) {
						committed = true
						break
					}
				}
				if committed {
					// First substantive output observed: stream buffered + remaining chunks lazily.
					outReader, outWriter := schema.Pipe[*schema.Message](0)
					buffered := pending
					go func(sel taskLLMSelection, src *schema.StreamReader[*schema.Message], initChunks []*schema.Message) {
						defer src.Close()
						defer outWriter.Close()
						for _, b := range initChunks {
							if outWriter.Send(b, nil) {
								return
							}
						}
						for {
							next, rErr := src.Recv()
							if errors.Is(rErr, io.EOF) {
								return
							}
							if rErr != nil {
								if sel.profileID != 0 && isQuotaExhaustedError(rErr) {
									transition, markErr := hooks.exhaust(sel, rErr)
									if markErr != nil {
										cause := fmt.Errorf("mark profile quota exhausted after %v: %w", rErr, markErr)
										outWriter.Send(nil, &taskLLMError{taskID: taskID, cause: cause})
										return
									}
									if transition.Advanced && !transition.Stale && hooks.transition != nil {
										hooks.transition(sel, transition, rErr)
									}
									outWriter.Send(nil, &taskLLMError{taskID: taskID, chainExhausted: transition.ChainExhausted, cause: rErr})
									return
								}
								outWriter.Send(nil, rErr)
								return
							}
							if outWriter.Send(next, nil) {
								return
							}
						}
					}(selection, sr, buffered)
					return outReader, nil
				}
			}

			if streamErr != nil && ctx.Err() == nil &&
				attempt < retries && isRetryableStreamError(streamErr) {
				backoff := backoffOf(attempt)
				log.Printf("[task-llm] task %s 提交前流失败,%v 后同 provider 重试 (%d/%d): %v",
					taskID, backoff, attempt+1, retries, streamErr)
				if sleepCtx(ctx, backoff) {
					break
				}
				continue
			}
			break
		}

		// Pre-commit error: either non-quota/unbound error, or rotate to next profile.
		if selection.profileID == 0 || !isQuotaExhaustedError(streamErr) {
			if len(pending) > 0 {
				outReader, outWriter := schema.Pipe[*schema.Message](len(pending) + 1)
				for _, b := range pending {
					outWriter.Send(b, nil)
				}
				outWriter.Send(nil, streamErr)
				outWriter.Close()
				return outReader, nil
			}
			return nil, streamErr
		}
		transition, markErr := hooks.exhaust(selection, streamErr)
		if markErr != nil {
			return nil, fmt.Errorf("mark profile quota exhausted after %v: %w", streamErr, markErr)
		}
		if transition.Advanced && !transition.Stale && hooks.transition != nil {
			hooks.transition(selection, transition, streamErr)
		}
		if !transition.Stale && transition.NextProfileID == nil {
			return nil, &taskLLMError{taskID: taskID, chainExhausted: transition.ChainExhausted, cause: streamErr}
		}
		// No output reached the caller yet; safely replay on the next profile.
	}
}

func msgCommitsOutput(m *schema.Message) bool {
	if m == nil {
		return false
	}
	if m.Content != "" || m.ReasoningContent != "" || len(m.ToolCalls) > 0 {
		return true
	}
	return m.ResponseMeta != nil && m.ResponseMeta.FinishReason != ""
}

const sameProviderStreamRetries = 2

var sameProviderRetryBackoff = func(attempt int) time.Duration {
	return min(500*time.Millisecond*(1<<attempt), 4*time.Second)
}

func sameProviderRetryPolicy(r agent.RetryConfig) (retries int, backoff func(int) time.Duration) {
	retries, backoff = sameProviderStreamRetries, sameProviderRetryBackoff
	if r.StreamAttempts != 0 {
		retries = max(r.StreamAttempts, 0)
	}
	if r.StreamInterval > 0 {
		d := r.StreamInterval
		backoff = func(int) time.Duration { return d }
	}
	return retries, backoff
}

func isRetryableStreamError(err error) bool {
	if err == nil {
		return false
	}
	if einomodel.IsQuotaExhausted(err) || einomodel.IsPromptTooLongError(err) {
		return false
	}
	// HTTP 4xx errors are deterministic and 429/5xx APIErrors already exhausted
	// ConnectAttempts retries in einomodel/retry.go; only transport/stream drops retry here.
	if code := einomodel.StatusCode(err); code >= 400 {
		return false
	}
	return true
}

func (r *taskLLMRuntime) CompactionWindow() int {
	if _, cfg, ok := r.s.agentBindingProvider(r.agentKey); ok {
		return cfg.CompactionWindow()
	}
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return (agent.Config{}).CompactionWindow()
	}
	chain, err := r.s.m.pg.TaskLLMProfiles(taskNum)
	if err != nil {
		return (agent.Config{}).CompactionWindow()
	}
	if len(chain) == 0 {
		if _, cfg, ok := r.s.globalProvider(); ok {
			return cfg.CompactionWindow()
		}
		return (agent.Config{}).CompactionWindow()
	}
	minimum := 0
	for _, entry := range chain {
		if cfg, ok := r.s.loadProfileConfig(entry.ProfileID); ok {
			window := cfg.CompactionWindow()
			if minimum == 0 || window < minimum {
				minimum = window
			}
		}
	}
	if minimum == 0 {
		return (agent.Config{}).CompactionWindow()
	}
	return minimum
}

func (s *Server) agentBindingProvider(agentKey string) (model.ToolCallingChatModel, agent.Config, bool) {
	id := s.effectiveProfileForAgent(agentKey, nil)
	if id == nil {
		return nil, agent.Config{}, false
	}
	prov, cfg, ok := s.providerForProfile(*id)
	if !ok {
		return nil, agent.Config{}, false
	}
	return s.poolForBinding(*id, prov, cfg), cfg, true
}

func (s *Server) globalProvider() (model.ToolCallingChatModel, agent.Config, bool) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if !s.llmOn || s.llmProv == nil {
		return nil, agent.Config{}, false
	}
	return s.llmProv, s.llmCfg, true
}

func (s *Server) taskRuntimeAvailable(t *Task, agentKeys ...string) bool {
	if t == nil || len(agentKeys) == 0 {
		return false
	}
	state := t.llmStateSnapshot()
	unboundReady := false
	if len(state.ProfileIDs) > 0 {
		if state.ActiveID != nil {
			_, _, unboundReady = s.providerForProfile(*state.ActiveID)
		}
	} else {
		_, _, unboundReady = s.globalProvider()
	}
	for _, key := range agentKeys {
		if _, _, ok := s.agentBindingProvider(key); ok {
			continue
		}
		if !unboundReady {
			return false
		}
	}
	return true
}

func (s *Server) invalidateTaskAgents() {
	s.taskAgentMu.Lock()
	s.taskAgents = map[string]*taskAgentBundle{}
	s.taskAgentMu.Unlock()
}

func (s *Server) agentsForTask(t *Task) *taskAgentBundle {
	s.taskAgentMu.Lock()
	defer s.taskAgentMu.Unlock()
	if bundle := s.taskAgents[t.ID]; bundle != nil {
		return bundle
	}
	goalRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: "goals"}
	plannerRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: "planner"}
	workerRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: "worker"}
	mainRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: "mainagent"}
	sessions := checkpoint.NewSessionStore(s.m.pg)
	cpStore := checkpoint.NewSQLiteCheckPointStore(s.m.pg)
	window := workerRuntime.CompactionWindow()

	wk := agent.NewWorker(workerRuntime, s.m.dir, sessions, window, s.agentMaxTurns("worker"))
	wk.SetHooks(s.agentHooks)
	wk.SetCheckPointStore(cpStore)
	wk.SetFindingRecorder(s.evidenceStore())
	wk.SetCompactionWindowResolver(workerRuntime.CompactionWindow)
	wk.SetNonStreaming(workerRuntime.nonStreaming)
	wk.SetMaxTokens(workerRuntime.maxTokens)
	wk.SetSupportsVision(workerRuntime.supportsVision)
	wk.SetRunTimeout(time.Duration(s.agentRunSeconds("worker")) * time.Second)
	wk.SetProxy(s.m.ProxyAddr(), s.m.ProxyCACert())
	wk.SetWebSearch(s.webSearchFor("worker"))
	wk.SetConstraintInject(s.constraintInjectWorker)

	pl := agent.NewPlanner(plannerRuntime, s.m.dir, plannerRuntime.CompactionWindow(), s.agentMaxTurns("planner"))
	pl.SetHooks(s.agentHooks)
	pl.SetFindingRecorder(s.evidenceStore())
	pl.SetCompactionWindowResolver(plannerRuntime.CompactionWindow)
	pl.SetNonStreaming(plannerRuntime.nonStreaming)
	pl.SetMaxTokens(plannerRuntime.maxTokens)
	pl.SetSupportsVision(plannerRuntime.supportsVision)
	pl.SetKillWork(s.engine.KillWork)
	pl.SetSteerWork(s.engine.SteerWork)
	pl.SetProxy(s.m.ProxyAddr(), s.m.ProxyCACert())
	pl.SetWebSearch(s.webSearchFor("planner"))
	pl.SetConstraintInject(s.constraintInjectPlanner)
	if s.taskCompactors == nil {
		s.taskCompactors = map[string]*agent.Compactor{}
	}
	comp := s.taskCompactors[t.ID]
	if comp == nil {
		comp = agent.NewCompactor(plannerRuntime, "")
		s.taskCompactors[t.ID] = comp
	} else {
		comp.SetProvider(plannerRuntime)
	}
	taskIDForComp := t.ID
	comp.SetLifecycle(
		func() context.Context { return s.engine.taskContext(taskIDForComp) },
		func() (func(), bool) {
			if s.engine == nil {
				return func() {}, true
			}
			if !s.engine.beginTaskOperation(taskIDForComp) {
				return nil, false
			}
			return func() { s.engine.decInflight(taskIDForComp) }, true
		},
	)
	pl.SetCompactor(comp)

	main := agent.NewMainAgent(mainRuntime, s.m.dir, sessions, mainRuntime.CompactionWindow(), s.agentMaxTurns("mainagent"))
	main.SetHooks(s.agentHooks)
	main.SetCheckPointStore(cpStore)
	main.SetFindingRecorder(s.evidenceStore())
	main.SetCompactionWindowResolver(mainRuntime.CompactionWindow)
	main.SetNonStreaming(mainRuntime.nonStreaming)
	main.SetMaxTokens(mainRuntime.maxTokens)
	main.SetSupportsVision(mainRuntime.supportsVision)
	main.SetProxy(s.m.ProxyAddr(), s.m.ProxyCACert())
	main.SetWebSearch(s.webSearchFor("mainagent"))
	main.SetGuard(t.Guard)
	main.SetSteerWork(s.engine.SteerWork)

	bundle := &taskAgentBundle{
		runtime: goalRuntime, pl: pl, wk: wk, main: main,
	}
	s.taskAgents[t.ID] = bundle
	return bundle
}

func (s *Server) syncTaskLLMState(pt *db.Task) {
	if pt == nil {
		return
	}
	id := fmt.Sprintf("%d", pt.ID)
	s.m.mu.Lock()
	if task := s.m.tasks[id]; task != nil {
		task.setLLMState(pt.LLMProfileID, pt.ActiveLLMProfileID, pt.LLMProfileIDs, pt.LLMChainRevision, pt.LLMFailoverState, pt.LLMFailoverReason)
	}
	s.m.mu.Unlock()
}

func (s *Server) emitTaskLLMTransition(t *Task, transition db.TaskLLMTransition, cause error) {
	if t == nil {
		return
	}
	previous := s.llmAuditProfile(transition.PreviousProfileID)
	var next *llmAuditProfile
	if transition.NextProfileID != nil {
		next = s.llmAuditProfile(*transition.NextProfileID)
	}
	mode := "automatic"
	kind := "llm_switch"
	summary := fmt.Sprintf("%s 额度不足", llmAuditProfileLabel(previous))
	if transition.NextProfileID != nil {
		summary += fmt.Sprintf("，后续调用切换到 %s", llmAuditProfileLabel(next))
	} else {
		mode = "exhausted"
		kind = "llm_failover"
		summary += "，配置链已耗尽"
	}
	metadata, _ := json.Marshal(llmActivityMetadata{LLMTransition: llmTransitionAudit{
		Mode: mode, Reason: cause.Error(), Previous: previous, Next: next,
	}})
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: kind, IsError: transition.ChainExhausted, Summary: summary, Detail: cause.Error(), Metadata: metadata})
	log.Printf("[llm-failover] task %s: %s", t.ID, summary)
}

func (s *Server) llmAuditProfile(id int64) *llmAuditProfile {
	if id <= 0 || s.m == nil || s.m.pg == nil {
		return nil
	}
	p, err := s.m.pg.ProfileByID(id)
	if err != nil || p == nil {
		return &llmAuditProfile{ID: id, Name: fmt.Sprintf("配置 #%d", id)}
	}
	return &llmAuditProfile{ID: p.ID, Name: p.Name, Format: p.Format, Model: p.Model}
}

func llmAuditProfileLabel(profile *llmAuditProfile) string {
	if profile == nil {
		return "默认配置"
	}
	name := profile.Name
	if name == "" {
		name = fmt.Sprintf("配置 #%d", profile.ID)
	}
	detail := []string{}
	if profile.Format != "" {
		detail = append(detail, profile.Format)
	}
	if profile.Model != "" {
		detail = append(detail, profile.Model)
	}
	if len(detail) == 0 {
		return name
	}
	return fmt.Sprintf("%s（%s）", name, strings.Join(detail, " / "))
}

func sameOptionalID(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (s *Server) emitManualTaskLLMSwitch(t *Task, previousID, nextID *int64) db.Activity {
	previous := (*llmAuditProfile)(nil)
	next := (*llmAuditProfile)(nil)
	if previousID != nil {
		previous = s.llmAuditProfile(*previousID)
	}
	if nextID != nil {
		next = s.llmAuditProfile(*nextID)
	}
	summary := fmt.Sprintf("用户手动将任务 LLM 从 %s 切换到 %s", llmAuditProfileLabel(previous), llmAuditProfileLabel(next))
	metadata, _ := json.Marshal(llmActivityMetadata{LLMTransition: llmTransitionAudit{
		Mode: "manual", Reason: "用户手动切换任务 LLM", Previous: previous, Next: next,
	}})
	return s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "llm_switch", Summary: summary, Detail: summary, Metadata: metadata})
}

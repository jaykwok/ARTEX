package subagent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

// RoleSpec describes one read-only subagent role. The prompt is the role's
// system prompt (editable in the Agents UI), and Model is the role's bound model
// or the parent's model as fallback.
type RoleSpec struct {
	Key          string
	Name         string
	SystemPrompt string
	Model        model.ToolCallingChatModel
	MaxTurns     int
	MaxDuration  time.Duration
}

// Config configures a per-parent-run Factory.
type Config struct {
	Roles          map[string]RoleSpec
	Tools          []einotool.BaseTool
	Guard          middleware.GuardEvaluator
	Emit           func(db.Activity)
	MaxConcurrent  int
	NonStreaming   bool
	MaxTokens      int
	AllowInterrupt bool // when true, subagent ask verdicts propagate via Eino CompositeInterrupt instead of ask->deny downgrade

	// Run, when set, replaces the Eino execution (tests and embedders).
	Run func(ctx context.Context, spec RoleSpec, task string) (string, error)
}

// Factory owns the immutable parent snapshot (read-only tools, guard, activity
// sink) and the shared concurrency semaphore for one parent run.
type Factory struct {
	Roles          map[string]RoleSpec
	Guard          middleware.GuardEvaluator
	Emit           func(db.Activity)
	MaxConcurrent  int
	NonStreaming   bool
	MaxTokens      int
	AllowInterrupt bool
	Run            func(ctx context.Context, spec RoleSpec, task string) (string, error)

	readOnly []einotool.BaseTool
	sem      semaphore
	// emitMu serializes activity writes from parallel subagents so the parent's
	// SQLite-backed sink never receives concurrent inserts.
	emitMu sync.Mutex
}

// NewFactory snapshots the parent's read-only tool set and creates the shared
// semaphore.
func NewFactory(cfg Config) *Factory {
	n := cfg.MaxConcurrent
	if n <= 0 {
		n = defaultMaxConcurrent
	}
	return &Factory{
		Roles:          cfg.Roles,
		Guard:          cfg.Guard,
		Emit:           cfg.Emit,
		MaxConcurrent:  n,
		NonStreaming:   cfg.NonStreaming,
		MaxTokens:      cfg.MaxTokens,
		AllowInterrupt: cfg.AllowInterrupt,
		Run:            cfg.Run,
		readOnly:       FilterReadOnlyTools(cfg.Tools),
		sem:            newSemaphore(n),
	}
}

// Role returns a role spec by key.
func (f *Factory) Role(key string) (RoleSpec, bool) {
	if f == nil {
		return RoleSpec{}, false
	}
	spec, ok := f.Roles[key]
	return spec, ok
}

// RunSubagent executes one isolated read-only analysis task via Eino's native
// adk.NewAgentTool execution kernel wrapped with ARTEX's depth, semaphore,
// output bounding, and correlation metadata shell.
func (f *Factory) RunSubagent(ctx context.Context, role, task, workflowStep string) (string, error) {
	return f.runSubagent(ctx, role, task, workflowStep)
}

func (f *Factory) runSubagent(ctx context.Context, role, task, workflowStep string, opts ...einotool.Option) (string, error) {
	if f == nil {
		return "", fmt.Errorf("subagent factory is nil")
	}
	if depthFrom(ctx) >= maxDepth {
		return "", errDepthExceeded()
	}
	role = strings.TrimSpace(role)
	spec, ok := f.Roles[role]
	if !ok {
		return "", fmt.Errorf("unknown subagent role %q", role)
	}
	if spec.Model == nil && f.Run == nil {
		return "", fmt.Errorf("subagent role %q has no model", role)
	}
	task = strings.TrimSpace(task)
	if task == "" {
		return "", fmt.Errorf("subagent task is empty")
	}
	if err := f.sem.acquire(ctx); err != nil {
		return "", err
	}
	defer f.sem.release()

	parentCall := compose.GetToolCallID(ctx)
	id := subagentCallID(parentCall, workflowStep)
	sink := &childSink{factory: f, parentCall: parentCall, id: id, role: role, workflowStep: workflowStep}

	if f.Run != nil {
		text, err := f.Run(ctx, spec, task)
		sink.SetFinal(text, err)
		sink.Flush()
		return text, err
	}

	turns := spec.MaxTurns
	if turns <= 0 {
		turns = 15
	}
	dur := spec.MaxDuration
	if dur <= 0 {
		dur = 5 * time.Minute
	}
	input := buildSubagentInput(spec, task)

	var subGuard middleware.GuardEvaluator
	if f.Guard != nil {
		// Only direct Agent calls are checkpoint-resumable via CompositeInterrupt;
		// RunWorkflow leaves always use noAskGuard because workflows have no step checkpoint.
		if f.AllowInterrupt && workflowStep == "" {
			subGuard = noSteerGuard{base: f.Guard}
		} else {
			subGuard = noAskGuard{base: f.Guard}
		}
	}

	agentName := fmt.Sprintf("subagent:%s:%s", role, id)
	desc := strings.TrimSpace(spec.Name)
	if desc == "" {
		desc = agentName
	}

	childCtx := withDepth(ctx, depthFrom(ctx)+1)
	innerAgent, err := runner.BuildAgent(childCtx, runner.Options{
		Name:         agentName,
		Description:  desc,
		Model:        spec.Model,
		SystemPrompt: []string{spec.SystemPrompt},
		Tools:        f.readOnly,
		Guard:        subGuard,
		Compaction: &middleware.CompactionConfig{
			ContextWindow: 120000,
			Model:         spec.Model,
		},
		Settlement: &middleware.SettlementConfig{
			MaxTurns:       turns,
			MaxDuration:    dur,
			Prompt:         "预算即将耗尽。请立即基于已经完成的只读分析给出结构化结论，不要再发起新的调查。",
			WrapupMaxTurns: 3,
		},
		MaxIterations: turns + 10,
		NonStreaming:  f.NonStreaming,
		MaxTokens:     f.MaxTokens,
	})
	if err != nil {
		sink.SetFinal("", err)
		sink.Flush()
		return "", err
	}

	registered := runner.RegisterInternalEventHandler(ctx, agentName, parentCall, sink)

	nativeTool, ok := adk.NewAgentTool(childCtx, innerAgent).(einotool.InvokableTool)
	if !ok {
		err := fmt.Errorf("eino adk.NewAgentTool did not return InvokableTool")
		sink.SetFinal("", err)
		if !registered {
			sink.Flush()
		}
		return "", err
	}

	reqJSON, err := json.Marshal(struct {
		Request string `json:"request"`
	}{Request: input})
	if err != nil {
		return "", err
	}

	rawText, err := nativeTool.InvokableRun(childCtx, string(reqJSON), opts...)
	if err != nil {
		// Re-throw Eino CompositeInterrupt untouched so the parent Runner saves
		// the bridge checkpoint and can resume this subagent in place.
		if _, isInt := compose.IsInterruptRerunError(err); isInt {
			sink.FlushPending()
			return "", err
		}
		sink.SetFinal(strings.TrimSpace(rawText), err)
		if !registered {
			sink.Flush()
		}
		return "", err
	}

	text := strings.TrimSpace(rawText)
	if text == "" {
		text = "（子代理未返回文本结论）"
	}
	text = boundOutput(childCtx, text)
	sink.SetFinal(text, nil)
	if !registered {
		sink.Flush()
	}
	return text, nil
}

func buildSubagentInput(spec RoleSpec, task string) string {
	var b strings.Builder
	b.WriteString("【父 agent 委派的只读子任务】\n")
	if spec.Name != "" {
		b.WriteString("角色：" + spec.Name + "（" + spec.Key + "）\n")
	}
	b.WriteString(task)
	b.WriteString("\n\n【要求】只完成上述子任务；不得修改资产库、探索图或任何状态。输出结构化摘要：结论、证据定位（文件路径 / 流量 ID / 节点 ID）与仍未解决的问题。")
	return b.String()
}

// subagentCallID derives a stable ID per direct Agent tool_call_id so concurrent
// calls of the same role never collide AND a CompositeInterrupt resume keeps the
// exact same agentName. Workflow steps (which may repeat across loop iterations)
// and standalone calls use a fresh random ID.
func subagentCallID(parentCall, workflowStep string) string {
	if workflowStep == "" && parentCall != "" {
		sum := sha256.Sum256([]byte(parentCall))
		return "sa_" + hex.EncodeToString(sum[:4])
	}
	return newSubagentID()
}

func newSubagentID() string {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("sa_%d", time.Now().UnixNano()&0xffffffff)
	}
	return "sa_" + hex.EncodeToString(raw[:])
}

func boundOutput(ctx context.Context, text string) string {
	rc := einotools.RunContextFrom(ctx)
	return einotools.CaptureOutput(rc.OutputDir, rc.WorkingDir, rc.MaxOutputChars, text)
}

// childSink converts a subagent's forwarded Eino runner events into db.Activity
// rows tagged with parent_tool_use_id, subagent id, role, and workflow step.
type childSink struct {
	factory      *Factory
	parentCall   string
	id           string
	role         string
	workflowStep string

	mu            sync.Mutex
	kind          string
	buf           strings.Builder
	usage         runner.Usage
	hasFinal      bool
	finalText     string
	finalErr      error
	resultEmitted bool
}

func (s *childSink) metadata() json.RawMessage {
	tag := map[string]any{
		"parent_tool_use_id": s.parentCall,
		"id":                 s.id,
		"role":               s.role,
	}
	if s.workflowStep != "" {
		tag["workflow_step"] = s.workflowStep
	}
	raw, _ := json.Marshal(map[string]any{"subagent": tag})
	return raw
}

func (s *childSink) emit(a db.Activity) {
	a.Metadata = s.metadata()
	if s.factory == nil || s.factory.Emit == nil {
		return
	}
	s.factory.emitMu.Lock()
	defer s.factory.emitMu.Unlock()
	s.factory.Emit(a)
}

func (s *childSink) takePendingLocked() (kind, text string, ok bool) {
	if s.buf.Len() == 0 {
		return "", "", false
	}
	text = strings.TrimSpace(s.buf.String())
	kind = s.kind
	s.buf.Reset()
	s.kind = ""
	if text == "" {
		return "", "", false
	}
	return kind, text, true
}

func (s *childSink) add(kind, text string) {
	if text == "" {
		return
	}
	var flushKind, flushText string
	var shouldFlush bool
	s.mu.Lock()
	if s.kind != "" && s.kind != kind {
		flushKind, flushText, shouldFlush = s.takePendingLocked()
	}
	s.kind = kind
	s.buf.WriteString(text)
	s.mu.Unlock()
	if shouldFlush {
		s.emit(db.Activity{Kind: flushKind, Summary: firstLine(flushText, 200), Detail: flushText})
	}
}

// FlushPending flushes any buffered thinking/text without emitting a final result.
func (s *childSink) FlushPending() {
	s.mu.Lock()
	kind, text, ok := s.takePendingLocked()
	s.mu.Unlock()
	if ok {
		s.emit(db.Activity{Kind: kind, Summary: firstLine(text, 200), Detail: text})
	}
}

// SetFinal records the subagent's terminal text/error so Flush emits the final
// result activity after all FIFO-forwarded internal events have been drained.
func (s *childSink) SetFinal(text string, err error) {
	s.mu.Lock()
	s.hasFinal = true
	s.finalText = text
	s.finalErr = err
	s.mu.Unlock()
}

// Flush drains any remaining buffered thinking/text and, if SetFinal was called,
// emits the single final result activity carrying cumulative subagent usage.
func (s *childSink) Flush() {
	var (
		pendingKind, pendingText string
		hasPending               bool
		emitResult               bool
		resText                  string
		resErr                   error
		usage                    runner.Usage
	)
	s.mu.Lock()
	if s.hasFinal && !s.resultEmitted {
		// Avoid duplicating the final answer as both a trailing text step and a result step.
		if s.kind == "text" && strings.TrimSpace(s.buf.String()) == strings.TrimSpace(s.finalText) {
			s.buf.Reset()
			s.kind = ""
		}
	}
	pendingKind, pendingText, hasPending = s.takePendingLocked()
	if s.hasFinal && !s.resultEmitted {
		s.resultEmitted = true
		emitResult = true
		resText = strings.TrimSpace(s.finalText)
		resErr = s.finalErr
		usage = s.usage
	}
	s.mu.Unlock()

	if hasPending {
		s.emit(db.Activity{Kind: pendingKind, Summary: firstLine(pendingText, 200), Detail: pendingText})
	}
	if emitResult {
		if resText == "" {
			if resErr != nil {
				resText = resErr.Error()
			} else {
				resText = "（子代理未返回文本结论）"
			}
		}
		s.emit(db.Activity{
			Kind:             "result",
			IsError:          resErr != nil,
			Summary:          firstLine(resText, 400),
			Detail:           resText,
			InputTokens:      &usage.InputTokens,
			OutputTokens:     &usage.OutputTokens,
			CacheReadTokens:  &usage.CacheReadTokens,
			CacheWriteTokens: &usage.CacheWriteTokens,
		})
	}
}

// OnEvent satisfies runner.InternalEventHandler.
func (s *childSink) OnEvent(ev runner.Event) {
	switch ev.Kind {
	case runner.EventToolUse:
		s.FlushPending()
		s.emit(db.Activity{
			Kind:      "tool_use",
			Tool:      ev.ToolName,
			ToolUseID: ev.ToolUseID,
			Summary:   ev.ToolName + " " + firstLine(ev.ToolInput, 200),
			Detail:    ev.ToolInput,
		})
	case runner.EventToolResult:
		s.FlushPending()
		isErr := ev.IsError || einotools.IsErrorOutput(ev.Text)
		s.emit(db.Activity{
			Kind:      "tool_result",
			Tool:      ev.ToolName,
			ToolUseID: ev.ToolUseID,
			IsError:   isErr,
			Summary:   firstLine(ev.Text, 200),
			Detail:    ev.Text,
		})
	case runner.EventText:
		s.add("text", ev.Text)
	case runner.EventThinking:
		s.add("thinking", ev.Text)
	case runner.EventUsage:
		if ev.Usage != nil {
			u := *ev.Usage
			s.mu.Lock()
			s.usage = u
			s.mu.Unlock()
			s.emit(db.Activity{
				Kind:             "usage",
				InputTokens:      &u.InputTokens,
				OutputTokens:     &u.OutputTokens,
				CacheReadTokens:  &u.CacheReadTokens,
				CacheWriteTokens: &u.CacheWriteTokens,
			})
		}
	}
}

func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if before, _, found := strings.Cut(s, "\n"); found {
		s = before
	}
	if utf8.RuneCountInString(s) > max {
		r := []rune(s)
		s = string(r[:max]) + "…"
	}
	return s
}

// AgentInput is the JSON contract of the Agent tool.
type AgentInput struct {
	Role    string `json:"role"`
	Task    string `json:"task"`
	Context string `json:"context,omitempty"`
}

type agentToolWrapper struct {
	factory   *Factory
	schemaMap map[string]any
}

var (
	_ einotool.InvokableTool        = (*agentToolWrapper)(nil)
	_ einotools.ReadOnlyTool        = (*agentToolWrapper)(nil)
	_ einotools.ConcurrencySafeTool = (*agentToolWrapper)(nil)
)

func (w *agentToolWrapper) Info(_ context.Context) (*schema.ToolInfo, error) {
	return einomodel.ToolInfoFromMap(
		"Agent",
		"在隔离上下文中委派一个只读子代理完成分析任务，返回精炼结论。适合并行拆分侦察/流量分析，不会修改任何状态。",
		w.schemaMap,
	)
}

func (w *agentToolWrapper) ReadOnly() bool        { return true }
func (w *agentToolWrapper) ConcurrencySafe() bool { return true }

func (w *agentToolWrapper) InvokableRun(ctx context.Context, raw string, opts ...einotool.Option) (string, error) {
	var in AgentInput
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return "Error: invalid Agent arguments: " + err.Error(), nil
	}
	task := strings.TrimSpace(in.Task)
	if strings.TrimSpace(in.Context) != "" {
		task += "\n\n【补充上下文】\n" + strings.TrimSpace(in.Context)
	}
	text, err := w.factory.runSubagent(ctx, in.Role, task, "", opts...)
	if err != nil {
		if _, isInt := compose.IsInterruptRerunError(err); isInt || ctx.Err() != nil {
			return "", err
		}
		return "Error: " + err.Error(), nil
	}
	return text, nil
}

// NewAgentTool exposes a Factory as the "Agent" Eino tool. Multiple Agent calls
// in one model turn are concurrency-safe and run in parallel up to the semaphore,
// forwarding Eino tool.Options straight into the inner adk.NewAgentTool kernel.
func NewAgentTool(f *Factory) einotool.BaseTool {
	roleKeys := make([]string, 0, len(f.Roles))
	for key := range f.Roles {
		roleKeys = append(roleKeys, key)
	}
	sort.Strings(roleKeys)
	roles := make([]any, 0, len(roleKeys))
	for _, key := range roleKeys {
		roles = append(roles, key)
	}
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"role": map[string]any{
				"type":        "string",
				"enum":        roles,
				"description": "只读子代理角色：recon（侦察/代码日志审计）或 traffic_analyst（流量分析）",
			},
			"task": map[string]any{
				"type":        "string",
				"description": "交给子代理的完整、自包含任务目标与验收条件",
			},
			"context": map[string]any{
				"type":        "string",
				"description": "可选补充上下文（已发现线索、目标范围、已知证据 ID）",
			},
		},
		"required": []any{"role", "task"},
	}
	return &agentToolWrapper{factory: f, schemaMap: schemaMap}
}

// noSteerGuard isolates a subagent from draining parent worker steering
// directives while allowing interactive approvals (StatefulInterrupt ->
// CompositeInterrupt) when Factory.AllowInterrupt is enabled.
type noSteerGuard struct {
	base middleware.GuardEvaluator
}

func (g noSteerGuard) DrainSteer(context.Context) (string, bool) {
	return "", false
}

func (g noSteerGuard) PreToolUse(ctx context.Context, toolName string, input json.RawMessage) middleware.GuardVerdict {
	return g.base.PreToolUse(ctx, toolName, input)
}

func (g noSteerGuard) CreatePendingApproval(ctx context.Context, toolName string, input json.RawMessage, verdict middleware.GuardVerdict) (int64, error) {
	return g.base.CreatePendingApproval(ctx, toolName, input, verdict)
}

func (g noSteerGuard) PostToolUse(ctx context.Context, toolName string, input json.RawMessage, output string, isErr bool) {
	g.base.PostToolUse(ctx, toolName, input, output, isErr)
}

func (g noSteerGuard) CompletePending(pendingID int64, output string, isErr bool) {
	if comp, ok := g.base.(middleware.PendingCompleter); ok {
		comp.CompletePending(pendingID, output, isErr)
	}
}

// noAskGuard adapts a parent GuardEvaluator for read-only subagents:
// any "ask" verdict is downgraded to "deny" before GuardInterruptMiddleware
// can persist an intercept_pending row.
type noAskGuard struct {
	base middleware.GuardEvaluator
}

func (g noAskGuard) DrainSteer(context.Context) (string, bool) {
	// Never pop steer_work directives queued for the parent worker.
	return "", false
}

func (g noAskGuard) PreToolUse(ctx context.Context, toolName string, input json.RawMessage) middleware.GuardVerdict {
	v := g.base.PreToolUse(ctx, toolName, input)
	if v.Action == "ask" {
		v.Action = "deny"
		if strings.TrimSpace(v.Reason) != "" {
			v.Reason = "只读子代理不支持交互式审批，请在主 Agent 中执行（原规则：" + v.Reason + "）"
		} else {
			v.Reason = "只读子代理不支持交互式审批，请在主 Agent 中执行"
		}
	}
	return v
}

func (g noAskGuard) CreatePendingApproval(context.Context, string, json.RawMessage, middleware.GuardVerdict) (int64, error) {
	return 0, fmt.Errorf("subagent does not support interactive approval")
}

func (g noAskGuard) PostToolUse(ctx context.Context, toolName string, input json.RawMessage, output string, isErr bool) {
	g.base.PostToolUse(ctx, toolName, input, output, isErr)
}

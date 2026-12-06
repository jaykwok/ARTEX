package middleware

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cloudwego/eino/adk"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// TerminalReason classifies why an agent run ended (preserving ARTEX's semantics).
type TerminalReason string

const (
	ReasonCompleted         TerminalReason = "completed"
	ReasonMaxTurns          TerminalReason = "max_turns"
	ReasonTimeout           TerminalReason = "timeout"
	ReasonModelError        TerminalReason = "model_error"
	ReasonBlockingLimit     TerminalReason = "blocking_limit"
	ReasonPromptTooLong     TerminalReason = "prompt_too_long"
	ReasonImageError        TerminalReason = "image_error"
	ReasonStopHookPrevented TerminalReason = "stop_hook_prevented"
	ReasonHookStopped       TerminalReason = "hook_stopped"
	ReasonAbortedStreaming  TerminalReason = "aborted_streaming"
	ReasonAbortedTools      TerminalReason = "aborted_tools"
	ReasonInterrupted       TerminalReason = "interrupted"
)

// BudgetExceededError is returned by SettlementMiddleware when the run has
// exhausted its budget (and optional wrap-up phase).
type BudgetExceededError struct {
	Reason TerminalReason
}

func (e *BudgetExceededError) Error() string {
	return fmt.Sprintf("agent budget exhausted (%s)", e.Reason)
}

// SettlementConfig controls MaxTurns, MaxDuration, and bounded wrap-up turns.
type SettlementConfig struct {
	MaxTurns       int
	MaxDuration    time.Duration
	Prompt         string
	PromptByReason map[TerminalReason]string
	DisabledTools  []string
	WrapupMaxTurns int // default 10 when Prompt is non-empty
}

func (c SettlementConfig) promptFor(r TerminalReason) string {
	if c.PromptByReason != nil {
		if p := c.PromptByReason[r]; p != "" {
			return p
		}
	}
	return c.Prompt
}

// SettlementMiddleware enforces MaxTurns & MaxDuration on an Eino ChatModelAgent.
// When MaxDuration elapses during a tool call, only the tool's child context is
// cancelled so the live parent ctx immediately transitions into the wrap-up phase
// with DisabledTools (e.g. Bash) hidden from the model.
type SettlementMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	cfg          SettlementConfig
	disabledSet  map[string]bool
	mu           sync.Mutex
	startedAt    time.Time
	turns        int
	settling     bool
	settleTurns  int
	budgetReason TerminalReason
}

// NewSettlementMiddleware builds a SettlementMiddleware for one agent run.
func NewSettlementMiddleware(cfg SettlementConfig) *SettlementMiddleware {
	if cfg.WrapupMaxTurns <= 0 {
		cfg.WrapupMaxTurns = 10
	}
	ds := make(map[string]bool, len(cfg.DisabledTools))
	for _, n := range cfg.DisabledTools {
		ds[n] = true
	}
	return &SettlementMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		cfg:                          cfg,
		disabledSet:                  ds,
		startedAt:                    time.Now(),
	}
}

// BudgetReason returns ReasonMaxTurns / ReasonTimeout if a budget triggered, else "".
func (m *SettlementMiddleware) BudgetReason() TerminalReason {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.budgetReason
}

// Turns returns the number of main-phase model turns executed so far.
func (m *SettlementMiddleware) Turns() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.turns
}

// Settling reports whether the run has entered its bounded wrap-up phase.
func (m *SettlementMiddleware) Settling() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settling
}

func (m *SettlementMiddleware) filterTools(infos []*schema.ToolInfo) []*schema.ToolInfo {
	if len(m.disabledSet) == 0 || len(infos) == 0 {
		return infos
	}
	out := make([]*schema.ToolInfo, 0, len(infos))
	for _, ti := range infos {
		if ti != nil && m.disabledSet[ti.Name] {
			continue
		}
		out = append(out, ti)
	}
	return out
}

func (m *SettlementMiddleware) BeforeModelRewriteState(
	ctx context.Context,
	state *adk.ChatModelAgentState,
	_ *adk.ModelContext,
) (context.Context, *adk.ChatModelAgentState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.settling {
		state.ToolInfos = m.filterTools(state.ToolInfos)
		if m.settleTurns >= m.cfg.WrapupMaxTurns {
			return ctx, state, &BudgetExceededError{Reason: m.budgetReason}
		}
		m.settleTurns++
		return ctx, state, nil
	}

	var hitReason TerminalReason
	if m.cfg.MaxDuration > 0 && time.Since(m.startedAt) >= m.cfg.MaxDuration {
		hitReason = ReasonTimeout
	} else if m.cfg.MaxTurns > 0 && m.turns >= m.cfg.MaxTurns {
		hitReason = ReasonMaxTurns
	}

	if hitReason != "" {
		m.budgetReason = hitReason
		prompt := m.cfg.promptFor(hitReason)
		if prompt == "" {
			return ctx, state, &BudgetExceededError{Reason: hitReason}
		}
		m.settling = true
		m.settleTurns = 1
		state.ToolInfos = m.filterTools(state.ToolInfos)
		state.Messages = append(state.Messages, schema.UserMessage(prompt))
		return ctx, state, nil
	}

	m.turns++
	return ctx, state, nil
}

func (m *SettlementMiddleware) WrapInvokableToolCall(
	_ context.Context,
	endpoint adk.InvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.InvokableToolCallEndpoint, error) {
	if m == nil {
		return endpoint, nil
	}
	toolName := ""
	if tCtx != nil {
		toolName = tCtx.Name
	}
	return func(ctx context.Context, args string, opts ...einotool.Option) (string, error) {
		m.mu.Lock()
		settling := m.settling
		maxDur := m.cfg.MaxDuration
		deadline := m.startedAt.Add(maxDur)
		disabled := m.disabledSet[toolName]
		m.mu.Unlock()

		if settling && disabled {
			return fmt.Sprintf("【收尾阶段已禁用工具 %s】请不要再发起新探测，直接写回已有结论并总结。", toolName), nil
		}
		if settling || maxDur <= 0 {
			return endpoint(ctx, args, opts...)
		}

		// Bound in-flight tool execution to the run's wall-clock deadline without
		// cancelling the parent ctx, so the agent enters Settlement cleanly.
		toolCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		out, err := endpoint(toolCtx, args, opts...)
		if err != nil && ctx.Err() == nil && errors.Is(toolCtx.Err(), context.DeadlineExceeded) {
			return "[运行达到墙钟预算(MaxDuration)，已中止在途工具并切入收尾阶段，请将已识别的事实/资产/漏洞写回]", nil
		}
		return out, err
	}, nil
}

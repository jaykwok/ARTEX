package middleware

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/cloudwego/eino/adk"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// FinalizerContinuationPrompt is injected when a Worker attempts to finish with
// pending background tools or after probing without writing back any results.
const FinalizerContinuationPrompt = "结束前请 wait/cancel 尚在运行的工具；把已有结果或失败原因用 record_fact 写回图谱。不要为凑证据发起新探测，不要编造发现。"

// WorkerFinalizerMiddleware tracks whether a Worker ran external probes and
// provides the post-turn finalization gate checked by the runner loop (up to
// MaxRetries=2 continuation nudges).
type WorkerFinalizerMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	pendingFn func() int
	writesFn  func() int
	probed    atomic.Bool
	retries   int
	failed    bool
}

// NewWorkerFinalizerMiddleware constructs a worker finalization tracker.
func NewWorkerFinalizerMiddleware(pendingFn, writesFn func() int) *WorkerFinalizerMiddleware {
	return &WorkerFinalizerMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		pendingFn:                    pendingFn,
		writesFn:                     writesFn,
	}
}

func isProbeToolName(name string) bool {
	return name == "Bash" || name == "WebFetch" || strings.HasPrefix(name, "mcp__") || strings.HasPrefix(name, "recipe__")
}

func (m *WorkerFinalizerMiddleware) WrapInvokableToolCall(
	_ context.Context,
	endpoint adk.InvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.InvokableToolCallEndpoint, error) {
	if m == nil || tCtx == nil || !isProbeToolName(tCtx.Name) {
		return endpoint, nil
	}
	return func(ctx context.Context, args string, opts ...einotool.Option) (string, error) {
		out, err := endpoint(ctx, args, opts...)
		m.probed.Store(true)
		return out, err
	}, nil
}

func (m *WorkerFinalizerMiddleware) WrapEnhancedInvokableToolCall(
	_ context.Context,
	endpoint adk.EnhancedInvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.EnhancedInvokableToolCallEndpoint, error) {
	if m == nil || tCtx == nil || !isProbeToolName(tCtx.Name) {
		return endpoint, nil
	}
	return func(ctx context.Context, arg *schema.ToolArgument, opts ...einotool.Option) (*schema.ToolResult, error) {
		out, err := endpoint(ctx, arg, opts...)
		m.probed.Store(true)
		return out, err
	}, nil
}

// CheckBeforeExit evaluates whether the Worker may cleanly exit.
// Returns (nudgePrompt, failed):
//   - ("", false): OK to finish.
//   - (non-empty, false): inject nudgePrompt and continue the run.
//   - ("", true): exceeded max retries; mark finalization failed.
func (m *WorkerFinalizerMiddleware) CheckBeforeExit(ctx context.Context) (nudge string, failed bool) {
	if m == nil || ctx.Err() != nil {
		return "", false
	}
	pending := m.pendingFn != nil && m.pendingFn() > 0
	missingWriteback := m.probed.Load() && (m.writesFn == nil || m.writesFn() == 0)
	if !pending && !missingWriteback {
		return "", false
	}
	if m.retries >= 2 {
		m.failed = true
		return "", true
	}
	m.retries++
	return FinalizerContinuationPrompt, false
}

// Failed reports whether the worker exhausted finalizer retries without satisfying
// pending/writeback requirements.
func (m *WorkerFinalizerMiddleware) Failed() bool {
	return m != nil && m.failed
}

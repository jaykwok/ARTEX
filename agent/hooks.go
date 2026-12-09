package agent

import (
	"context"

	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
)

// AgentPolicy is a single DB snapshot of prompt and wrap-up overrides for one
// agent key, eliminating repeated per-field DB lookups during a turn.
type AgentPolicy struct {
	Prompt                 string
	WrapupPrompt           string
	WrapupMaxTurns         int
	TaskTimeoutWrapup      string
	TaskTimeoutWrapupTurns int
}

// RuntimeHooks connects the agent package to host persistence, tool resolution,
// prompt/wrap-up overrides, traffic binding policy, and subagent model selection
// without mutable package-level globals.
type RuntimeHooks struct {
	AgentPolicy             func(agentKey string) AgentPolicy
	ToolAugment             func(ctx context.Context, agentKey string) (extra []einotool.BaseTool, def DeferredInfo, cleanup func())
	ToolResolve             func(ctx context.Context, agentKey string, tools []einotool.BaseTool) []einotool.BaseTool
	SubagentModelResolver   func(ctx context.Context, role string, fallback model.ToolCallingChatModel) model.ToolCallingChatModel
	FindingTrafficBinding   func() bool
	VisionFallbackAvailable func() bool
}

type (
	runtimeHooksCtxKey struct{}
	cachedPolicyCtxKey struct{}
)

type cachedAgentPolicy struct {
	agentKey string
	policy   AgentPolicy
}

// WithRuntimeHooks attaches host runtime hooks to ctx.
func WithRuntimeHooks(ctx context.Context, h *RuntimeHooks) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, runtimeHooksCtxKey{}, h)
}

// RuntimeHooksFrom returns the RuntimeHooks carried on ctx, or nil if absent.
func RuntimeHooksFrom(ctx context.Context) *RuntimeHooks {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(runtimeHooksCtxKey{}).(*RuntimeHooks)
	return h
}

// attachHooks ensures ctx carries h when no explicit hooks were already attached.
func attachHooks(ctx context.Context, h *RuntimeHooks) context.Context {
	if h == nil || RuntimeHooksFrom(ctx) != nil {
		return ctx
	}
	return WithRuntimeHooks(ctx, h)
}

// withCachedPolicy snapshots AgentPolicy for agentKey once per run so prompt
// and wrap-up helpers share a single DB lookup.
func withCachedPolicy(ctx context.Context, agentKey string) context.Context {
	h := RuntimeHooksFrom(ctx)
	if h == nil || h.AgentPolicy == nil || agentKey == "" {
		return ctx
	}
	return context.WithValue(ctx, cachedPolicyCtxKey{}, cachedAgentPolicy{
		agentKey: agentKey,
		policy:   h.AgentPolicy(agentKey),
	})
}

func policyFor(ctx context.Context, agentKey string) AgentPolicy {
	if ctx != nil {
		if cp, ok := ctx.Value(cachedPolicyCtxKey{}).(cachedAgentPolicy); ok && cp.agentKey == agentKey {
			return cp.policy
		}
	}
	if h := RuntimeHooksFrom(ctx); h != nil && h.AgentPolicy != nil {
		return h.AgentPolicy(agentKey)
	}
	return AgentPolicy{}
}

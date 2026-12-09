package middleware

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/cloudwego/eino/adk"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// GuardVerdict is the policy decision returned by GuardEvaluator.PreToolUse.
type GuardVerdict struct {
	// Action is "allow" (or ""), "deny", or "ask".
	Action         string
	Reason         string
	EditedInput    json.RawMessage
	TimeoutEnabled bool
	TimeoutSeconds int
	TimeoutAction  string // "deny" | "allow"
	// Decision carries opaque evaluator-specific policy metadata (e.g.
	// intercept.Decision + audit trace context) into CreatePendingApproval.
	Decision any
}

// GuardEvaluator decouples Eino tool-call interception from ARTEX's concrete
// guard/intercept/engine packages.
type GuardEvaluator interface {
	// DrainSteer pops a queued mid-run steering directive if any.
	DrainSteer(ctx context.Context) (string, bool)
	// PreToolUse evaluates intercept rules and optional LLM judge.
	PreToolUse(ctx context.Context, toolName string, input json.RawMessage) GuardVerdict
	// CreatePendingApproval persists an intercept_pending row for an "ask" verdict
	// and returns its DB id before Eino triggers StatefulInterrupt.
	CreatePendingApproval(ctx context.Context, toolName string, input json.RawMessage, verdict GuardVerdict) (int64, error)
	// PostToolUse records failure attribution / audit updates after execution.
	PostToolUse(ctx context.Context, toolName string, input json.RawMessage, output string, isErr bool)
}

// PendingCompleter is optionally implemented by a GuardEvaluator to mark a
// checkpoint-resumed intercept_pending row complete once the resumed tool finishes.
type PendingCompleter interface {
	CompletePending(pendingID int64, output string, isErr bool)
}

// StopEvaluator is an optional interface that a GuardEvaluator may implement to
// inspect assistant history on natural stop (e.g., empty thinking-only turn nudges).
type StopEvaluator interface {
	CheckStop(ctx context.Context, messages []*schema.Message) (prevent bool, blocking []string, msg string)
}

// SystemBlockMessage frames an intercept block as an ARTEX platform-governance
// decision so the agent does not mistake it for a target-side WAF/403 defense.
func SystemBlockMessage(reason string) string {
	return "【ARTEX 平台管控·非目标防御】此调用被平台拦截。原因：" + reason + "。此操作被禁止。"
}

// GuardInterruptMiddleware wires ARTEX's guard, intercept rules, steerBox, and
// Eino native StatefulInterrupt / ResumeWithParams into ChatModelAgent.
type GuardInterruptMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	eval GuardEvaluator
}

// NewGuardInterruptMiddleware creates a middleware backed by eval.
func NewGuardInterruptMiddleware(eval GuardEvaluator) *GuardInterruptMiddleware {
	return &GuardInterruptMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		eval:                         eval,
	}
}

func (m *GuardInterruptMiddleware) WrapInvokableToolCall(
	_ context.Context,
	endpoint adk.InvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.InvokableToolCallEndpoint, error) {
	if m == nil || m.eval == nil {
		return endpoint, nil
	}
	toolName := ""
	if tCtx != nil {
		toolName = tCtx.Name
	}
	return func(ctx context.Context, args string, opts ...einotool.Option) (string, error) {
		return m.runGuarded(ctx, toolName, args,
			func(ctx context.Context, execArgs string) (string, string, error) {
				out, err := endpoint(ctx, execArgs, opts...)
				return out, out, err
			},
			func(msg string) string { return msg },
		)
	}, nil
}

func (m *GuardInterruptMiddleware) WrapEnhancedInvokableToolCall(
	_ context.Context,
	endpoint adk.EnhancedInvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.EnhancedInvokableToolCallEndpoint, error) {
	if m == nil || m.eval == nil {
		return endpoint, nil
	}
	toolName := ""
	if tCtx != nil {
		toolName = tCtx.Name
	}
	return func(ctx context.Context, toolArg *schema.ToolArgument, opts ...einotool.Option) (*schema.ToolResult, error) {
		args := ""
		if toolArg != nil {
			args = toolArg.Text
		}
		return runGuardedGeneric(m, ctx, toolName, args,
			func(ctx context.Context, execArgs string) (*schema.ToolResult, string, error) {
				arg := &schema.ToolArgument{Text: execArgs}
				res, err := endpoint(ctx, arg, opts...)
				return res, einotools.ToolResultText(res), err
			},
			einotools.ToolResultFromText,
		)
	}, nil
}

func (m *GuardInterruptMiddleware) runGuarded(
	ctx context.Context,
	toolName, args string,
	invoke func(ctx context.Context, execArgs string) (string, string, error),
	textResult func(string) string,
) (string, error) {
	return runGuardedGeneric(m, ctx, toolName, args, invoke, textResult)
}

func runGuardedGeneric[T any](
	m *GuardInterruptMiddleware,
	ctx context.Context,
	toolName, args string,
	invoke func(ctx context.Context, execArgs string) (T, string, error),
	textResult func(string) T,
) (T, error) {
	var zero T
	// 1. Check whether this tool call is being resumed from an Eino checkpoint.
	wasInterrupted, hasPtr, savedPtr := einotool.GetInterruptState[*checkpoint.GuardInterruptState](ctx)
	var saved checkpoint.GuardInterruptState
	hasGuardState := false
	if hasPtr && savedPtr != nil {
		saved = *savedPtr
		hasGuardState = true
	} else if wasInterrupted {
		var hasVal bool
		_, hasVal, saved = einotool.GetInterruptState[checkpoint.GuardInterruptState](ctx)
		hasGuardState = hasVal
	}
	// If this tool was interrupted internally via CompositeInterrupt (adk.NewAgentTool
	// resuming a child approval), its saved state is the bridgeStore []byte rather than
	// GuardInterruptState — pass through ONLY for Agent carrying valid []byte bridge
	// state, and fail closed for every other tool if GuardInterruptState is missing.
	if wasInterrupted && !hasGuardState {
		_, hasBridgeState, _ := einotool.GetInterruptState[[]byte](ctx)
		if toolName != "Agent" || !hasBridgeState {
			return textResult(SystemBlockMessage("审批检查点状态缺失或已失效，已阻止执行")), nil
		}
		out, textOut, err := invoke(ctx, args)
		if _, isInt := compose.IsInterruptRerunError(err); isInt {
			return zero, err
		}
		isErr := err != nil || einotools.IsErrorOutput(textOut)
		m.eval.PostToolUse(ctx, toolName, json.RawMessage(args), textOut, isErr)
		return out, err
	}
	if wasInterrupted {
		isTarget, hasData, dec := einotool.GetResumeContext[checkpoint.GuardResumeDecision](ctx)
		if isTarget && !hasData {
			if _, okPtr, decPtr := einotool.GetResumeContext[*checkpoint.GuardResumeDecision](ctx); okPtr && decPtr != nil {
				hasData = true
				dec = *decPtr
			}
		}
		if !isTarget {
			// Another sibling tool in the same turn was targeted; re-interrupt
			// cleanly with our saved state so we do not execute prematurely.
			return zero, einotool.StatefulInterrupt(ctx, nil, &saved)
		}
		if !hasData || !dec.Approved {
			reason := dec.Reason
			if strings.TrimSpace(reason) == "" {
				reason = "人工审批未通过（用户拒绝或审批超时）"
			}
			return textResult(SystemBlockMessage(reason)), nil
		}
		if ctx.Err() != nil || dec.PendingID <= 0 || dec.PendingID != saved.PendingID {
			return textResult(SystemBlockMessage("工作已取消或审批记录与检查点不匹配")), nil
		}
		execArgs := saved.OriginalInput
		if strings.TrimSpace(saved.EditedInput) != "" {
			execArgs = saved.EditedInput
		}
		if strings.TrimSpace(dec.EditedInput) != "" {
			execArgs = dec.EditedInput
		}
		out, textOut, err := invoke(ctx, execArgs)
		isErr := err != nil || einotools.IsErrorOutput(textOut)
		if comp, ok := m.eval.(PendingCompleter); ok {
			comp.CompletePending(saved.PendingID, textOut, isErr)
		}
		m.eval.PostToolUse(ctx, toolName, json.RawMessage(execArgs), textOut, isErr)
		return out, err
	}

	// 2. Drain any pending mid-run steering directive before executing tools.
	if steerMsg, ok := m.eval.DrainSteer(ctx); ok && strings.TrimSpace(steerMsg) != "" {
		return textResult("【实时纠偏指令（本次工具未执行，请先按以下指令调整方向）】\n" + steerMsg), nil
	}

	// 3. Evaluate guard & intercept policy.
	rawIn := json.RawMessage(args)
	if len(rawIn) == 0 {
		rawIn = json.RawMessage(`{}`)
	}
	verdict := m.eval.PreToolUse(ctx, toolName, rawIn)
	switch verdict.Action {
	case "deny":
		return textResult(SystemBlockMessage(verdict.Reason)), nil
	case "ask":
		if ctx.Err() != nil {
			return textResult(SystemBlockMessage("工作已取消，平台安全管控阻止执行")), nil
		}
		effectiveIn := rawIn
		if len(verdict.EditedInput) > 0 {
			effectiveIn = verdict.EditedInput
		}
		pendingID, err := m.eval.CreatePendingApproval(ctx, toolName, effectiveIn, verdict)
		if err != nil {
			return textResult(SystemBlockMessage(fmt.Sprintf("创建审批记录失败: %v", err))), nil
		}
		var expiresAt *time.Time
		if verdict.TimeoutEnabled && verdict.TimeoutSeconds > 0 {
			t := time.Now().UTC().Add(time.Duration(verdict.TimeoutSeconds) * time.Second)
			expiresAt = &t
		}
		ta := verdict.TimeoutAction
		if ta == "" {
			ta = "deny"
		}
		info := &checkpoint.GuardInterruptInfo{
			PendingID:     pendingID,
			ToolName:      toolName,
			ToolInput:     effectiveIn,
			Reason:        verdict.Reason,
			TimeoutAction: ta,
			ExpiresAt:     expiresAt,
		}
		state := &checkpoint.GuardInterruptState{
			PendingID:     pendingID,
			ToolName:      toolName,
			OriginalInput: string(rawIn),
			EditedInput:   string(verdict.EditedInput),
			Reason:        verdict.Reason,
		}
		return zero, einotool.StatefulInterrupt(ctx, info, state)
	default:
		execArgs := args
		if len(verdict.EditedInput) > 0 {
			execArgs = string(verdict.EditedInput)
		}
		out, textOut, err := invoke(ctx, execArgs)
		if _, isInt := compose.IsInterruptRerunError(err); isInt {
			return zero, err
		}
		isErr := err != nil || einotools.IsErrorOutput(textOut)
		m.eval.PostToolUse(ctx, toolName, json.RawMessage(execArgs), textOut, isErr)
		return out, err
	}
}

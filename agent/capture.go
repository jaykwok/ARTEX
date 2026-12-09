package agent

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/intercept"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/jaykwok/artex/sidequestion"
	"github.com/cloudwego/eino/adk"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

type (
	interruptHandlerKey struct{}
	deltaSinkKey        struct{}
	userInputPartsKey   struct{}
	supportsVisionKey   struct{}
)

// InterruptHandler is invoked when an Eino agent run pauses on a human approval
// StatefulInterrupt, carrying the persisted checkpoint ID and interrupt records.
type InterruptHandler func(checkpointID string, records []runner.InterruptRecord)

// DeltaSink receives transient token-level streaming deltas ("text" or "thinking")
// emitted by Eino's MessageStream while captureRun buffers coalesced activities
// for SQLite persistence.
type DeltaSink func(kind, text string)

// WithInterruptHandler attaches an InterruptHandler to ctx.
func WithInterruptHandler(ctx context.Context, fn InterruptHandler) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, interruptHandlerKey{}, fn)
}

func interruptHandlerFrom(ctx context.Context) InterruptHandler {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(interruptHandlerKey{}).(InterruptHandler)
	return fn
}

// WithDeltaSink attaches a transient token-level DeltaSink to ctx.
func WithDeltaSink(ctx context.Context, fn DeltaSink) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, deltaSinkKey{}, fn)
}

func deltaSinkFrom(ctx context.Context) DeltaSink {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(deltaSinkKey{}).(DeltaSink)
	return fn
}

// WithUserInputParts attaches multimodal user input parts (such as uploaded
// images) to ctx for the initial turn of the upcoming agent run.
func WithUserInputParts(ctx context.Context, parts []schema.MessageInputPart) context.Context {
	if len(parts) == 0 {
		return ctx
	}
	cp := append([]schema.MessageInputPart(nil), parts...)
	return context.WithValue(ctx, userInputPartsKey{}, cp)
}

func userInputPartsFrom(ctx context.Context) []schema.MessageInputPart {
	if ctx == nil {
		return nil
	}
	parts, _ := ctx.Value(userInputPartsKey{}).([]schema.MessageInputPart)
	return parts
}

// WithSupportsVision records whether the active LLM profile for this agent run
// supports direct multimodal image input (defaults to true when unset).
func WithSupportsVision(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, supportsVisionKey{}, enabled)
}

// SupportsVisionFrom reads the direct-vision capability flag from ctx,
// defaulting to true when unset.
func SupportsVisionFrom(ctx context.Context) bool {
	if ctx == nil {
		return true
	}
	v, ok := ctx.Value(supportsVisionKey{}).(bool)
	if !ok {
		return true
	}
	return v
}

// captureRun drives one Eino ChatModelAgent run (or checkpoint resume) to
// completion and emits coalesced Activity records per execution step
// (tool_use / tool_result / text / thinking / usage / result).
func captureRun(ctx context.Context, opts runner.Options, input string, emit func(db.Activity)) (string, middleware.TerminalReason, error) {
	var prior []*schema.Message
	if opts.InitialHistoryLoaded {
		prior = opts.InitialHistory
	} else if opts.SessionStore != nil && opts.SessionID != "" {
		if loaded, err := opts.SessionStore.Load(ctx, opts.SessionID); err == nil {
			prior = loaded
			opts.InitialHistory = loaded
			opts.InitialHistoryLoaded = true
		}
	}
	if len(opts.UserInputParts) == 0 {
		if parts := userInputPartsFrom(ctx); len(parts) > 0 {
			opts.UserInputParts = parts
		}
	}
	ctx, auditTrace := intercept.WithTrace(ctx, input, approvalHistory(prior))
	// Register an Eino middleware that updates auditTrace synchronously in
	// AfterModelRewriteState and WrapInvokableToolCall so PreToolUse never races
	// with the asynchronous event stream.
	opts.ExtraMiddlewares = append(opts.ExtraMiddlewares, &auditTraceMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		trace:                        auditTrace,
	})

	rec := func(r db.Activity) {
		if emit != nil {
			emit(r)
		}
	}
	toolNames := map[string]string{}

	var tbuf strings.Builder
	var tkind string
	flush := func() {
		if tbuf.Len() == 0 {
			return
		}
		s := strings.TrimSpace(tbuf.String())
		k := tkind
		tbuf.Reset()
		tkind = ""
		if s != "" {
			rec(db.Activity{Kind: k, Summary: firstLine(s, 200), Detail: s})
		}
	}
	deltaSink := deltaSinkFrom(ctx)
	addDelta := func(kind, text string) {
		if text == "" {
			return
		}
		if tkind != "" && tkind != kind {
			flush()
		}
		tkind = kind
		tbuf.WriteString(text)
		if deltaSink != nil {
			deltaSink(kind, text)
		}
	}

	lastTool := &runTrace{startedAt: time.Now()}
	var lastUsage *runner.Usage
	var resultEmitted bool

	opts.OnEvent = func(ev runner.Event) {
		switch ev.Kind {
		case runner.EventToolUse:
			flush()
			toolNames[ev.ToolUseID] = ev.ToolName
			lastTool.start(ev.ToolUseID, ev.ToolName, ev.ToolInput)
			rec(db.Activity{
				Kind:      "tool_use",
				Tool:      ev.ToolName,
				ToolUseID: ev.ToolUseID,
				Summary:   ev.ToolName + " " + firstLine(ev.ToolInput, 200),
				Detail:    ev.ToolInput,
			})
		case runner.EventToolResult:
			flush()
			isErr := ev.IsError || einotools.IsErrorOutput(ev.Text)
			lastTool.done(ev.ToolUseID)
			tName := ev.ToolName
			if tName == "" {
				tName = toolNames[ev.ToolUseID]
			}
			rec(db.Activity{
				Kind:      "tool_result",
				Tool:      tName,
				ToolUseID: ev.ToolUseID,
				IsError:   isErr,
				Summary:   firstLine(ev.Text, 200),
				Detail:    ev.Text,
			})
		case runner.EventText:
			addDelta("text", ev.Text)
		case runner.EventThinking:
			addDelta("thinking", ev.Text)
		case runner.EventUsage:
			if ev.Usage != nil {
				u := *ev.Usage
				lastUsage = &u
				rec(db.Activity{
					Kind:             "usage",
					InputTokens:      &u.InputTokens,
					OutputTokens:     &u.OutputTokens,
					CacheReadTokens:  &u.CacheReadTokens,
					CacheWriteTokens: &u.CacheWriteTokens,
				})
			}
		case runner.EventResult:
			resultEmitted = true
			if ev.Reason == middleware.ReasonInterrupted {
				flush()
				return
			}
			if ev.Reason != middleware.ReasonAbortedStreaming {
				sidequestion.Finish(ctx, ev.Messages)
			}
			if tkind == "text" && strings.TrimSpace(tbuf.String()) == strings.TrimSpace(ev.FinalText) {
				tbuf.Reset()
				tkind = ""
			}
			flush()
			var u runner.Usage
			if ev.Usage != nil {
				u = *ev.Usage
			} else if lastUsage != nil {
				u = *lastUsage
			}
			sum, detail := ev.FinalText, ev.FinalText
			if sum == "" || ev.Reason == middleware.ReasonAbortedTools || ev.Reason == middleware.ReasonAbortedStreaming {
				sum, detail = terminalText(ctx, &TerminalSummary{
					Reason: ev.Reason,
					Text:   ev.FinalText,
					Turns:  ev.Turns,
					Usage:  u,
					Err:    ev.Err,
				}, lastTool)
			}
			rec(db.Activity{
				Kind:             "result",
				IsError:          ev.Err != nil,
				Summary:          firstLine(sum, 400),
				Detail:           detail,
				InputTokens:      &u.InputTokens,
				OutputTokens:     &u.OutputTokens,
				CacheReadTokens:  &u.CacheReadTokens,
				CacheWriteTokens: &u.CacheWriteTokens,
			})
		}
	}

	res := runner.Run(ctx, opts, input)
	flush()

	if res.Reason == middleware.ReasonInterrupted {
		if h := interruptHandlerFrom(ctx); h != nil {
			h(opts.CheckPointID, res.Interrupts)
		}
		return res.Text, res.Reason, nil
	}

	auditTrace.Finish()

	if !resultEmitted {
		u := res.Usage
		if u == (runner.Usage{}) && lastUsage != nil {
			u = *lastUsage
		}
		sum, detail := res.Text, res.Text
		if sum == "" || res.Err != nil {
			sum, detail = terminalText(ctx, &TerminalSummary{
				Reason: res.Reason,
				Text:   res.Text,
				Turns:  res.Turns,
				Usage:  u,
				Err:    res.Err,
			}, lastTool)
		}
		rec(activityWithUsage(db.Activity{
			Kind:    "result",
			IsError: res.Err != nil,
			Summary: firstLine(sum, 400),
			Detail:  detail,
		}, &u))
	}

	return res.Text, res.Reason, res.Err
}

func activityWithUsage(activity db.Activity, usage *runner.Usage) db.Activity {
	if usage == nil {
		return activity
	}
	u := *usage
	activity.InputTokens = &u.InputTokens
	activity.OutputTokens = &u.OutputTokens
	activity.CacheReadTokens = &u.CacheReadTokens
	activity.CacheWriteTokens = &u.CacheWriteTokens
	return activity
}

// firstLine returns a single-line, rune-capped preview for the summary column.
func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if before, _, found := strings.Cut(s, "\n"); found {
		s = before
	}
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max]) + "…"
	}
	return s
}

// approvalHistory preserves the recorded session's visible messages, excluding
// thinking blocks, as audit context for the intercept judge.
func approvalHistory(messages []*schema.Message) []db.InterceptContextEntry {
	var entries []db.InterceptContextEntry
	for _, m := range messages {
		if m == nil {
			continue
		}
		switch m.Role {
		case schema.User:
			if text := einotools.MessageDisplayText(m); text != "" {
				entries = append(entries, db.InterceptContextEntry{Kind: "user", Text: text})
			}
		case schema.Assistant:
			if m.Content != "" {
				entries = append(entries, db.InterceptContextEntry{Kind: "assistant", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				entries = append(entries, db.InterceptContextEntry{
					Kind:      "tool_use",
					Tool:      tc.Function.Name,
					ToolUseID: tc.ID,
					Text:      tc.Function.Arguments,
				})
			}
		case schema.Tool:
			text := einotools.MessageDisplayText(m)
			entries = append(entries, db.InterceptContextEntry{
				Kind:      "tool_result",
				Tool:      m.ToolName,
				ToolUseID: m.ToolCallID,
				Text:      text,
				IsError:   einotools.IsErrorOutput(text),
			})
		}
	}
	return entries
}

// auditTraceMiddleware keeps intercept.Trace strictly synchronized with Eino's
// model->tool execution loop so GuardInterruptMiddleware always sees exact
// tool_use correlation and completed prior tool results.
type auditTraceMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	trace *intercept.Trace
}

func (m *auditTraceMiddleware) AfterModelRewriteState(ctx context.Context, state *adk.ChatModelAgentState, _ *adk.ModelContext) (context.Context, *adk.ChatModelAgentState, error) {
	if m == nil || m.trace == nil || state == nil || len(state.Messages) == 0 {
		return ctx, state, nil
	}
	last := state.Messages[len(state.Messages)-1]
	if last != nil && last.Role == schema.Assistant {
		if text := strings.TrimSpace(last.Content); text != "" {
			m.trace.Append(db.InterceptContextEntry{Kind: "text", Text: text})
		}
		for _, tc := range last.ToolCalls {
			m.trace.Start(tc.ID, tc.Function.Name, []byte(tc.Function.Arguments))
		}
	}
	return ctx, state, nil
}

func (m *auditTraceMiddleware) WrapInvokableToolCall(_ context.Context, endpoint adk.InvokableToolCallEndpoint, tCtx *adk.ToolContext) (adk.InvokableToolCallEndpoint, error) {
	if m == nil || m.trace == nil {
		return endpoint, nil
	}
	callID, toolName := "", ""
	if tCtx != nil {
		callID, toolName = tCtx.CallID, tCtx.Name
	}
	return func(ctx context.Context, args string, opts ...einotool.Option) (string, error) {
		out, err := endpoint(ctx, args, opts...)
		if err == nil {
			isErr := einotools.IsErrorOutput(out)
			m.trace.Complete(callID, out, isErr)
			m.trace.Append(db.InterceptContextEntry{
				Kind:      "tool_result",
				Tool:      toolName,
				ToolUseID: callID,
				Text:      out,
				IsError:   isErr,
			})
		}
		return out, err
	}, nil
}

func (m *auditTraceMiddleware) WrapEnhancedInvokableToolCall(_ context.Context, endpoint adk.EnhancedInvokableToolCallEndpoint, tCtx *adk.ToolContext) (adk.EnhancedInvokableToolCallEndpoint, error) {
	if m == nil || m.trace == nil {
		return endpoint, nil
	}
	callID, toolName := "", ""
	if tCtx != nil {
		callID, toolName = tCtx.CallID, tCtx.Name
	}
	return func(ctx context.Context, arg *schema.ToolArgument, opts ...einotool.Option) (*schema.ToolResult, error) {
		res, err := endpoint(ctx, arg, opts...)
		if err == nil {
			out := einotools.ToolResultText(res)
			isErr := einotools.IsErrorOutput(out)
			m.trace.Complete(callID, out, isErr)
			m.trace.Append(db.InterceptContextEntry{
				Kind:      "tool_result",
				Tool:      toolName,
				ToolUseID: callID,
				Text:      out,
				IsError:   isErr,
			})
		}
		return res, err
	}, nil
}

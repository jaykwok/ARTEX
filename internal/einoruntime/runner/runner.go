// Package runner drives ARTEX's CloudWeGo Eino ADK ChatModelAgent sessions,
// assembling the ordered middleware stack, streaming structured events to
// Activity recorders, persisting SQLite sessions, handling Interrupt/Resume
// checkpoints, and running the WorkerFinalizer exit gate.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/einoruntime/checkpoint"
	"github.com/Autumn-27/artex/internal/einoruntime/middleware"
	einomodel "github.com/Autumn-27/artex/internal/einoruntime/model"
	einotools "github.com/Autumn-27/artex/internal/einoruntime/tools"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// EventKind identifies a normalized event emitted during an Eino agent run.
type EventKind string

const (
	EventText       EventKind = "text"
	EventThinking   EventKind = "thinking"
	EventToolUse    EventKind = "tool_use"
	EventToolResult EventKind = "tool_result"
	EventUsage      EventKind = "usage"
	EventInterrupt  EventKind = "interrupt"
	EventResult     EventKind = "result"
)

// Usage tracks cumulative token consumption for one agent run.
type Usage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
}

// InterruptRecord describes one pending Eino StatefulInterrupt captured during Run.
type InterruptRecord struct {
	InterruptID string
	Info        *checkpoint.GuardInterruptInfo
}

// Event is delivered to RunOptions.OnEvent during streaming execution.
type Event struct {
	Kind       EventKind
	Text       string
	ToolName   string
	ToolUseID  string
	ToolInput  string
	IsError    bool
	Usage      *Usage
	Interrupt  *InterruptRecord
	FinalText  string
	Reason     middleware.TerminalReason
	Turns      int
	Err        error
	Messages   []*schema.Message
}

// Options configures one Eino ChatModelAgent execution.
type Options struct {
	Name        string
	Description string
	Model       model.ToolCallingChatModel

	// SystemPrompt holds ordered system prompt segments. DynamicBoundary marks
	// the cacheable prefix length for Anthropic prompt caching.
	SystemPrompt    []string
	DynamicBoundary int

	// Tools are directly exposed to the model. DeferredTools are managed by Eino
	// toolsearch and optionally gated by SkillGatedTools.
	Tools           []einotool.BaseTool
	DeferredTools   []einotool.BaseTool
	SkillCatalog    *middleware.SkillCatalog
	SkillGatedTools map[string][]string
	ServerTools     map[string][]string
	OnSkillInvoke   func(middleware.SkillEntry)
	OnSkillAttempt  func(name string, argsLen int, found bool, entry middleware.SkillEntry)

	// PlanTaskDir enables Eino plantask persisted under this directory when non-empty.
	PlanTaskDir string

	// Compaction enables patchtoolcalls + reduction + summarization + 413 reactive retry.
	Compaction *middleware.CompactionConfig
	// Settlement enforces MaxTurns / MaxDuration and bounded wrap-up turns.
	Settlement *middleware.SettlementConfig
	// Guard enforces intercept rules, steerBox, and Eino StatefulInterrupt approvals.
	Guard middleware.GuardEvaluator
	// Finalizer enforces post-probe writeback and background task completion.
	Finalizer *middleware.WorkerFinalizerMiddleware
	// SideQuestion publishes live immutable snapshots of main model calls.
	SideQuestion func(middleware.SideQuestionSnapshot)
	// ExtraMiddlewares appends caller-supplied Eino ADK middlewares (e.g. sidequestion main-attempt marker).
	ExtraMiddlewares []adk.ChatModelAgentMiddleware

	// CheckPointStore persists interrupt state into SQLite.
	CheckPointStore adk.CheckPointStore
	CheckPointID    string
	CheckPointMeta  *checkpoint.Meta

	// SessionStore persists conversation history ([]*schema.Message) in SQLite.
	SessionStore *checkpoint.SessionStore
	SessionID    string
	SessionOwner db.EinoOwner

	// RunContext carries per-session paths/env/tasks for tools that read from ctx.
	RunContext *einotools.RunContext

	MaxTokens     int
	NonStreaming  bool
	MaxIterations int

	// ResumeParams, when non-nil, resumes an interrupted checkpoint instead of
	// starting a fresh turn.
	ResumeParams *adk.ResumeParams

	// OnEvent receives live streaming events during execution.
	OnEvent func(Event)
}

// Result summarizes the outcome of Run.
type Result struct {
	Text       string
	Reason     middleware.TerminalReason
	Turns      int
	Usage      Usage
	Messages   []*schema.Message
	Interrupts []InterruptRecord
	Err        error
}

// Run executes an Eino ChatModelAgent turn (or resumes a checkpointed interrupt)
// to completion, emitting live events and persisting conversation history.
func Run(ctx context.Context, opts Options, userInput string) Result {
	if opts.Model == nil {
		return Result{Reason: middleware.ReasonModelError, Err: errors.New("runner: nil ChatModel")}
	}
	if opts.SessionID != "" {
		ctx = einomodel.WithSessionID(ctx, opts.SessionID)
	}
	if opts.CheckPointMeta != nil {
		ctx = checkpoint.WithMeta(ctx, *opts.CheckPointMeta)
	}
	if opts.RunContext != nil {
		ctx = einotools.WithRunContext(ctx, *opts.RunContext)
	}

	name := opts.Name
	if name == "" {
		name = "agent"
	}
	desc := opts.Description
	if desc == "" {
		desc = name
	}

	// Assemble Eino ADK Middleware pipeline in strict order.
	var handlers []adk.ChatModelAgentMiddleware
	if opts.DynamicBoundary > 0 || opts.MaxTokens > 0 || opts.NonStreaming {
		handlers = append(handlers, middleware.NewModelOptionsMiddleware(opts.DynamicBoundary, opts.MaxTokens, opts.NonStreaming))
	}
	if opts.SideQuestion != nil {
		handlers = append(handlers, middleware.NewSideQuestionMiddleware(opts.SideQuestion))
	}
	if len(opts.ExtraMiddlewares) > 0 {
		handlers = append(handlers, opts.ExtraMiddlewares...)
	}

	var settleMW *middleware.SettlementMiddleware
	if opts.Settlement != nil {
		settleMW = middleware.NewSettlementMiddleware(*opts.Settlement)
		handlers = append(handlers, settleMW)
	}

	if opts.Compaction != nil {
		compHandlers, err := middleware.BuildCompactionMiddlewares(ctx, *opts.Compaction)
		if err != nil {
			return Result{Reason: middleware.ReasonModelError, Err: err}
		}
		handlers = append(handlers, compHandlers...)
	}

	if (opts.SkillCatalog != nil && len(opts.SkillCatalog.Entries()) > 0) || len(opts.DeferredTools) > 0 {
		skillHandlers, _, err := middleware.BuildSkillAndToolSearchMiddlewares(ctx, middleware.SkillToolSearchConfig{
			Catalog:         opts.SkillCatalog,
			DeferredTools:   opts.DeferredTools,
			SkillGatedTools: opts.SkillGatedTools,
			ServerTools:     opts.ServerTools,
			OnSkillInvoke:   opts.OnSkillInvoke,
			OnSkillAttempt:  opts.OnSkillAttempt,
		})
		if err != nil {
			return Result{Reason: middleware.ReasonModelError, Err: err}
		}
		handlers = append(handlers, skillHandlers...)
	}

	if opts.PlanTaskDir != "" {
		ptMW, err := middleware.BuildPlanTaskMiddleware(ctx, opts.PlanTaskDir)
		if err != nil {
			return Result{Reason: middleware.ReasonModelError, Err: err}
		}
		handlers = append(handlers, ptMW)
	}

	if opts.Guard != nil {
		handlers = append(handlers, middleware.NewGuardInterruptMiddleware(opts.Guard))
	}
	if opts.Finalizer != nil {
		handlers = append(handlers, opts.Finalizer)
	}

	maxIter := opts.MaxIterations
	if maxIter <= 0 {
		// Let SettlementMiddleware own the turn budget cleanly without tripping Eino's default 20.
		maxIter = 200
		if opts.Settlement != nil && opts.Settlement.MaxTurns > 0 {
			wrap := opts.Settlement.WrapupMaxTurns
			if wrap <= 0 {
				wrap = 10
			}
			maxIter = opts.Settlement.MaxTurns + wrap + 20
		}
	}

	sysSegments := append([]string(nil), opts.SystemPrompt...)
	genModelInput := func(_ context.Context, _ string, input *adk.AgentInput) ([]*schema.Message, error) {
		var out []*schema.Message
		for _, seg := range sysSegments {
			if seg != "" {
				out = append(out, schema.SystemMessage(seg))
			}
		}
		if input != nil {
			out = append(out, input.Messages...)
		}
		return out, nil
	}

	agCfg := &adk.ChatModelAgentConfig{
		Name:          name,
		Description:   desc,
		Model:         opts.Model,
		GenModelInput: genModelInput,
		MaxIterations: maxIter,
		Handlers:      handlers,
	}
	if len(opts.Tools) > 0 || len(opts.DeferredTools) > 0 || opts.PlanTaskDir != "" {
		agCfg.ToolsConfig = adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools: opts.Tools,
				UnknownToolsHandler: func(_ context.Context, name, _ string) (string, error) {
					return fmt.Sprintf("Error: unknown tool %q", name), nil
				},
			},
		}
	}

	ag, err := adk.NewChatModelAgent(ctx, agCfg)
	if err != nil {
		return Result{Reason: middleware.ReasonModelError, Err: err}
	}

	r := adk.NewRunner(ctx, adk.RunnerConfig{
		Agent:           ag,
		EnableStreaming: !opts.NonStreaming,
		CheckPointStore: opts.CheckPointStore,
	})

	var runOpts []adk.AgentRunOption
	if opts.CheckPointID != "" {
		runOpts = append(runOpts, adk.WithCheckPointID(opts.CheckPointID))
	}

	// Load existing session history for fresh turns (ResumeParams already restores from checkpoint).
	var history []*schema.Message
	if opts.ResumeParams == nil && opts.SessionStore != nil && opts.SessionID != "" {
		if loaded, lErr := opts.SessionStore.Load(ctx, opts.SessionID); lErr == nil {
			history = loaded
		}
	}

	var res Result
	emit := func(ev Event) {
		if opts.OnEvent != nil {
			opts.OnEvent(ev)
		}
	}

	var pendingInput string = userInput
	resuming := opts.ResumeParams != nil

	for {
		var iter *adk.AsyncIterator[*adk.AgentEvent]
		if resuming {
			resuming = false
			var rErr error
			iter, rErr = r.ResumeWithParams(ctx, opts.CheckPointID, opts.ResumeParams)
			if rErr != nil {
				res.Reason = middleware.ReasonModelError
				res.Err = rErr
				emit(Event{Kind: EventResult, Reason: res.Reason, Err: rErr, Usage: &res.Usage})
				return res
			}
		} else {
			if strings.TrimSpace(pendingInput) != "" {
				history = append(history, schema.UserMessage(pendingInput))
			}
			iter = r.Run(ctx, history, runOpts...)
		}

		var (
			turnUsage   Usage
			turnErr     error
			interrupted bool
			inTools     bool
		)

		for {
			ev, ok := iter.Next()
			if !ok {
				break
			}
			if ev.Err != nil {
				turnErr = ev.Err
				break
			}
			if ev.Action != nil && ev.Action.Interrupted != nil {
				interrupted = true
				for _, ic := range ev.Action.Interrupted.InterruptContexts {
					rec := InterruptRecord{InterruptID: ic.ID}
					if info, ok := ic.Info.(*checkpoint.GuardInterruptInfo); ok {
						rec.Info = info
					}
					res.Interrupts = append(res.Interrupts, rec)
					emit(Event{Kind: EventInterrupt, Interrupt: &rec})
				}
			}
			if ev.Output == nil || ev.Output.MessageOutput == nil {
				continue
			}
			mo := ev.Output.MessageOutput
			if mo.IsStreaming && mo.MessageStream != nil {
				msg, sErr := consumeMessageStream(mo.MessageStream, emit, &turnUsage, &res.Usage)
				if sErr != nil {
					turnErr = sErr
					break
				}
				if msg != nil {
					history = append(history, msg)
					if msg.Role == schema.Assistant {
						if len(msg.ToolCalls) > 0 {
							inTools = true
							for _, tc := range msg.ToolCalls {
								emit(Event{
									Kind:      EventToolUse,
									ToolName:  tc.Function.Name,
									ToolUseID: tc.ID,
									ToolInput: tc.Function.Arguments,
								})
							}
						} else {
							inTools = false
							if msg.Content != "" {
								res.Text = msg.Content
							}
						}
					} else if msg.Role == schema.Tool {
						inTools = false
						emit(Event{
							Kind:      EventToolResult,
							ToolName:  msg.ToolName,
							ToolUseID: msg.ToolCallID,
							Text:      msg.Content,
						})
					}
				}
			} else if mo.Message != nil {
				msg := mo.Message
				history = append(history, msg)
				if msg.Role == schema.Assistant {
					if msg.ReasoningContent != "" {
						emit(Event{Kind: EventThinking, Text: msg.ReasoningContent})
					}
					if msg.Content != "" {
						emit(Event{Kind: EventText, Text: msg.Content})
						if len(msg.ToolCalls) == 0 {
							res.Text = msg.Content
						}
					}
					if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
						addTokenUsage(&res.Usage, msg.ResponseMeta.Usage)
						uCopy := res.Usage
						emit(Event{Kind: EventUsage, Usage: &uCopy})
					}
					if len(msg.ToolCalls) > 0 {
						inTools = true
						for _, tc := range msg.ToolCalls {
							emit(Event{
								Kind:      EventToolUse,
								ToolName:  tc.Function.Name,
								ToolUseID: tc.ID,
								ToolInput: tc.Function.Arguments,
							})
						}
					} else {
						inTools = false
					}
				} else if msg.Role == schema.Tool {
					inTools = false
					emit(Event{
						Kind:      EventToolResult,
						ToolName:  msg.ToolName,
						ToolUseID: msg.ToolCallID,
						Text:      msg.Content,
					})
				}
			}
		}

		if settleMW != nil {
			res.Turns = settleMW.Turns()
		}

		if interrupted {
			res.Reason = middleware.ReasonInterrupted
			res.Messages = history
			persistSession(ctx, opts, history)
			emit(Event{
				Kind:     EventResult,
				Reason:   res.Reason,
				Turns:    res.Turns,
				Usage:    &res.Usage,
				Messages: history,
			})
			return res
		}

		if turnErr != nil {
			var be *middleware.BudgetExceededError
			if errors.As(turnErr, &be) {
				res.Reason = be.Reason
			} else if ctx.Err() != nil {
				if inTools {
					res.Reason = middleware.ReasonAbortedTools
				} else {
					res.Reason = middleware.ReasonAbortedStreaming
				}
				res.Err = ctx.Err()
			} else if einomodel.IsPromptTooLongError(turnErr) {
				res.Reason = middleware.ReasonPromptTooLong
				res.Err = turnErr
			} else {
				res.Reason = middleware.ReasonModelError
				res.Err = turnErr
			}
			res.Messages = history
			persistSession(ctx, opts, history)
			cleanupCheckpoint(ctx, opts)
			emit(Event{
				Kind:      EventResult,
				FinalText: res.Text,
				Reason:    res.Reason,
				Turns:     res.Turns,
				Usage:     &res.Usage,
				Err:       res.Err,
				Messages:  history,
			})
			return res
		}

		// Clean stop: check if Settlement triggered earlier or if WorkerFinalizer demands writeback.
		if settleMW != nil && settleMW.BudgetReason() != "" {
			res.Reason = settleMW.BudgetReason()
			break
		}
		if opts.Finalizer != nil {
			nudge, failed := opts.Finalizer.CheckBeforeExit(ctx)
			if nudge != "" {
				pendingInput = nudge
				continue
			}
			if failed {
				res.Reason = middleware.ReasonStopHookPrevented
				res.Err = errors.New("worker finalization failed: pending tools or missing writeback")
				break
			}
		}
		if stopEval, ok := opts.Guard.(middleware.StopEvaluator); ok {
			prevent, blocking, msg := stopEval.CheckStop(ctx, history)
			if prevent {
				res.Reason = middleware.ReasonStopHookPrevented
				if msg != "" {
					res.Err = errors.New(msg)
				}
				break
			}
			if len(blocking) > 0 {
				pendingInput = strings.Join(blocking, "\n")
				continue
			}
		}
		res.Reason = middleware.ReasonCompleted
		break
	}

	res.Messages = history
	persistSession(ctx, opts, history)
	cleanupCheckpoint(ctx, opts)
	emit(Event{
		Kind:      EventResult,
		FinalText: res.Text,
		Reason:    res.Reason,
		Turns:     res.Turns,
		Usage:     &res.Usage,
		Err:       res.Err,
		Messages:  history,
	})
	return res
}

func consumeMessageStream(sr *schema.StreamReader[*schema.Message], emit func(Event), turnUsage, totalUsage *Usage) (*schema.Message, error) {
	defer sr.Close()
	var chunks []*schema.Message
	var maxTurn Usage
	defer func() {
		if maxTurn.InputTokens > 0 || maxTurn.OutputTokens > 0 || maxTurn.CacheReadTokens > 0 || maxTurn.CacheWriteTokens > 0 {
			totalUsage.InputTokens += maxTurn.InputTokens
			totalUsage.OutputTokens += maxTurn.OutputTokens
			totalUsage.CacheReadTokens += maxTurn.CacheReadTokens
			totalUsage.CacheWriteTokens += maxTurn.CacheWriteTokens
			*turnUsage = maxTurn
			uCopy := *totalUsage
			emit(Event{Kind: EventUsage, Usage: &uCopy})
		}
	}()
	for {
		chunk, err := sr.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if chunk == nil {
			continue
		}
		chunks = append(chunks, chunk)
		if chunk.Role == schema.Assistant || chunk.Role == "" {
			if chunk.ReasoningContent != "" {
				emit(Event{Kind: EventThinking, Text: chunk.ReasoningContent})
			}
			if chunk.Content != "" {
				emit(Event{Kind: EventText, Text: chunk.Content})
			}
			if chunk.ResponseMeta != nil && chunk.ResponseMeta.Usage != nil {
				tu := chunk.ResponseMeta.Usage
				if tu.PromptTokens > maxTurn.InputTokens {
					maxTurn.InputTokens = tu.PromptTokens
				}
				if tu.CompletionTokens > maxTurn.OutputTokens {
					maxTurn.OutputTokens = tu.CompletionTokens
				}
				if tu.PromptTokenDetails.CachedTokens > maxTurn.CacheReadTokens {
					maxTurn.CacheReadTokens = tu.PromptTokenDetails.CachedTokens
				}
				if tu.PromptTokenDetails.CacheWriteTokens > maxTurn.CacheWriteTokens {
					maxTurn.CacheWriteTokens = tu.PromptTokenDetails.CacheWriteTokens
				}
			}
		}
	}
	if len(chunks) == 0 {
		return nil, nil
	}
	return schema.ConcatMessages(chunks)
}

func addTokenUsage(dst *Usage, tu *schema.TokenUsage) {
	if dst == nil || tu == nil {
		return
	}
	dst.InputTokens += tu.PromptTokens
	dst.OutputTokens += tu.CompletionTokens
	dst.CacheReadTokens += tu.PromptTokenDetails.CachedTokens
	dst.CacheWriteTokens += tu.PromptTokenDetails.CacheWriteTokens
}

func persistSession(ctx context.Context, opts Options, history []*schema.Message) {
	if opts.SessionStore == nil || opts.SessionID == "" {
		return
	}
	if opts.SessionOwner.Validate() != nil {
		return
	}
	_ = opts.SessionStore.Save(ctx, opts.SessionID, opts.SessionOwner, history)
}

func cleanupCheckpoint(ctx context.Context, opts Options) {
	if opts.CheckPointID == "" || opts.CheckPointStore == nil {
		return
	}
	if del, ok := opts.CheckPointStore.(interface {
		Delete(context.Context, string) error
	}); ok {
		_ = del.Delete(ctx, opts.CheckPointID)
	}
}

package runner

import (
	"context"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

// InternalEventHandler receives normalized events forwarded from an inner
// Eino adk.NewAgentTool when ToolsConfig.EmitInternalEvents is enabled.
type InternalEventHandler interface {
	OnEvent(ev Event)
	Flush()
}

type internalRouterKey struct{}

type internalEntry struct {
	handler InternalEventHandler
	usage   Usage
}

// internalEventRouter routes forwarded adk.AgentEvent frames (len(RunPath) > 1)
// emitted by nested adk.NewAgentTool invocations to their owning subagent sink
// without polluting the parent agent's history, final text, or token totals.
type internalEventRouter struct {
	mu           sync.Mutex
	byAgent      map[string]*internalEntry
	byParentCall map[string][]*internalEntry
}

func newInternalEventRouter() *internalEventRouter {
	return &internalEventRouter{
		byAgent:      map[string]*internalEntry{},
		byParentCall: map[string][]*internalEntry{},
	}
}

func withInternalEventRouter(ctx context.Context, r *internalEventRouter) context.Context {
	return context.WithValue(ctx, internalRouterKey{}, r)
}

func internalEventRouterFrom(ctx context.Context) *internalEventRouter {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(internalRouterKey{}).(*internalEventRouter)
	return r
}

// RegisterInternalEventHandler binds a subagent handler to its unique Eino
// agentName and parent tool_call_id inside the active parent runner.Run.
// Returns false when invoked outside a parent runner (e.g., standalone tests).
func RegisterInternalEventHandler(ctx context.Context, agentName, parentCallID string, h InternalEventHandler) bool {
	r := internalEventRouterFrom(ctx)
	if r == nil || agentName == "" || h == nil {
		return false
	}
	entry := &internalEntry{handler: h}
	r.mu.Lock()
	r.byAgent[agentName] = entry
	if parentCallID != "" {
		r.byParentCall[parentCallID] = append(r.byParentCall[parentCallID], entry)
	}
	r.mu.Unlock()
	return true
}

func (r *internalEventRouter) lookup(agentName string) *internalEntry {
	if r == nil || agentName == "" {
		return nil
	}
	r.mu.Lock()
	e := r.byAgent[agentName]
	r.mu.Unlock()
	return e
}

// dispatch consumes one forwarded internal AgentEvent (draining any copied
// MessageStream so stream copies never leak) and delivers normalized Events to
// the registered child handler.
func (r *internalEventRouter) dispatch(ev *adk.AgentEvent) {
	if ev == nil || ev.Output == nil || ev.Output.MessageOutput == nil {
		return
	}
	mo := ev.Output.MessageOutput
	entry := r.lookup(ev.AgentName)
	if entry == nil {
		if mo.IsStreaming && mo.MessageStream != nil {
			mo.MessageStream.Close()
		}
		return
	}

	emit := entry.handler.OnEvent
	var msg *schema.Message
	if mo.IsStreaming && mo.MessageStream != nil {
		var turnUsage Usage
		var err error
		msg, err = consumeMessageStream(mo.MessageStream, emit, &turnUsage, &entry.usage)
		if err != nil {
			return
		}
	} else if mo.Message != nil {
		msg = mo.Message
		if msg.Role == schema.Assistant {
			if msg.ReasoningContent != "" {
				emit(Event{Kind: EventThinking, Text: msg.ReasoningContent})
			}
			if msg.Content != "" {
				emit(Event{Kind: EventText, Text: msg.Content})
			}
			if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
				addTokenUsage(&entry.usage, msg.ResponseMeta.Usage)
				uCopy := entry.usage
				emit(Event{Kind: EventUsage, Usage: &uCopy})
			}
		}
	}
	if msg == nil {
		return
	}
	if msg.Role == schema.Assistant {
		for _, tc := range msg.ToolCalls {
			emit(Event{
				Kind:      EventToolUse,
				ToolName:  tc.Function.Name,
				ToolUseID: tc.ID,
				ToolInput: tc.Function.Arguments,
			})
		}
	} else if msg.Role == schema.Tool {
		emit(Event{
			Kind:      EventToolResult,
			ToolName:  msg.ToolName,
			ToolUseID: msg.ToolCallID,
			Text:      msg.Content,
			IsError:   einotools.IsErrorOutput(msg.Content),
		})
	}
}

// FlushByParentCall flushes all subagent handlers associated with parentCallID.
// Called by runner.Run right before emitting the parent's tool_result so child
// steps and child result land strictly before the parent tool_result.
func (r *internalEventRouter) FlushByParentCall(parentCallID string) {
	if r == nil || parentCallID == "" {
		return
	}
	r.mu.Lock()
	entries := r.byParentCall[parentCallID]
	delete(r.byParentCall, parentCallID)
	r.mu.Unlock()
	for _, e := range entries {
		e.handler.Flush()
	}
}

// FlushAll flushes every remaining registered handler when the parent run exits.
func (r *internalEventRouter) FlushAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	entries := make([]*internalEntry, 0, len(r.byAgent))
	for _, e := range r.byAgent {
		entries = append(entries, e)
	}
	r.mu.Unlock()
	for _, e := range entries {
		e.handler.Flush()
	}
}

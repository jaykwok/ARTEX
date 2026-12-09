// Package trace provides CloudWeGo Eino-native observability built directly on
// Eino's callbacks.HandlerBuilder and adk.WithCallbacks / adk.WithSessionValues.
// It records nested Agent -> ChatModel / Tool -> Subagent spans with latency,
// streaming TTFT, token usage, and error status in a bounded in-memory ring
// buffer (with optional JSON logging via ARTEX_TRACE_LOG=1).
package trace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
)

// Span captures one Eino component invocation (Agent, ChatModel, or Tool).
type Span struct {
	TraceID          string    `json:"trace_id"`
	SpanID           string    `json:"span_id"`
	ParentSpanID     string    `json:"parent_span_id,omitempty"`
	TaskID           string    `json:"task_id,omitempty"`
	SessionID        string    `json:"session_id,omitempty"`
	Component        string    `json:"component"`
	Name             string    `json:"name"`
	Type             string    `json:"type,omitempty"`
	Status           string    `json:"status"`
	StartedAt        time.Time `json:"started_at"`
	DurationMs       int64     `json:"duration_ms"`
	TTFTMs           int64     `json:"ttft_ms,omitempty"`
	InputTokens      int       `json:"input_tokens,omitempty"`
	OutputTokens     int       `json:"output_tokens,omitempty"`
	CacheReadTokens  int       `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int       `json:"cache_write_tokens,omitempty"`
	Error            string    `json:"error,omitempty"`
}

// RootMeta correlates all spans inside one agent run (including nested subagents).
type RootMeta struct {
	TraceID   string
	TaskID    string
	SessionID string
}

// Filter narrows Recorder.List queries.
type Filter struct {
	TraceID   string
	TaskID    string
	SessionID string
	Component string
	Limit     int
}

type (
	rootKey            struct{}
	spanKey            struct{}
	handlerAttachedKey struct{}
)

type activeSpan struct {
	span      Span
	startedAt time.Time
	done      atomic.Bool
}

// WithRoot attaches or merges trace correlation metadata onto ctx. Existing
// non-empty fields on ctx (notably TraceID and TaskID across subagent calls)
// are preserved so child runs remain linked to their parent trace.
func WithRoot(ctx context.Context, meta RootMeta) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	cur := RootFrom(ctx)
	merged := cur
	if merged.TraceID == "" {
		merged.TraceID = meta.TraceID
	}
	if merged.TraceID == "" {
		merged.TraceID = newID("tr")
	}
	if merged.TaskID == "" {
		merged.TaskID = meta.TaskID
	}
	if meta.SessionID != "" && merged.SessionID == "" {
		merged.SessionID = meta.SessionID
	}
	return context.WithValue(ctx, rootKey{}, merged)
}

// RootFrom returns the trace correlation metadata stored in ctx, if any.
func RootFrom(ctx context.Context) RootMeta {
	if ctx == nil {
		return RootMeta{}
	}
	meta, _ := ctx.Value(rootKey{}).(RootMeta)
	return meta
}

// TraceIDFrom returns the active trace_id in ctx (empty if unset).
func TraceIDFrom(ctx context.Context) string {
	return RootFrom(ctx).TraceID
}

// WithHandlerAttached marks ctx as already carrying an Eino trace callback
// handler so nested runner.Run invocations (subagents) rely on Eino's
// ReuseHandlers instead of appending a duplicate copy.
func WithHandlerAttached(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, handlerAttachedKey{}, true)
}

// HasHandlerAttached reports whether ctx already carries a trace callback handler.
func HasHandlerAttached(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(handlerAttachedKey{}).(bool)
	return v
}

func activeSpanFrom(ctx context.Context) *activeSpan {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(spanKey{}).(*activeSpan)
	return s
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%x", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// Recorder stores recent completed Eino spans in a bounded thread-safe ring buffer.
type Recorder struct {
	mu      sync.RWMutex
	buf     []Span
	head    int // next write index
	count   int // number of valid spans in buf
	logJSON bool
}

const defaultCapacity = 2000

var (
	defaultOnce sync.Once
	defaultRec  *Recorder
)

// Default returns the process-wide Eino trace recorder.
func Default() *Recorder {
	defaultOnce.Do(func() {
		logJSON := strings.EqualFold(strings.TrimSpace(os.Getenv("ARTEX_TRACE_LOG")), "1") ||
			strings.EqualFold(strings.TrimSpace(os.Getenv("ARTEX_TRACE_LOG")), "true")
		defaultRec = NewRecorder(defaultCapacity, logJSON)
	})
	return defaultRec
}

// NewRecorder creates a bounded span recorder.
func NewRecorder(capacity int, logJSON bool) *Recorder {
	if capacity <= 0 {
		capacity = defaultCapacity
	}
	return &Recorder{
		buf:     make([]Span, capacity),
		logJSON: logJSON,
	}
}

// Record appends one finished span into the ring buffer.
func (r *Recorder) Record(sp Span) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.buf[r.head] = sp
	r.head = (r.head + 1) % len(r.buf)
	if r.count < len(r.buf) {
		r.count++
	}
	logJSON := r.logJSON
	r.mu.Unlock()

	if logJSON {
		if raw, err := json.Marshal(sp); err == nil {
			log.Printf("[eino/trace] %s", raw)
		}
	}
}

// List returns matching completed spans ordered newest-first.
func (r *Recorder) List(f Filter) []Span {
	if r == nil {
		return nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.count == 0 {
		return []Span{}
	}

	out := make([]Span, 0, min(limit, r.count))
	for i := 0; i < r.count && len(out) < limit; i++ {
		idx := (r.head - 1 - i + len(r.buf)) % len(r.buf)
		sp := r.buf[idx]
		if f.TraceID != "" && sp.TraceID != f.TraceID {
			continue
		}
		if f.TaskID != "" && sp.TaskID != f.TaskID {
			continue
		}
		if f.SessionID != "" && sp.SessionID != f.SessionID {
			continue
		}
		if f.Component != "" && !strings.EqualFold(sp.Component, f.Component) {
			continue
		}
		out = append(out, sp)
	}
	return out
}

func trackedComponent(info *callbacks.RunInfo) (string, bool) {
	if info == nil {
		return "", false
	}
	switch info.Component {
	case adk.ComponentOfAgent, adk.ComponentOfAgenticAgent:
		return "Agent", true
	case components.ComponentOfChatModel:
		return "ChatModel", true
	case components.ComponentOfTool:
		return "Tool", true
	default:
		return "", false
	}
}

func spanName(comp string, info *callbacks.RunInfo, input callbacks.CallbackInput) string {
	if comp == "ChatModel" {
		if mi := model.ConvCallbackInput(input); mi != nil && mi.Config != nil && mi.Config.Model != "" {
			return mi.Config.Model
		}
		if info != nil && info.Type != "" {
			return info.Type
		}
	}
	if info != nil {
		if info.Name != "" {
			return info.Name
		}
		if info.Type != "" {
			return info.Type
		}
	}
	return strings.ToLower(comp)
}

// Handler builds an Eino callbacks.Handler that records Agent, ChatModel, and
// Tool spans into r. Pass it via adk.WithCallbacks(r.Handler()).
func (r *Recorder) Handler() callbacks.Handler {
	return callbacks.NewHandlerBuilder().
		OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, input callbacks.CallbackInput) context.Context {
			comp, ok := trackedComponent(info)
			if !ok {
				return ctx
			}
			meta := RootFrom(ctx)
			if meta.TraceID == "" {
				meta.TraceID = newID("tr")
				ctx = context.WithValue(ctx, rootKey{}, meta)
			}
			var parentID string
			if parent := activeSpanFrom(ctx); parent != nil {
				parentID = parent.span.SpanID
			}
			now := time.Now().UTC()
			as := &activeSpan{
				startedAt: now,
				span: Span{
					TraceID:      meta.TraceID,
					SpanID:       newID("sp"),
					ParentSpanID: parentID,
					TaskID:       meta.TaskID,
					SessionID:    meta.SessionID,
					Component:    comp,
					Name:         spanName(comp, info, input),
					Type:         info.Type,
					Status:       "ok",
					StartedAt:    now,
				},
			}
			return context.WithValue(ctx, spanKey{}, as)
		}).
		OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, output callbacks.CallbackOutput) context.Context {
			comp, ok := trackedComponent(info)
			if !ok {
				return ctx
			}
			as := activeSpanFrom(ctx)
			if as == nil || as.span.Component != comp {
				return ctx
			}

			// Eino Agent OnEnd delivers a copied AsyncIterator of AgentEvents;
			// drain it asynchronously (closing any copied MessageStreams) so we
			// never block execution and capture the true end-to-end duration.
			if comp == "Agent" {
				if agentOut := adk.ConvAgentCallbackOutput(output); agentOut != nil && agentOut.Events != nil {
					go r.drainAgentEvents(as, agentOut.Events)
					return ctx
				}
			}

			if !as.done.CompareAndSwap(false, true) {
				return ctx
			}
			sp := as.span
			sp.DurationMs = time.Since(as.startedAt).Milliseconds()
			if comp == "ChatModel" {
				applyModelOutput(&sp, model.ConvCallbackOutput(output))
			}
			r.Record(sp)
			return ctx
		}).
		OnEndWithStreamOutputFn(func(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[callbacks.CallbackOutput]) context.Context {
			if output == nil {
				return ctx
			}
			comp, ok := trackedComponent(info)
			as := activeSpanFrom(ctx)
			// Always close untracked streams immediately so Eino's stream copy
			// never leaks memory or stalls upstream producers.
			if !ok || as == nil || as.span.Component != comp {
				output.Close()
				return ctx
			}
			go r.drainStreamOutput(as, comp, output)
			return ctx
		}).
		OnErrorFn(func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
			comp, ok := trackedComponent(info)
			if !ok {
				return ctx
			}
			as := activeSpanFrom(ctx)
			if as == nil || as.span.Component != comp || !as.done.CompareAndSwap(false, true) {
				return ctx
			}
			sp := as.span
			sp.DurationMs = time.Since(as.startedAt).Milliseconds()
			sp.Status = "error"
			sp.Error = summarizeError(err)
			r.Record(sp)
			return ctx
		}).
		Build()
}

func (r *Recorder) drainAgentEvents(as *activeSpan, iter *adk.AsyncIterator[*adk.AgentEvent]) {
	var (
		interrupted bool
		firstErr    error
	)
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev == nil {
			continue
		}
		if ev.Err != nil && firstErr == nil {
			firstErr = ev.Err
		}
		if ev.Action != nil && ev.Action.Interrupted != nil {
			interrupted = true
		}
		if ev.Output != nil && ev.Output.MessageOutput != nil &&
			ev.Output.MessageOutput.IsStreaming && ev.Output.MessageOutput.MessageStream != nil {
			ev.Output.MessageOutput.MessageStream.Close()
		}
	}
	if !as.done.CompareAndSwap(false, true) {
		return
	}
	sp := as.span
	sp.DurationMs = time.Since(as.startedAt).Milliseconds()
	switch {
	case firstErr != nil:
		sp.Status = "error"
		sp.Error = summarizeError(firstErr)
	case interrupted:
		sp.Status = "interrupted"
	}
	r.Record(sp)
}

func (r *Recorder) drainStreamOutput(as *activeSpan, comp string, sr *schema.StreamReader[callbacks.CallbackOutput]) {
	defer sr.Close()
	sp := as.span
	var streamErr error
	ttftRecorded := false

	for {
		item, err := sr.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			streamErr = err
			break
		}
		if comp != "ChatModel" {
			continue
		}
		mo := model.ConvCallbackOutput(item)
		if mo == nil {
			continue
		}
		if !ttftRecorded && mo.Message != nil &&
			(mo.Message.Content != "" || mo.Message.ReasoningContent != "" || len(mo.Message.ToolCalls) > 0) {
			sp.TTFTMs = time.Since(as.startedAt).Milliseconds()
			ttftRecorded = true
		}
		applyModelOutput(&sp, mo)
	}

	if !as.done.CompareAndSwap(false, true) {
		return
	}
	sp.DurationMs = time.Since(as.startedAt).Milliseconds()
	if streamErr != nil {
		sp.Status = "error"
		sp.Error = summarizeError(streamErr)
	}
	r.Record(sp)
}

const maxTraceErrorRunes = 256

var (
	bearerSecretRE = regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._\-+/=]{8,}`)
	apiKeySecretRE = regexp.MustCompile(`(?i)\b(sk-[A-Za-z0-9_\-]{8,}|(?:api[_-]?key|x-api-key|authorization|token)\s*[:=]\s*["']?[A-Za-z0-9._\-+/=]{8,}["']?)`)
)

// summarizeError produces a bounded, single-line, credential-redacted summary
// suitable for in-memory trace spans and ARTEX_TRACE_LOG output without storing
// raw multi-hundred-KiB upstream HTTP response bodies.
func summarizeError(err error) string {
	if err == nil {
		return ""
	}
	var raw string
	var apiErr *einomodel.APIError
	if errors.As(err, &apiErr) {
		prefix := strings.TrimSpace(apiErr.Provider)
		if prefix == "" {
			prefix = "upstream"
		}
		body := strings.TrimSpace(apiErr.Body)
		if body != "" {
			raw = fmt.Sprintf("%s http %d: %s", prefix, apiErr.StatusCode, body)
		} else {
			raw = fmt.Sprintf("%s http %d", prefix, apiErr.StatusCode)
		}
	} else {
		raw = err.Error()
	}
	raw = strings.Join(strings.Fields(raw), " ")
	raw = bearerSecretRE.ReplaceAllString(raw, "${1}[REDACTED]")
	raw = apiKeySecretRE.ReplaceAllString(raw, "[REDACTED]")
	if utf8.RuneCountInString(raw) > maxTraceErrorRunes {
		return string([]rune(raw)[:maxTraceErrorRunes]) + "…"
	}
	return raw
}

func applyModelOutput(sp *Span, mo *model.CallbackOutput) {
	if sp == nil || mo == nil {
		return
	}
	if mo.Config != nil && mo.Config.Model != "" {
		sp.Name = mo.Config.Model
	}
	if mo.TokenUsage != nil {
		mergeModelTokenUsage(sp, mo.TokenUsage)
	}
	if mo.Message != nil && mo.Message.ResponseMeta != nil && mo.Message.ResponseMeta.Usage != nil {
		mergeSchemaTokenUsage(sp, mo.Message.ResponseMeta.Usage)
	}
}

func mergeModelTokenUsage(sp *Span, tu *model.TokenUsage) {
	if tu.PromptTokens > sp.InputTokens {
		sp.InputTokens = tu.PromptTokens
	}
	if tu.CompletionTokens > sp.OutputTokens {
		sp.OutputTokens = tu.CompletionTokens
	}
	if tu.PromptTokenDetails.CachedTokens > sp.CacheReadTokens {
		sp.CacheReadTokens = tu.PromptTokenDetails.CachedTokens
	}
	if tu.PromptTokenDetails.CacheWriteTokens > sp.CacheWriteTokens {
		sp.CacheWriteTokens = tu.PromptTokenDetails.CacheWriteTokens
	}
}

func mergeSchemaTokenUsage(sp *Span, tu *schema.TokenUsage) {
	if tu.PromptTokens > sp.InputTokens {
		sp.InputTokens = tu.PromptTokens
	}
	if tu.CompletionTokens > sp.OutputTokens {
		sp.OutputTokens = tu.CompletionTokens
	}
	if tu.PromptTokenDetails.CachedTokens > sp.CacheReadTokens {
		sp.CacheReadTokens = tu.PromptTokenDetails.CachedTokens
	}
	if tu.PromptTokenDetails.CacheWriteTokens > sp.CacheWriteTokens {
		sp.CacheWriteTokens = tu.PromptTokenDetails.CacheWriteTokens
	}
}

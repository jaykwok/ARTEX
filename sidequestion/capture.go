// Package sidequestion captures immutable main-agent checkpoints. It never owns
// an agent session or a tool executor.
package sidequestion

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type Parent struct {
	ConversationID int64 `json:"conversation_id,omitempty"`
	TaskID         int64 `json:"task_id,omitempty"`
	ExplorationID  int64 `json:"exploration_id,omitempty"`
	IntentID       int64 `json:"intent_id,omitempty"`
}

func (p Parent) Key() string {
	if p.ConversationID > 0 {
		return fmt.Sprintf("conv-%d", p.ConversationID)
	}
	if p.IntentID > 0 {
		return fmt.Sprintf("task-%d-exp-%d-worker-i%d", p.TaskID, p.ExplorationID, p.IntentID)
	}
	return fmt.Sprintf("task-%d-exp-%d-main", p.TaskID, p.ExplorationID)
}

// Model contains only configuration identity, never credentials or proxy URLs.
type Model struct {
	ProfileID    int64  `json:"profile_id"`
	Name         string `json:"name"`
	Format       string `json:"format"`
	Model        string `json:"model"`
	Identity     string `json:"identity"`
	Streaming    bool   `json:"streaming"`
	WindowTokens int    `json:"window_tokens"`
}

// Usage tracks token usage for side-question exchanges and summary calls.
// JSON tags match persisted side_question_requests rows.
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

func (u *Usage) Add(other Usage) {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CacheReadTokens += other.CacheReadTokens
	u.CacheWriteTokens += other.CacheWriteTokens
}

func usageFromTokenUsage(tu *schema.TokenUsage) Usage {
	if tu == nil {
		return Usage{}
	}
	return Usage{
		InputTokens:      tu.PromptTokens,
		OutputTokens:     tu.CompletionTokens,
		CacheReadTokens:  tu.PromptTokenDetails.CachedTokens,
		CacheWriteTokens: tu.PromptTokenDetails.CacheWriteTokens,
	}
}

func mergeMaxUsage(dst *Usage, tu *schema.TokenUsage) {
	if dst == nil || tu == nil {
		return
	}
	if tu.PromptTokens > dst.InputTokens {
		dst.InputTokens = tu.PromptTokens
	}
	if tu.CompletionTokens > dst.OutputTokens {
		dst.OutputTokens = tu.CompletionTokens
	}
	if tu.PromptTokenDetails.CachedTokens > dst.CacheReadTokens {
		dst.CacheReadTokens = tu.PromptTokenDetails.CachedTokens
	}
	if tu.PromptTokenDetails.CacheWriteTokens > dst.CacheWriteTokens {
		dst.CacheWriteTokens = tu.PromptTokenDetails.CacheWriteTokens
	}
}

// ToolSchema is a JSON-serializable representation of a tool definition so
// snapshots round-trip losslessly through SQLite.
type ToolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
}

// Request is a JSON-serializable snapshot of a main-agent model request.
type Request struct {
	System      []string          `json:"system,omitempty"`
	Messages    []*schema.Message `json:"messages,omitempty"`
	Tools       []ToolSchema      `json:"tools,omitempty"`
	MaxTokens   int               `json:"max_tokens,omitempty"`
	Temperature *float64          `json:"temperature,omitempty"`
	Stop        []string          `json:"stop,omitempty"`
	Thinking    string            `json:"thinking,omitempty"`
}

type Snapshot struct {
	Parent     Parent    `json:"parent"`
	RunID      int64     `json:"run_id"`
	Version    int64     `json:"version"`
	CapturedAt time.Time `json:"captured_at"`
	Model      Model     `json:"model"`
	Request    Request   `json:"request"`
}

func CloneRequest(req Request) (Request, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return Request{}, err
	}
	var out Request
	err = json.Unmarshal(b, &out)
	return out, err
}

// BoundaryMessage marks a compaction boundary in a message list so MessagesForAPI
// trims everything prior to the latest boundary.
func BoundaryMessage() *schema.Message {
	return &schema.Message{
		Role:  schema.System,
		Extra: map[string]any{"artex_compaction_boundary": true},
	}
}

func isBoundaryMessage(m *schema.Message) bool {
	if m == nil || len(m.Extra) == 0 {
		return false
	}
	v, ok := m.Extra["artex_compaction_boundary"].(bool)
	return ok && v
}

// MessagesForAPI trims messages before the last compaction boundary and drops
// orphaned tool calls/results so provider APIs never reject unpaired turns.
func MessagesForAPI(messages []*schema.Message) []*schema.Message {
	if len(messages) == 0 {
		return nil
	}
	start := 0
	for i, m := range messages {
		if isBoundaryMessage(m) {
			start = i + 1
		}
	}
	sliced := messages[start:]

	// Collect all tool_call IDs emitted by assistants and tool_result IDs returned.
	called := map[string]bool{}
	answered := map[string]bool{}
	for _, m := range sliced {
		if m == nil {
			continue
		}
		if m.Role == schema.Assistant {
			for _, tc := range m.ToolCalls {
				if tc.ID != "" {
					called[tc.ID] = true
				}
			}
		}
		if m.Role == schema.Tool && m.ToolCallID != "" {
			if called[m.ToolCallID] {
				answered[m.ToolCallID] = true
			}
		}
	}

	out := make([]*schema.Message, 0, len(sliced))
	seenCalls := map[string]bool{}
	for _, m := range sliced {
		if m == nil || isBoundaryMessage(m) {
			continue
		}
		switch m.Role {
		case schema.Assistant:
			if len(m.ToolCalls) == 0 {
				out = append(out, m)
				continue
			}
			var kept []schema.ToolCall
			for _, tc := range m.ToolCalls {
				if tc.ID != "" && answered[tc.ID] {
					kept = append(kept, tc)
					seenCalls[tc.ID] = true
				}
			}
			if len(kept) == len(m.ToolCalls) {
				out = append(out, m)
			} else if len(kept) > 0 || m.Content != "" || m.ReasoningContent != "" {
				cp := *m
				cp.ToolCalls = kept
				out = append(out, &cp)
			}
		case schema.Tool:
			if m.ToolCallID != "" && seenCalls[m.ToolCallID] {
				out = append(out, m)
			}
		default:
			out = append(out, m)
		}
	}
	return out
}

type Publisher func(Snapshot)
type publisherKey struct{}
type captureKey struct{}
type attemptKey struct{}

func WithPublisher(ctx context.Context, publish Publisher) context.Context {
	return context.WithValue(ctx, publisherKey{}, publish)
}

type Capture struct {
	mu      sync.Mutex
	parent  Parent
	runID   int64
	version int64
	publish Publisher
	last    *Snapshot
}

// Attach installs a Capture for parent on ctx (when a Publisher is present) and
// returns an Eino ADK middleware that marks ONLY main-agent model calls so
// auxiliary compaction/judge completions never overwrite the checkpoint.
func Attach(ctx context.Context, parent Parent) (context.Context, adk.ChatModelAgentMiddleware) {
	publish, _ := ctx.Value(publisherKey{}).(Publisher)
	if publish == nil {
		return ctx, nil
	}
	c := &Capture{parent: parent, runID: time.Now().UnixNano(), publish: publish}
	ctx = context.WithValue(ctx, captureKey{}, c)
	return ctx, &attemptMiddleware{capture: c}
}

// WithMainAttempt marks ctx as a main-agent model call for the attached Capture.
func WithMainAttempt(ctx context.Context) context.Context {
	c, _ := ctx.Value(captureKey{}).(*Capture)
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, attemptKey{}, c)
}

// WithoutAttempt suppresses main-attempt capture for one auxiliary model call
// (e.g. emergency compaction) so it cannot overwrite the side-question snapshot.
func WithoutAttempt(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, attemptKey{}, (*Capture)(nil))
}

type attemptMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	capture *Capture
}

func (m *attemptMiddleware) WrapModel(_ context.Context, inner model.BaseChatModel, _ *adk.ModelContext) (model.BaseChatModel, error) {
	if m == nil || m.capture == nil {
		return inner, nil
	}
	return &attemptModel{inner: inner, capture: m.capture}, nil
}

type attemptModel struct {
	inner   model.BaseChatModel
	capture *Capture
}

func (a *attemptModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return a.inner.Generate(context.WithValue(ctx, attemptKey{}, a.capture), input, opts...)
}

func (a *attemptModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return a.inner.Stream(context.WithValue(ctx, attemptKey{}, a.capture), input, opts...)
}

func (c *Capture) save(req Request, m Model) {
	cp, err := CloneRequest(req)
	if err != nil {
		return
	} // Observability must not break the main run.
	c.mu.Lock()
	c.version++
	s := Snapshot{Parent: c.parent, RunID: c.runID, Version: c.version, CapturedAt: time.Now().UTC(), Model: m, Request: cp}
	c.last = &s
	c.mu.Unlock()
	c.publish(s)
}

// Finish adds tool results that landed after the final model request.
func Finish(ctx context.Context, messages []*schema.Message) {
	c, _ := ctx.Value(captureKey{}).(*Capture)
	if c == nil {
		return
	}
	c.mu.Lock()
	s := c.last
	c.mu.Unlock()
	if s == nil {
		return
	}
	req := s.Request
	var prefix []*schema.Message
	if len(req.Messages) > 0 && req.Messages[0] != nil && strings.HasPrefix(req.Messages[0].Content, "<system-reminder>") {
		prefix = append(prefix, req.Messages[0])
	}
	var nonSys []*schema.Message
	for _, m := range messages {
		if m == nil {
			continue
		}
		if m.Role == schema.System && !isBoundaryMessage(m) {
			continue
		}
		nonSys = append(nonSys, m)
	}
	req.Messages = append(prefix, MessagesForAPI(nonSys)...)
	c.save(req, s.Model)
}

type boundChatModel struct {
	inner model.ToolCallingChatModel
	model Model
	tools []*schema.ToolInfo
}

var _ model.ToolCallingChatModel = (*boundChatModel)(nil)

// Bind belongs immediately around a concrete ChatModel, inside any routing pool.
func Bind(inner model.ToolCallingChatModel, m Model) model.ToolCallingChatModel {
	if inner == nil {
		return nil
	}
	return &boundChatModel{inner: inner, model: m}
}

func (p *boundChatModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	next, err := p.inner.WithTools(tools)
	if err != nil {
		return nil, err
	}
	cp := *p
	cp.inner = next
	if len(tools) > 0 {
		cp.tools = make([]*schema.ToolInfo, len(tools))
		copy(cp.tools, tools)
	} else {
		cp.tools = nil
	}
	return &cp, nil
}

func (p *boundChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	c, _ := ctx.Value(attemptKey{}).(*Capture)
	if c == nil {
		return p.inner.Stream(ctx, input, opts...)
	}
	req := requestFromEino(input, p.tools, opts)
	c.save(req, p.model)

	innerSR, err := p.inner.Stream(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	var chunks []*schema.Message
	return schema.StreamReaderWithConvert(innerSR,
		func(chunk *schema.Message) (*schema.Message, error) {
			if chunk != nil {
				chunks = append(chunks, chunk)
			}
			return chunk, nil
		},
		schema.WithOnEOF(func() (any, error) {
			if ctx.Err() == nil && len(chunks) > 0 {
				if msg, mErr := schema.ConcatMessages(chunks); mErr == nil && msg != nil {
					req.Messages = MessagesForAPI(append(append([]*schema.Message{}, req.Messages...), msg))
					c.save(req, p.model)
				}
			}
			return nil, io.EOF
		}),
	), nil
}

func (p *boundChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	c, _ := ctx.Value(attemptKey{}).(*Capture)
	var req Request
	if c != nil {
		req = requestFromEino(input, p.tools, opts)
		c.save(req, p.model)
	}
	msg, err := p.inner.Generate(ctx, input, opts...)
	if c != nil && err == nil && ctx.Err() == nil && msg != nil {
		req.Messages = MessagesForAPI(append(append([]*schema.Message{}, req.Messages...), msg))
		c.save(req, p.model)
	}
	return msg, err
}

func requestFromEino(input []*schema.Message, boundTools []*schema.ToolInfo, opts []model.Option) Request {
	common := model.GetCommonOptions(&model.Options{Tools: boundTools}, opts...)
	impl := model.GetImplSpecificOptions(&einomodel.CallOptions{}, opts...)

	var req Request
	for _, m := range input {
		if m == nil {
			continue
		}
		if m.Role == schema.System && !isBoundaryMessage(m) && len(req.Messages) == 0 {
			req.System = append(req.System, m.Content)
			continue
		}
		req.Messages = append(req.Messages, m)
	}
	if common.MaxTokens != nil && *common.MaxTokens > 0 {
		req.MaxTokens = *common.MaxTokens
	}
	if common.Temperature != nil {
		t := float64(*common.Temperature)
		req.Temperature = &t
	}
	if len(common.Stop) > 0 {
		req.Stop = append([]string(nil), common.Stop...)
	}
	req.Thinking = impl.Thinking

	tools := common.Tools
	if len(tools) == 0 {
		tools = boundTools
	}
	for _, t := range tools {
		if t == nil {
			continue
		}
		ts := ToolSchema{Name: t.Name, Description: t.Desc}
		if t.ParamsOneOf != nil {
			if js, err := t.ParamsOneOf.ToJSONSchema(); err == nil && js != nil {
				if b, err := json.Marshal(js); err == nil {
					var m map[string]any
					if json.Unmarshal(b, &m) == nil {
						ts.InputSchema = m
					}
				}
			}
		}
		req.Tools = append(req.Tools, ts)
	}
	return req
}

func requestToEino(req Request) ([]*schema.Message, []model.Option) {
	msgs := make([]*schema.Message, 0, len(req.System)+len(req.Messages))
	for _, s := range req.System {
		if s != "" {
			msgs = append(msgs, schema.SystemMessage(s))
		}
	}
	msgs = append(msgs, req.Messages...)

	var opts []model.Option
	if req.MaxTokens > 0 {
		opts = append(opts, model.WithMaxTokens(req.MaxTokens))
	}
	if req.Temperature != nil {
		opts = append(opts, model.WithTemperature(float32(*req.Temperature)))
	}
	if len(req.Stop) > 0 {
		opts = append(opts, model.WithStop(req.Stop))
	}
	if req.Thinking != "" {
		opts = append(opts, einomodel.WithThinking(req.Thinking))
	}
	if len(req.Tools) > 0 {
		infos := make([]*schema.ToolInfo, 0, len(req.Tools))
		for _, t := range req.Tools {
			if info, err := einomodel.ToolInfoFromMap(t.Name, t.Description, t.InputSchema); err == nil && info != nil {
				infos = append(infos, info)
			}
		}
		if len(infos) > 0 {
			opts = append(opts, model.WithTools(infos))
		}
	}
	return msgs, opts
}

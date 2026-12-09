package llmrec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/jaykwok/artex/db"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// Compile-time check that *ChatModelRecorder implements Eino's ToolCallingChatModel.
var _ model.ToolCallingChatModel = (*ChatModelRecorder)(nil)

// GetType exposes the model name (or inner component type) for Eino callbacks.RunInfo.
func (r *ChatModelRecorder) GetType() string {
	if r != nil {
		if r.modelName != "" {
			return r.modelName
		}
		if typer, ok := r.inner.(components.Typer); ok {
			if t := typer.GetType(); t != "" {
				return t
			}
		}
	}
	return "ChatModelRecorder"
}

// ChatModelRecorder wraps an Eino model.ToolCallingChatModel to record
// lightweight llm_usage metering on every call and full normalized + raw wire
// llm_records bodies when recording is enabled.
type ChatModelRecorder struct {
	inner           model.ToolCallingChatModel
	pg              *db.DB
	modelName       string
	prof            string
	thinkingType    string
	reasoningEffort string
	enabled         func() bool
	tools           []*schema.ToolInfo
}

// Wrap wraps inner with ARTEX usage metering and raw wire capture.
func Wrap(inner model.ToolCallingChatModel, pg *db.DB, modelName, profName, thinkingType, reasoningEffort string, enabled func() bool) *ChatModelRecorder {
	return WrapChatModel(inner, pg, modelName, profName, thinkingType, reasoningEffort, enabled)
}

// WrapChatModel wraps inner with ARTEX usage metering and raw wire capture.
func WrapChatModel(inner model.ToolCallingChatModel, pg *db.DB, modelName, profName, thinkingType, reasoningEffort string, enabled func() bool) *ChatModelRecorder {
	return &ChatModelRecorder{
		inner:           inner,
		pg:              pg,
		modelName:       modelName,
		prof:            profName,
		thinkingType:    thinkingType,
		reasoningEffort: reasoningEffort,
		enabled:         enabled,
	}
}

// WithTools preserves the recording decorator when Eino binds tool schemas.
func (r *ChatModelRecorder) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	next, err := r.inner.WithTools(tools)
	if err != nil {
		return nil, err
	}
	cp := *r
	cp.inner = next
	if len(tools) > 0 {
		cp.tools = make([]*schema.ToolInfo, len(tools))
		copy(cp.tools, tools)
	} else {
		cp.tools = nil
	}
	return &cp, nil
}

func sessionIDFromContext(ctx context.Context) string {
	return einomodel.SessionIDFrom(ctx)
}

func (r *ChatModelRecorder) resolveAttribution(ctx context.Context) (session, taskID, worker string, expID int64) {
	session = sessionIDFromContext(ctx)
	parsedID, parsedWorker := parseSession(session)
	worker = parsedWorker
	if ov := workerFrom(ctx); ov != "" {
		worker = ov
	}
	expID = db.ParseExpID(parsedID)
	taskID = TaskIDFrom(ctx)
	if taskID == "" {
		taskID = parsedID
	}
	return session, taskID, worker, expID
}

// Generate records one atomic non-streaming Eino model call.
func (r *ChatModelRecorder) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	recordBodies := r.enabled == nil || r.enabled()
	start := time.Now()
	session, taskID, worker, expID := r.resolveAttribution(ctx)

	var (
		reqBody string
		capt    *Capture
	)
	if recordBodies {
		reqBody = r.serializeEinoRequest(input, opts)
		ctx, capt = NewCapture(ctx)
	}

	msg, err := r.inner.Generate(ctx, input, opts...)
	status := "ok"
	if err != nil {
		status = "error"
	}
	var usage einoUsage
	var stopReason, text, thinking string
	if msg != nil {
		text = msg.Content
		thinking = msg.ReasoningContent
		if msg.ResponseMeta != nil {
			stopReason = msg.ResponseMeta.FinishReason
			usage.merge(msg.ResponseMeta.Usage)
		}
	}
	r.recordEinoUsage(taskID, expID, worker, usage, int(time.Since(start).Milliseconds()), status)
	if recordBodies {
		r.recordEinoBody(session, taskID, worker, reqBody, capt, start, text, thinking, usage, stopReason, err)
	}
	return msg, err
}

// Stream wraps inner.Stream, forwarding every chunk transparently while
// recording usage and (when enabled) normalized + raw wire bodies once the
// stream completes, errors, or is closed early by the consumer.
func (r *ChatModelRecorder) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	recordBodies := r.enabled == nil || r.enabled()
	start := time.Now()
	session, taskID, worker, expID := r.resolveAttribution(ctx)

	var (
		reqBody string
		capt    *Capture
	)
	if recordBodies {
		reqBody = r.serializeEinoRequest(input, opts)
		ctx, capt = NewCapture(ctx)
	}

	innerSR, err := r.inner.Stream(ctx, input, opts...)
	if err != nil {
		r.recordEinoUsage(taskID, expID, worker, einoUsage{}, int(time.Since(start).Milliseconds()), "error")
		if recordBodies {
			r.recordEinoBody(session, taskID, worker, reqBody, capt, start, "", "", einoUsage{}, "", err)
		}
		return nil, err
	}

	sr, sw := schema.Pipe[*schema.Message](0)
	go func() {
		defer innerSR.Close()
		defer sw.Close()

		var (
			textBuf     strings.Builder
			thinkingBuf strings.Builder
			usage       einoUsage
			stopReason  string
			once        sync.Once
		)
		finish := func(finalErr error) {
			once.Do(func() {
				status := "ok"
				if finalErr != nil {
					status = "error"
				}
				r.recordEinoUsage(taskID, expID, worker, usage, int(time.Since(start).Milliseconds()), status)
				if recordBodies {
					r.recordEinoBody(session, taskID, worker, reqBody, capt, start, textBuf.String(), thinkingBuf.String(), usage, stopReason, finalErr)
				}
			})
		}

		for {
			chunk, rErr := innerSR.Recv()
			if errors.Is(rErr, io.EOF) {
				finish(ctx.Err())
				return
			}
			if rErr != nil {
				finish(rErr)
				sw.Send(nil, rErr)
				return
			}
			if chunk != nil {
				if recordBodies {
					if chunk.Content != "" {
						textBuf.WriteString(chunk.Content)
					}
					if chunk.ReasoningContent != "" {
						thinkingBuf.WriteString(chunk.ReasoningContent)
					}
				}
				if chunk.ResponseMeta != nil {
					if chunk.ResponseMeta.FinishReason != "" {
						stopReason = chunk.ResponseMeta.FinishReason
					}
					usage.merge(chunk.ResponseMeta.Usage)
				}
			}
			if sw.Send(chunk, nil) {
				// Consumer closed reader early.
				earlyErr := ctx.Err()
				if earlyErr == nil {
					earlyErr = context.Canceled
				}
				finish(earlyErr)
				return
			}
		}
	}()
	return sr, nil
}

type einoUsage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
}

func (u *einoUsage) merge(tu *schema.TokenUsage) {
	if tu == nil {
		return
	}
	if tu.PromptTokens > u.InputTokens {
		u.InputTokens = tu.PromptTokens
	}
	if tu.CompletionTokens > u.OutputTokens {
		u.OutputTokens = tu.CompletionTokens
	}
	if tu.PromptTokenDetails.CachedTokens > u.CacheReadTokens {
		u.CacheReadTokens = tu.PromptTokenDetails.CachedTokens
	}
	if tu.PromptTokenDetails.CacheWriteTokens > u.CacheWriteTokens {
		u.CacheWriteTokens = tu.PromptTokenDetails.CacheWriteTokens
	}
}

func (r *ChatModelRecorder) recordEinoUsage(taskID string, expID int64, worker string, u einoUsage, latencyMs int, status string) {
	if r.pg == nil {
		return
	}
	if r.modelName == "" && u.InputTokens == 0 && u.OutputTokens == 0 && u.CacheReadTokens == 0 && u.CacheWriteTokens == 0 {
		return
	}
	_ = r.pg.InsertLLMUsage(&db.LLMUsage{
		TaskID:        taskID,
		ExplorationID: expID,
		Worker:        worker,
		Model:         r.modelName,
		ProfileName:   r.prof,
		LatencyMs:     latencyMs,
		InputTokens:   u.InputTokens,
		OutputTokens:  u.OutputTokens,
		CacheRead:     u.CacheReadTokens,
		CacheWrite:    u.CacheWriteTokens,
		Status:        status,
	})
}

func (r *ChatModelRecorder) recordEinoBody(session, taskID, worker, reqBody string, capt *Capture, start time.Time, text, thinking string, u einoUsage, stopReason string, callErr error) {
	if r.pg == nil {
		return
	}
	latency := int(time.Since(start).Milliseconds())
	status := "ok"
	errMsg := ""
	if callErr != nil {
		status = "error"
		errMsg = callErr.Error()
	}
	resp := map[string]any{
		"text":        text,
		"stop_reason": stopReason,
		"usage": map[string]int{
			"input_tokens":       u.InputTokens,
			"output_tokens":      u.OutputTokens,
			"cache_read_tokens":  u.CacheReadTokens,
			"cache_write_tokens": u.CacheWriteTokens,
		},
	}
	if thinking != "" {
		resp["thinking"] = thinking
	}
	respBody, _ := json.Marshal(resp)

	_ = r.pg.InsertLLMRecord(&db.LLMRecord{
		SessionID:    session,
		TaskID:       taskID,
		Worker:       worker,
		Model:        r.modelName,
		ProfileName:  r.prof,
		LatencyMs:    latency,
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
		CacheRead:    u.CacheReadTokens,
		CacheWrite:   u.CacheWriteTokens,
		Status:       status,
		Error:        errMsg,
		RequestBody:  reqBody,
		ResponseBody: string(respBody),
		RawRequest:   capt.RawRequest(),
		RawResponse:  capt.RawResponse(),
	})
}

func (r *ChatModelRecorder) serializeEinoRequest(input []*schema.Message, opts []model.Option) string {
	common := model.GetCommonOptions(&model.Options{Tools: r.tools}, opts...)
	impl := model.GetImplSpecificOptions(&einomodel.CallOptions{}, opts...)

	var system []string
	var messages []*schema.Message
	for _, msg := range input {
		if msg == nil {
			continue
		}
		if msg.Role == schema.System && len(messages) == 0 {
			system = append(system, msg.Content)
			continue
		}
		messages = append(messages, redactMessageForRecord(msg))
	}
	m := map[string]any{
		"system":   system,
		"messages": messages,
	}
	if common.MaxTokens != nil && *common.MaxTokens > 0 {
		m["max_tokens"] = *common.MaxTokens
	}
	effType := r.thinkingType
	if impl.Thinking != "" {
		effType = impl.Thinking
	}
	if effType != "" || r.reasoningEffort != "" {
		m["thinking"] = map[string]string{"type": effType, "effort": r.reasoningEffort}
	}
	tools := common.Tools
	if len(tools) == 0 {
		tools = r.tools
	}
	if len(tools) > 0 {
		names := make([]string, len(tools))
		for i, t := range tools {
			names[i] = t.Name
		}
		m["tools"] = names
		m["tools_count"] = len(tools)
	}
	if common.Temperature != nil {
		m["temperature"] = *common.Temperature
	}
	if len(common.Stop) > 0 {
		m["stop"] = common.Stop
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func redactMessageForRecord(msg *schema.Message) *schema.Message {
	if msg == nil || len(msg.UserInputMultiContent) == 0 {
		return msg
	}
	hasB64 := false
	for _, p := range msg.UserInputMultiContent {
		if p.Image != nil && p.Image.Base64Data != nil && *p.Image.Base64Data != "" {
			hasB64 = true
			break
		}
	}
	if !hasB64 {
		return msg
	}
	cp := *msg
	parts := make([]schema.MessageInputPart, len(msg.UserInputMultiContent))
	for i, p := range msg.UserInputMultiContent {
		if p.Image != nil && p.Image.Base64Data != nil && *p.Image.Base64Data != "" {
			mt := p.Image.MIMEType
			if mt == "" {
				mt = "image/jpeg"
			}
			redacted := fmt.Sprintf("<redacted base64 %s, %d chars>", mt, len(*p.Image.Base64Data))
			imgCopy := *p.Image
			imgCopy.Base64Data = &redacted
			p.Image = &imgCopy
		}
		parts[i] = p
	}
	cp.UserInputMultiContent = parts
	return &cp
}

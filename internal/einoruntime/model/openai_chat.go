package model

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/cloudwego/eino/schema"
)

type oaMessage struct {
	Role             string       `json:"role"`
	Content          any          `json:"content,omitempty"`
	ReasoningContent string       `json:"reasoning_content,omitempty"`
	ToolCalls        []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string       `json:"tool_call_id,omitempty"`
}

type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitempty"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type oaThinking struct {
	Type string `json:"type"`
}

type oaStreamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

type oaRequest struct {
	Model               string        `json:"model"`
	Messages            []oaMessage   `json:"messages"`
	Tools               []oaTool      `json:"tools,omitempty"`
	ToolChoice          any           `json:"tool_choice,omitempty"`
	MaxTokens           int           `json:"max_tokens,omitempty"`
	MaxCompletionTokens int           `json:"max_completion_tokens,omitempty"`
	Temperature         *float32      `json:"temperature,omitempty"`
	Stop                []string      `json:"stop,omitempty"`
	Thinking            *oaThinking   `json:"thinking,omitempty"`
	ReasoningEffort     string        `json:"reasoning_effort,omitempty"`
	Stream              bool          `json:"stream"`
	StreamOptions       *oaStreamOpts `json:"stream_options,omitempty"`
}

type oaUsageWire struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (m *ChatModel) openAIChatEndpoint() string {
	return strings.TrimRight(m.cfg.BaseURL, "/") + "/chat/completions"
}

func (m *ChatModel) openAIHeaders() map[string]string {
	h := map[string]string{}
	if m.cfg.APIKey != "" {
		h["Authorization"] = "Bearer " + m.cfg.APIKey
	}
	return h
}

func (m *ChatModel) buildOpenAIChatBody(input []*schema.Message, rc resolvedCall, stream bool) ([]byte, error) {
	sysMsgs, convMsgs := splitLeadingSystem(input)
	var msgs []oaMessage
	if len(sysMsgs) > 0 {
		var parts []string
		for _, sm := range sysMsgs {
			if t := messageText(sm); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			msgs = append(msgs, oaMessage{Role: "system", Content: strings.Join(parts, "\n\n")})
		}
	}
	var pendingToolImages []map[string]any
	flushToolImages := func() {
		if len(pendingToolImages) == 0 {
			return
		}
		parts := make([]map[string]any, 0, len(pendingToolImages)+1)
		parts = append(parts, map[string]any{
			"type": "text",
			"text": "[工具返回的图片内容，请结合上方工具输出直接查看分析]",
		})
		parts = append(parts, pendingToolImages...)
		msgs = append(msgs, oaMessage{Role: "user", Content: parts})
		pendingToolImages = nil
	}

	for _, msg := range convMsgs {
		if msg == nil {
			continue
		}
		if msg.Role != schema.Tool {
			flushToolImages()
		}
		switch msg.Role {
		case schema.System:
			if t := messageText(msg); t != "" {
				msgs = append(msgs, oaMessage{Role: "system", Content: t})
			}
		case schema.User:
			if len(msg.UserInputMultiContent) > 0 {
				var parts []map[string]any
				if msg.Content != "" {
					parts = append(parts, map[string]any{"type": "text", "text": msg.Content})
				}
				for _, p := range msg.UserInputMultiContent {
					switch p.Type {
					case schema.ChatMessagePartTypeText:
						if p.Text != "" {
							parts = append(parts, map[string]any{"type": "text", "text": p.Text})
						}
					case schema.ChatMessagePartTypeImageURL:
						if imgURL := imageDataURL(p.Image); imgURL != "" {
							parts = append(parts, map[string]any{
								"type":      "image_url",
								"image_url": map[string]any{"url": imgURL},
							})
						}
					}
				}
				msgs = append(msgs, oaMessage{Role: "user", Content: parts})
			} else {
				msgs = append(msgs, oaMessage{Role: "user", Content: msg.Content})
			}
		case schema.Tool:
			msgs = append(msgs, oaMessage{
				Role:       "tool",
				ToolCallID: msg.ToolCallID,
				Content:    messageText(msg),
			})
			for _, p := range msg.UserInputMultiContent {
				if p.Type == schema.ChatMessagePartTypeImageURL {
					if imgURL := imageDataURL(p.Image); imgURL != "" {
						pendingToolImages = append(pendingToolImages, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": imgURL},
						})
					}
				}
			}
		case schema.Assistant:
			om := oaMessage{
				Role:             "assistant",
				ReasoningContent: msg.ReasoningContent,
			}
			if msg.Content != "" {
				om.Content = msg.Content
			}
			for _, tc := range msg.ToolCalls {
				var ot oaToolCall
				ot.ID = tc.ID
				ot.Type = "function"
				ot.Function.Name = tc.Function.Name
				ot.Function.Arguments = tc.Function.Arguments
				if ot.Function.Arguments == "" {
					ot.Function.Arguments = "{}"
				}
				om.ToolCalls = append(om.ToolCalls, ot)
			}
			msgs = append(msgs, om)
		}
	}
	flushToolImages()

	req := oaRequest{
		Model:           rc.modelName,
		Messages:        msgs,
		Temperature:     rc.temperature,
		Stop:            rc.stop,
		ReasoningEffort: m.cfg.ReasoningEffort,
		Stream:          stream,
	}
	if stream {
		req.StreamOptions = &oaStreamOpts{IncludeUsage: true}
	}
	if rc.maxTokens > 0 {
		if m.cfg.MaxTokensField == MaxTokensFieldCompletion {
			req.MaxCompletionTokens = rc.maxTokens
		} else {
			req.MaxTokens = rc.maxTokens
		}
	}
	effThinking := m.cfg.ThinkingType
	if rc.thinking != "" {
		effThinking = rc.thinking
	}
	if effThinking != "" {
		req.Thinking = &oaThinking{Type: effThinking}
	}
	if effThinking == "disabled" {
		// Some gateways reject reasoning_effort when thinking is off.
		req.ReasoningEffort = ""
	}
	if len(rc.tools) > 0 {
		req.Tools = make([]oaTool, 0, len(rc.tools))
		for _, t := range rc.tools {
			sm, err := toolInfoToSchemaMap(t)
			if err != nil {
				return nil, err
			}
			var ot oaTool
			ot.Type = "function"
			ot.Function.Name = t.Name
			ot.Function.Description = t.Desc
			ot.Function.Parameters = sm
			req.Tools = append(req.Tools, ot)
		}
	}
	if rc.toolChoice != nil {
		switch *rc.toolChoice {
		case schema.ToolChoiceForbidden:
			req.ToolChoice = "none"
		case schema.ToolChoiceAllowed:
			req.ToolChoice = "auto"
		case schema.ToolChoiceForced:
			if len(rc.allowedTools) == 1 {
				req.ToolChoice = map[string]any{
					"type":     "function",
					"function": map[string]any{"name": rc.allowedTools[0]},
				}
			} else {
				req.ToolChoice = "required"
			}
		}
	}
	return json.Marshal(req)
}

// pickReasoningAlias returns the highest-priority non-empty reasoning field
// across DeepSeek / OpenRouter / vLLM aliases without duplicating echoes.
func pickReasoningAlias(reasoningContent, reasoning, reasoningText string) string {
	if reasoningContent != "" {
		return reasoningContent
	}
	if reasoning != "" {
		return reasoning
	}
	return reasoningText
}

func mapOAUsage(u oaUsageWire) *schema.TokenUsage {
	if u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0 &&
		u.PromptTokensDetails.CachedTokens == 0 && u.CompletionTokensDetails.ReasoningTokens == 0 {
		return nil
	}
	tot := u.TotalTokens
	if tot == 0 {
		tot = u.PromptTokens + u.CompletionTokens
	}
	return &schema.TokenUsage{
		PromptTokens: u.PromptTokens,
		PromptTokenDetails: schema.PromptTokenDetails{
			CachedTokens: u.PromptTokensDetails.CachedTokens,
		},
		CompletionTokens: u.CompletionTokens,
		CompletionTokensDetails: schema.CompletionTokensDetails{
			ReasoningTokens: u.CompletionTokensDetails.ReasoningTokens,
		},
		TotalTokens: tot,
	}
}

func (m *ChatModel) generateOpenAIChat(ctx context.Context, input []*schema.Message, rc resolvedCall) (*schema.Message, error) {
	payload, err := m.buildOpenAIChatBody(input, rc, false)
	if err != nil {
		return nil, err
	}
	maxEmpty := m.cfg.effectiveEmptyRetries()
	var lastMsg *schema.Message
	for attempt := 0; attempt <= maxEmpty; attempt++ {
		msg, err := m.generateOpenAIChatOnce(ctx, payload)
		if err != nil {
			return nil, err
		}
		lastMsg = msg
		if !isEmptyAssistantMessage(msg) || attempt >= maxEmpty {
			return msg, nil
		}
		if err := sleepContext(ctx, retryDelay(attempt, m.cfg.EmptyResponseInterval, "")); err != nil {
			return nil, err
		}
	}
	return lastMsg, nil
}

func (m *ChatModel) generateOpenAIChatOnce(ctx context.Context, payload []byte) (*schema.Message, error) {
	resp, err := m.doJSONRequest(ctx, m.openAIChatEndpoint(), m.openAIHeaders(), payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("openai: read response: %w", err)
	}
	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string `json:"content"`
				Refusal          string `json:"refusal"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
				ReasoningText    string `json:"reasoning_text"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage oaUsageWire `json:"usage"`
		Error *struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("openai: decode response: %w", err)
	}
	if parsed.Error != nil {
		return nil, &APIError{Provider: "openai", Body: parsed.Error.Message}
	}
	msg := &schema.Message{Role: schema.Assistant}
	var finish string
	if len(parsed.Choices) > 0 {
		ch := parsed.Choices[0]
		finish = ch.FinishReason
		msg.Content = ch.Message.Content
		if strings.TrimSpace(msg.Content) == "" && ch.Message.Refusal != "" {
			msg.Content = ch.Message.Refusal
		}
		msg.ReasoningContent = pickReasoningAlias(
			ch.Message.ReasoningContent,
			ch.Message.Reasoning,
			ch.Message.ReasoningText,
		)
		for i, tc := range ch.Message.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{
				Index: intPtr(i),
				ID:    tc.ID,
				Type:  "function",
				Function: schema.FunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}
	}
	msg.ResponseMeta = &schema.ResponseMeta{
		FinishReason: finish,
		Usage:        mapOAUsage(parsed.Usage),
	}
	return msg, nil
}

func (m *ChatModel) streamOpenAIChat(ctx context.Context, input []*schema.Message, rc resolvedCall) (*schema.StreamReader[*schema.Message], error) {
	payload, err := m.buildOpenAIChatBody(input, rc, true)
	if err != nil {
		return nil, err
	}
	resp, err := m.doJSONRequest(ctx, m.openAIChatEndpoint(), m.openAIHeaders(), payload)
	if err != nil {
		return nil, err
	}

	sr, sw := schema.Pipe[*schema.Message](16)
	go func() {
		defer sw.Close()
		maxEmpty := m.cfg.effectiveEmptyRetries()
		curResp := resp

		for attempt := 0; attempt <= maxEmpty; attempt++ {
			hasOutput, deferredMeta, readErr := streamOpenAIChatBody(ctx, curResp.Body, sw)
			_ = curResp.Body.Close()
			if readErr != nil {
				if readErr != context.Canceled {
					sw.Send(nil, readErr)
				}
				return
			}
			if hasOutput {
				return
			}
			if attempt >= maxEmpty {
				for _, mChunk := range deferredMeta {
					if sw.Send(mChunk, nil) {
						return
					}
				}
				return
			}
			if err := sleepContext(ctx, retryDelay(attempt, m.cfg.EmptyResponseInterval, "")); err != nil {
				sw.Send(nil, err)
				return
			}
			nextResp, err := m.doJSONRequest(ctx, m.openAIChatEndpoint(), m.openAIHeaders(), payload)
			if err != nil {
				sw.Send(nil, err)
				return
			}
			curResp = nextResp
		}
	}()
	return sr, nil
}

func streamOpenAIChatBody(ctx context.Context, body io.Reader, sw *schema.StreamWriter[*schema.Message]) (bool, []*schema.Message, error) {
	var (
		hasOutput    bool
		deferredMeta []*schema.Message
	)
	err := readSSE(body, func(ev sseEvent) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.TrimSpace(ev.Data) == "[DONE]" {
			return nil
		}
		var frame struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content          string `json:"content"`
					Refusal          string `json:"refusal"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ReasoningText    string `json:"reasoning_text"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *oaUsageWire `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(ev.Data), &frame); err != nil {
			return nil
		}
		if frame.Error != nil {
			return &APIError{Provider: "openai", Body: frame.Error.Message}
		}

		msg := &schema.Message{Role: schema.Assistant}
		var finish string
		if len(frame.Choices) > 0 {
			ch := frame.Choices[0]
			finish = ch.FinishReason
			msg.Content = ch.Delta.Content
			if msg.Content == "" && ch.Delta.Refusal != "" {
				msg.Content = ch.Delta.Refusal
			}
			msg.ReasoningContent = pickReasoningAlias(
				ch.Delta.ReasoningContent,
				ch.Delta.Reasoning,
				ch.Delta.ReasoningText,
			)
			for _, tc := range ch.Delta.ToolCalls {
				tType := tc.Type
				if tType == "" && tc.ID != "" {
					tType = "function"
				}
				msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{
					Index: intPtr(tc.Index),
					ID:    tc.ID,
					Type:  tType,
					Function: schema.FunctionCall{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				})
			}
		}
		var usage *schema.TokenUsage
		if frame.Usage != nil {
			usage = mapOAUsage(*frame.Usage)
		}
		if finish != "" || usage != nil {
			msg.ResponseMeta = &schema.ResponseMeta{
				FinishReason: finish,
				Usage:        usage,
			}
		}

		substantive := msg.Content != "" || msg.ReasoningContent != "" || len(msg.ToolCalls) > 0
		if !substantive && msg.ResponseMeta == nil {
			return nil
		}
		if substantive {
			if !hasOutput {
				hasOutput = true
				for _, prev := range deferredMeta {
					if sw.Send(prev, nil) {
						return context.Canceled
					}
				}
				deferredMeta = nil
			}
			if sw.Send(msg, nil) {
				return context.Canceled
			}
			return nil
		}
		if !hasOutput {
			deferredMeta = append(deferredMeta, msg)
			return nil
		}
		if sw.Send(msg, nil) {
			return context.Canceled
		}
		return nil
	})
	return hasOutput, deferredMeta, err
}

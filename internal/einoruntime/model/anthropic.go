package model

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/cloudwego/eino/schema"
)

type anthropicCacheControl struct {
	Type string `json:"type"`
}

type anthropicSystemBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicContentBlock struct {
	Type      string                 `json:"type"`
	Text      string                 `json:"text,omitempty"`
	Thinking  string                 `json:"thinking,omitempty"`
	Signature string                 `json:"signature,omitempty"`
	ID        string                 `json:"id,omitempty"`
	Name      string                 `json:"name,omitempty"`
	Input     json.RawMessage        `json:"input,omitempty"`
	ToolUseID string                 `json:"tool_use_id,omitempty"`
	Content   any                    `json:"content,omitempty"`
	IsError   bool                   `json:"is_error,omitempty"`
	Source    *anthropicImageSource  `json:"source,omitempty"`
	CacheCtrl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  map[string]any         `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicThinking struct {
	Type string `json:"type"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort"`
}

type anthropicRequest struct {
	Model         string                 `json:"model"`
	System        []anthropicSystemBlock `json:"system,omitempty"`
	Messages      []anthropicMessage     `json:"messages"`
	Tools         []anthropicTool        `json:"tools,omitempty"`
	ToolChoice    map[string]any         `json:"tool_choice,omitempty"`
	MaxTokens     int                    `json:"max_tokens"`
	Temperature   *float32               `json:"temperature,omitempty"`
	StopSequences []string               `json:"stop_sequences,omitempty"`
	Thinking      *anthropicThinking     `json:"thinking,omitempty"`
	OutputConfig  *anthropicOutputConfig `json:"output_config,omitempty"`
	Stream        bool                   `json:"stream"`
}

func (m *ChatModel) anthropicEndpoint() string {
	base := strings.TrimRight(m.cfg.BaseURL, "/")
	if strings.HasSuffix(base, "/v1") {
		return base + "/messages"
	}
	return base + "/v1/messages"
}

func (m *ChatModel) anthropicHeaders() map[string]string {
	h := map[string]string{
		"anthropic-version": m.cfg.APIVersion,
	}
	if m.cfg.APIKey != "" {
		h["x-api-key"] = m.cfg.APIKey
	}
	return h
}

func (m *ChatModel) buildAnthropicBody(input []*schema.Message, rc resolvedCall, stream bool) ([]byte, error) {
	sysMsgs, convMsgs := splitLeadingSystem(input)

	// Effective thinking mode: per-call override wins over config.
	thinkingType := m.cfg.ThinkingType
	thinkingEnabled := thinkingType != "" && thinkingType != "disabled"
	if rc.thinking != "" {
		thinkingType = rc.thinking
		thinkingEnabled = rc.thinking == "enabled"
	}

	systemBlocks := buildAnthropicSystemBlocks(sysMsgs, rc.dynamicBoundary)
	messages := buildAnthropicMessages(convMsgs, thinkingEnabled)

	maxTok := rc.maxTokens
	if maxTok <= 0 {
		maxTok = 8192
	}
	req := anthropicRequest{
		Model:         rc.modelName,
		System:        systemBlocks,
		Messages:      messages,
		MaxTokens:     maxTok,
		Temperature:   rc.temperature,
		StopSequences: rc.stop,
		Stream:        stream,
	}
	if len(rc.tools) > 0 {
		req.Tools = make([]anthropicTool, 0, len(rc.tools))
		for _, t := range rc.tools {
			sm, err := toolInfoToSchemaMap(t)
			if err != nil {
				return nil, err
			}
			req.Tools = append(req.Tools, anthropicTool{
				Name:        t.Name,
				Description: t.Desc,
				InputSchema: sm,
			})
		}
		// Breakpoint #1: cache the tool definitions prefix (shared across turns).
		req.Tools[len(req.Tools)-1].CacheControl = &anthropicCacheControl{Type: "ephemeral"}
	}
	if rc.toolChoice != nil {
		switch *rc.toolChoice {
		case schema.ToolChoiceForbidden:
			req.ToolChoice = map[string]any{"type": "none"}
		case schema.ToolChoiceAllowed:
			req.ToolChoice = map[string]any{"type": "auto"}
		case schema.ToolChoiceForced:
			if len(rc.allowedTools) == 1 {
				req.ToolChoice = map[string]any{"type": "tool", "name": rc.allowedTools[0]}
			} else {
				req.ToolChoice = map[string]any{"type": "any"}
			}
		}
	}
	if thinkingType != "" {
		req.Thinking = &anthropicThinking{Type: thinkingType}
	}
	if m.cfg.ReasoningEffort != "" {
		req.OutputConfig = &anthropicOutputConfig{Effort: m.cfg.ReasoningEffort}
	}
	return json.Marshal(req)
}

func buildAnthropicSystemBlocks(sysMsgs []*schema.Message, boundary int) []anthropicSystemBlock {
	var blocks []anthropicSystemBlock
	for _, sm := range sysMsgs {
		text := messageText(sm)
		if text == "" {
			continue
		}
		blocks = append(blocks, anthropicSystemBlock{Type: "text", Text: text})
	}
	if len(blocks) == 0 {
		return nil
	}
	// Cache the static system prompt even when there is no dynamic tail. Without
	// this, agents with no deferred tools (boundary == 0) never send any
	// cache_control breakpoint and Anthropic prompt caching is silently off.
	idx := len(blocks) - 1
	if boundary > 0 && boundary-1 < len(blocks) {
		idx = boundary - 1
	}
	if blocks[idx].CacheControl == nil {
		blocks[idx].CacheControl = &anthropicCacheControl{Type: "ephemeral"}
	}
	return blocks
}

func buildAnthropicMessages(msgs []*schema.Message, thinkingEnabled bool) []anthropicMessage {
	var out []anthropicMessage
	appendBlocks := func(role string, blocks []anthropicContentBlock) {
		if len(blocks) == 0 {
			return
		}
		if len(out) > 0 && out[len(out)-1].Role == role {
			out[len(out)-1].Content = append(out[len(out)-1].Content, blocks...)
			return
		}
		out = append(out, anthropicMessage{Role: role, Content: blocks})
	}

	for _, msg := range msgs {
		if msg == nil {
			continue
		}
		switch msg.Role {
		case schema.System:
			if text := messageText(msg); text != "" {
				appendBlocks("user", []anthropicContentBlock{{Type: "text", Text: text}})
			}
		case schema.User:
			blocks := anthropicPartsFromMessage(msg)
			appendBlocks("user", blocks)
		case schema.Tool:
			blk := anthropicContentBlock{
				Type:      "tool_result",
				ToolUseID: msg.ToolCallID,
			}
			if hasImageParts(msg) {
				blk.Content = anthropicPartsFromMessage(msg)
			} else {
				blk.Content = messageText(msg)
			}
			if msg.Extra != nil {
				if isErr, ok := msg.Extra["is_error"].(bool); ok {
					blk.IsError = isErr
				}
			}
			appendBlocks("user", []anthropicContentBlock{blk})
		case schema.Assistant:
			var blocks []anthropicContentBlock
			// Anthropic rejects unsigned thinking blocks with HTTP 400 (e.g. after
			// cross-provider failover from OpenAI/DeepSeek). Only replay thinking
			// blocks that carry a valid Anthropic signature.
			if thinkingEnabled && msg.ReasoningContent != "" && ThinkingSignature(msg) != "" {
				blocks = append(blocks, anthropicContentBlock{
					Type:      "thinking",
					Thinking:  msg.ReasoningContent,
					Signature: ThinkingSignature(msg),
				})
			}
			if msg.Content != "" {
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: msg.Content})
			}
			for _, tc := range msg.ToolCalls {
				rawIn := json.RawMessage(`{}`)
				if args := strings.TrimSpace(tc.Function.Arguments); args != "" && json.Valid([]byte(args)) {
					rawIn = json.RawMessage(args)
				}
				blocks = append(blocks, anthropicContentBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  tc.Function.Name,
					Input: rawIn,
				})
			}
			appendBlocks("assistant", blocks)
		}
	}
	// Breakpoint #3: sliding conversation-tail breakpoint so multi-turn histories
	// reuse the cached prefix instead of paying uncached O(N^2) input cost.
	// Thinking blocks cannot carry cache_control, so scan backward for the last
	// cacheable content block.
	for i := len(out) - 1; i >= 0; i-- {
		marked := false
		for j := len(out[i].Content) - 1; j >= 0; j-- {
			tp := out[i].Content[j].Type
			if tp == "thinking" || tp == "redacted_thinking" {
				continue
			}
			if out[i].Content[j].CacheCtrl == nil {
				out[i].Content[j].CacheCtrl = &anthropicCacheControl{Type: "ephemeral"}
			}
			marked = true
			break
		}
		if marked {
			break
		}
	}
	return out
}

type anthropicUsageWire struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

func (m *ChatModel) generateAnthropic(ctx context.Context, input []*schema.Message, rc resolvedCall) (*schema.Message, error) {
	payload, err := m.buildAnthropicBody(input, rc, false)
	if err != nil {
		return nil, err
	}
	resp, err := m.doJSONRequest(ctx, m.anthropicEndpoint(), m.anthropicHeaders(), payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("anthropic: read response: %w", err)
	}
	var parsed struct {
		Content []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Thinking  string          `json:"thinking"`
			Signature string          `json:"signature"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string             `json:"stop_reason"`
		Usage      anthropicUsageWire `json:"usage"`
		Error      *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("anthropic: decode response: %w", err)
	}
	if parsed.Error != nil {
		return nil, &APIError{Provider: "anthropic", Body: parsed.Error.Type + ": " + parsed.Error.Message}
	}

	msg := &schema.Message{Role: schema.Assistant}
	var textBuf, thinkBuf, sigBuf strings.Builder
	for _, b := range parsed.Content {
		switch b.Type {
		case "text":
			textBuf.WriteString(b.Text)
		case "thinking":
			thinkBuf.WriteString(b.Thinking)
			if b.Signature != "" {
				sigBuf.WriteString(b.Signature)
			}
		case "tool_use":
			idx := len(msg.ToolCalls)
			args := "{}"
			if len(b.Input) > 0 {
				args = string(b.Input)
			}
			msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{
				Index: intPtr(idx),
				ID:    b.ID,
				Type:  "function",
				Function: schema.FunctionCall{
					Name:      b.Name,
					Arguments: args,
				},
			})
		}
	}
	msg.Content = textBuf.String()
	msg.ReasoningContent = thinkBuf.String()
	if sigBuf.Len() > 0 {
		SetThinkingSignature(msg, sigBuf.String())
	}
	// Anthropic's input_tokens EXCLUDES cache reads/writes. Eino's PromptTokens is
	// the full prompt size, so fold both cache buckets back in (the UI derives its
	// cache hit rate from cached/prompt).
	promptTokens := parsed.Usage.InputTokens + parsed.Usage.CacheReadInputTokens + parsed.Usage.CacheCreationInputTokens
	msg.ResponseMeta = &schema.ResponseMeta{
		FinishReason: mapAnthropicStopReason(parsed.StopReason),
		Usage: &schema.TokenUsage{
			PromptTokens: promptTokens,
			PromptTokenDetails: schema.PromptTokenDetails{
				CachedTokens:     parsed.Usage.CacheReadInputTokens,
				CacheWriteTokens: parsed.Usage.CacheCreationInputTokens,
			},
			CompletionTokens: parsed.Usage.OutputTokens,
			TotalTokens:      promptTokens + parsed.Usage.OutputTokens,
		},
	}
	return msg, nil
}

func (m *ChatModel) streamAnthropic(ctx context.Context, input []*schema.Message, rc resolvedCall) (*schema.StreamReader[*schema.Message], error) {
	payload, err := m.buildAnthropicBody(input, rc, true)
	if err != nil {
		return nil, err
	}
	resp, err := m.doJSONRequest(ctx, m.anthropicEndpoint(), m.anthropicHeaders(), payload)
	if err != nil {
		return nil, err
	}

	sr, sw := schema.Pipe[*schema.Message](16)
	go func() {
		defer resp.Body.Close()
		defer sw.Close()

		var (
			usage          schema.TokenUsage
			inputBase      int // Anthropic input_tokens excluding cache reads/writes
			blockToToolIdx = map[int]int{}
			nextToolIdx    int
		)

		readErr := readSSE(resp.Body, func(ev sseEvent) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var frame struct {
				Type    string `json:"type"`
				Index   int    `json:"index"`
				Message *struct {
					Usage anthropicUsageWire `json:"usage"`
				} `json:"message"`
				ContentBlock *struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block"`
				Delta *struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					Signature   string `json:"signature"`
					PartialJSON string `json:"partial_json"`
					StopReason  string `json:"stop_reason"`
				} `json:"delta"`
				Usage *anthropicUsageWire `json:"usage"`
				Error *struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &frame); err != nil {
				return nil
			}
			evType := frame.Type
			if evType == "" {
				evType = ev.Event
			}
			switch evType {
			case "error":
				msg := ev.Data
				if frame.Error != nil {
					msg = frame.Error.Type + ": " + frame.Error.Message
				}
				return &APIError{Provider: "anthropic", Body: msg}
			case "message_start":
				if frame.Message != nil {
					u := frame.Message.Usage
					inputBase = u.InputTokens
					usage.PromptTokenDetails.CachedTokens = u.CacheReadInputTokens
					usage.PromptTokenDetails.CacheWriteTokens = u.CacheCreationInputTokens
					usage.PromptTokens = inputBase + u.CacheReadInputTokens + u.CacheCreationInputTokens
					usage.CompletionTokens = u.OutputTokens
					usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
					uCopy := usage
					if sw.Send(&schema.Message{
						Role:         schema.Assistant,
						ResponseMeta: &schema.ResponseMeta{Usage: &uCopy},
					}, nil) {
						return context.Canceled
					}
				}
			case "content_block_start":
				if frame.ContentBlock != nil && frame.ContentBlock.Type == "tool_use" {
					tIdx := nextToolIdx
					nextToolIdx++
					blockToToolIdx[frame.Index] = tIdx
					if sw.Send(&schema.Message{
						Role: schema.Assistant,
						ToolCalls: []schema.ToolCall{{
							Index: intPtr(tIdx),
							ID:    frame.ContentBlock.ID,
							Type:  "function",
							Function: schema.FunctionCall{
								Name: frame.ContentBlock.Name,
							},
						}},
					}, nil) {
						return context.Canceled
					}
				}
			case "content_block_delta":
				if frame.Delta == nil {
					return nil
				}
				switch frame.Delta.Type {
				case "text_delta":
					if frame.Delta.Text != "" {
						if sw.Send(&schema.Message{Role: schema.Assistant, Content: frame.Delta.Text}, nil) {
							return context.Canceled
						}
					}
				case "thinking_delta":
					if frame.Delta.Thinking != "" {
						if sw.Send(&schema.Message{Role: schema.Assistant, ReasoningContent: frame.Delta.Thinking}, nil) {
							return context.Canceled
						}
					}
				case "signature_delta":
					if frame.Delta.Signature != "" {
						chunk := &schema.Message{Role: schema.Assistant}
						SetThinkingSignature(chunk, frame.Delta.Signature)
						if sw.Send(chunk, nil) {
							return context.Canceled
						}
					}
				case "input_json_delta":
					if tIdx, ok := blockToToolIdx[frame.Index]; ok && frame.Delta.PartialJSON != "" {
						if sw.Send(&schema.Message{
							Role: schema.Assistant,
							ToolCalls: []schema.ToolCall{{
								Index: intPtr(tIdx),
								Function: schema.FunctionCall{
									Arguments: frame.Delta.PartialJSON,
								},
							}},
						}, nil) {
							return context.Canceled
						}
					}
				}
			case "message_delta":
				if frame.Usage != nil {
					if frame.Usage.InputTokens > 0 {
						inputBase = frame.Usage.InputTokens
					}
					if frame.Usage.CacheReadInputTokens > 0 {
						usage.PromptTokenDetails.CachedTokens = frame.Usage.CacheReadInputTokens
					}
					if frame.Usage.CacheCreationInputTokens > 0 {
						usage.PromptTokenDetails.CacheWriteTokens = frame.Usage.CacheCreationInputTokens
					}
					if frame.Usage.OutputTokens > 0 {
						usage.CompletionTokens = frame.Usage.OutputTokens
					}
					usage.PromptTokens = inputBase + usage.PromptTokenDetails.CachedTokens + usage.PromptTokenDetails.CacheWriteTokens
					usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
				}
				stopReason := ""
				if frame.Delta != nil && frame.Delta.StopReason != "" {
					stopReason = mapAnthropicStopReason(frame.Delta.StopReason)
				}
				uCopy := usage
				if sw.Send(&schema.Message{
					Role: schema.Assistant,
					ResponseMeta: &schema.ResponseMeta{
						FinishReason: stopReason,
						Usage:        &uCopy,
					},
				}, nil) {
					return context.Canceled
				}
			}
			return nil
		})
		if readErr != nil && readErr != context.Canceled {
			sw.Send(nil, readErr)
		}
	}()
	return sr, nil
}

func anthropicPartsFromMessage(msg *schema.Message) []anthropicContentBlock {
	var blocks []anthropicContentBlock
	if msg == nil {
		return nil
	}
	if len(msg.UserInputMultiContent) > 0 {
		if msg.Content != "" {
			blocks = append(blocks, anthropicContentBlock{Type: "text", Text: msg.Content})
		}
		for _, p := range msg.UserInputMultiContent {
			switch p.Type {
			case schema.ChatMessagePartTypeText:
				if p.Text != "" {
					blocks = append(blocks, anthropicContentBlock{Type: "text", Text: p.Text})
				}
			case schema.ChatMessagePartTypeImageURL:
				if p.Image != nil {
					if p.Image.Base64Data != nil && *p.Image.Base64Data != "" {
						mt := p.Image.MIMEType
						if mt == "" {
							mt = "image/jpeg"
						}
						blocks = append(blocks, anthropicContentBlock{
							Type:   "image",
							Source: &anthropicImageSource{Type: "base64", MediaType: mt, Data: *p.Image.Base64Data},
						})
					} else if p.Image.URL != nil && *p.Image.URL != "" {
						blocks = append(blocks, anthropicContentBlock{
							Type:   "image",
							Source: &anthropicImageSource{Type: "url", URL: *p.Image.URL},
						})
					}
				}
			}
		}
		return blocks
	}
	if msg.Content != "" {
		blocks = append(blocks, anthropicContentBlock{Type: "text", Text: msg.Content})
	}
	return blocks
}

func mapAnthropicStopReason(sr string) string {
	switch sr {
	case "end_turn":
		return "stop"
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	default:
		return sr
	}
}

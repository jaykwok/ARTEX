package model

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/cloudwego/eino/schema"
)

type oaiRespReasoning struct {
	Effort string `json:"effort"`
}

type oaiRespTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

type oaiRespRequest struct {
	Model           string            `json:"model"`
	Instructions    string            `json:"instructions,omitempty"`
	Input           []any             `json:"input"`
	Tools           []oaiRespTool     `json:"tools,omitempty"`
	ToolChoice      any               `json:"tool_choice,omitempty"`
	MaxOutputTokens int               `json:"max_output_tokens,omitempty"`
	Temperature     *float32          `json:"temperature,omitempty"`
	Reasoning       *oaiRespReasoning `json:"reasoning,omitempty"`
	Store           bool              `json:"store"`
	Stream          bool              `json:"stream"`
}

type oaiRespUsageWire struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func mapOAIRespUsage(u *oaiRespUsageWire) *schema.TokenUsage {
	if u == nil {
		return nil
	}
	if u.InputTokens == 0 && u.OutputTokens == 0 && u.TotalTokens == 0 &&
		u.InputTokensDetails.CachedTokens == 0 && u.OutputTokensDetails.ReasoningTokens == 0 {
		return nil
	}
	tot := u.TotalTokens
	if tot == 0 {
		tot = u.InputTokens + u.OutputTokens
	}
	return &schema.TokenUsage{
		PromptTokens: u.InputTokens,
		PromptTokenDetails: schema.PromptTokenDetails{
			CachedTokens: u.InputTokensDetails.CachedTokens,
		},
		CompletionTokens: u.OutputTokens,
		CompletionTokensDetails: schema.CompletionTokensDetails{
			ReasoningTokens: u.OutputTokensDetails.ReasoningTokens,
		},
		TotalTokens: tot,
	}
}

func (m *ChatModel) openAIResponsesEndpoint() string {
	return strings.TrimRight(m.cfg.BaseURL, "/") + "/responses"
}

func (m *ChatModel) buildOpenAIResponsesBody(input []*schema.Message, rc resolvedCall, stream bool) ([]byte, error) {
	sysMsgs, convMsgs := splitLeadingSystem(input)
	var instructions string
	if len(sysMsgs) > 0 {
		var parts []string
		for _, sm := range sysMsgs {
			if t := messageText(sm); t != "" {
				parts = append(parts, t)
			}
		}
		instructions = strings.Join(parts, "\n\n")
	}

	var items []any
	for _, msg := range convMsgs {
		if msg == nil {
			continue
		}
		switch msg.Role {
		case schema.System:
			if t := messageText(msg); t != "" {
				items = append(items, map[string]any{
					"type": "message",
					"role": "developer",
					"content": []map[string]any{
						{"type": "input_text", "text": t},
					},
				})
			}
		case schema.User:
			content := openAIRespPartsFromMessage(msg)
			if len(content) > 0 {
				items = append(items, map[string]any{
					"type":    "message",
					"role":    "user",
					"content": content,
				})
			}
		case schema.Assistant:
			if msg.Content != "" {
				items = append(items, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{
						{"type": "output_text", "text": msg.Content},
					},
				})
			}
			for _, tc := range msg.ToolCalls {
				args := tc.Function.Arguments
				if args == "" {
					args = "{}"
				}
				items = append(items, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": args,
				})
			}
		case schema.Tool:
			var output any = messageText(msg)
			if hasImageParts(msg) {
				output = openAIRespPartsFromMessage(msg)
			}
			items = append(items, map[string]any{
				"type":    "function_call_output",
				"call_id": msg.ToolCallID,
				"output":  output,
			})
		}
	}

	req := oaiRespRequest{
		Model:           rc.modelName,
		Instructions:    instructions,
		Input:           items,
		MaxOutputTokens: rc.maxTokens,
		Temperature:     rc.temperature,
		Store:           false, // do not retain responses server-side
		Stream:          stream,
	}
	if m.cfg.ReasoningEffort != "" && rc.thinking != "disabled" {
		req.Reasoning = &oaiRespReasoning{Effort: m.cfg.ReasoningEffort}
	}
	if len(rc.tools) > 0 {
		req.Tools = make([]oaiRespTool, 0, len(rc.tools))
		for _, t := range rc.tools {
			sm, err := toolInfoToSchemaMap(t)
			if err != nil {
				return nil, err
			}
			req.Tools = append(req.Tools, oaiRespTool{
				Type:        "function",
				Name:        t.Name,
				Description: t.Desc,
				Parameters:  sm,
			})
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
				req.ToolChoice = map[string]any{"type": "function", "name": rc.allowedTools[0]}
			} else {
				req.ToolChoice = "required"
			}
		}
	}
	return json.Marshal(req)
}

func (m *ChatModel) generateOpenAIResponses(ctx context.Context, input []*schema.Message, rc resolvedCall) (*schema.Message, error) {
	payload, err := m.buildOpenAIResponsesBody(input, rc, false)
	if err != nil {
		return nil, err
	}
	resp, err := m.doJSONRequest(ctx, m.openAIResponsesEndpoint(), m.openAIHeaders(), payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("openai-responses: read response: %w", err)
	}
	var parsed struct {
		Status string `json:"status"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Output []struct {
			Type    string `json:"type"`
			CallID  string `json:"call_id"`
			ID      string `json:"id"`
			Name    string `json:"name"`
			Args    string `json:"arguments"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Summary []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"summary"`
		} `json:"output"`
		Usage *oaiRespUsageWire `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("openai-responses: decode response: %w", err)
	}
	if parsed.Error != nil {
		return nil, &APIError{Provider: "openai-responses", Body: parsed.Error.Code + ": " + parsed.Error.Message}
	}

	msg := &schema.Message{Role: schema.Assistant}
	var textBuf, reasonBuf strings.Builder
	for _, item := range parsed.Output {
		switch item.Type {
		case "message":
			for _, c := range item.Content {
				if (c.Type == "output_text" || c.Type == "text") && c.Text != "" {
					textBuf.WriteString(c.Text)
				}
			}
		case "reasoning":
			for _, s := range item.Summary {
				if s.Text != "" {
					reasonBuf.WriteString(s.Text)
				}
			}
			for _, c := range item.Content {
				if c.Text != "" {
					reasonBuf.WriteString(c.Text)
				}
			}
		case "function_call":
			idx := len(msg.ToolCalls)
			callID := item.CallID
			if callID == "" {
				callID = item.ID
			}
			msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{
				Index: intPtr(idx),
				ID:    callID,
				Type:  "function",
				Function: schema.FunctionCall{
					Name:      item.Name,
					Arguments: item.Args,
				},
			})
		}
	}
	msg.Content = textBuf.String()
	msg.ReasoningContent = reasonBuf.String()

	finish := "stop"
	if parsed.Status == "incomplete" && parsed.IncompleteDetails != nil && parsed.IncompleteDetails.Reason == "max_output_tokens" {
		finish = "length"
	} else if len(msg.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	msg.ResponseMeta = &schema.ResponseMeta{
		FinishReason: finish,
		Usage:        mapOAIRespUsage(parsed.Usage),
	}
	return msg, nil
}

func (m *ChatModel) streamOpenAIResponses(ctx context.Context, input []*schema.Message, rc resolvedCall) (*schema.StreamReader[*schema.Message], error) {
	payload, err := m.buildOpenAIResponsesBody(input, rc, true)
	if err != nil {
		return nil, err
	}
	resp, err := m.doJSONRequest(ctx, m.openAIResponsesEndpoint(), m.openAIHeaders(), payload)
	if err != nil {
		return nil, err
	}

	sr, sw := schema.Pipe[*schema.Message](16)
	go func() {
		defer resp.Body.Close()
		defer sw.Close()

		var (
			outputToToolIdx = map[int]int{}
			nextToolIdx     int
			sawToolCall     bool
		)
		readErr := readSSE(resp.Body, func(ev sseEvent) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if ev.Data == "[DONE]" {
				return nil
			}
			var frame struct {
				Type        string `json:"type"`
				OutputIndex int    `json:"output_index"`
				Delta       string `json:"delta"`
				Item        *struct {
					Type   string `json:"type"`
					ID     string `json:"id"`
					CallID string `json:"call_id"`
					Name   string `json:"name"`
				} `json:"item"`
				Response *struct {
					Status            string            `json:"status"`
					Usage             *oaiRespUsageWire `json:"usage"`
					IncompleteDetails *struct {
						Reason string `json:"reason"`
					} `json:"incomplete_details"`
					Error *struct {
						Code    string `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
				} `json:"response"`
				Error *struct {
					Code    string `json:"code"`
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
					msg = frame.Error.Code + ": " + frame.Error.Message
				}
				return &APIError{Provider: "openai-responses", Body: msg}
			case "response.failed":
				msg := ev.Data
				if frame.Response != nil && frame.Response.Error != nil {
					msg = frame.Response.Error.Code + ": " + frame.Response.Error.Message
				}
				return &APIError{Provider: "openai-responses", Body: msg}
			case "response.output_text.delta":
				if frame.Delta != "" {
					if sw.Send(&schema.Message{Role: schema.Assistant, Content: frame.Delta}, nil) {
						return context.Canceled
					}
				}
			case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
				if frame.Delta != "" {
					if sw.Send(&schema.Message{Role: schema.Assistant, ReasoningContent: frame.Delta}, nil) {
						return context.Canceled
					}
				}
			case "response.output_item.added":
				if frame.Item != nil && frame.Item.Type == "function_call" {
					tIdx := nextToolIdx
					nextToolIdx++
					outputToToolIdx[frame.OutputIndex] = tIdx
					sawToolCall = true
					callID := frame.Item.CallID
					if callID == "" {
						callID = frame.Item.ID
					}
					if sw.Send(&schema.Message{
						Role: schema.Assistant,
						ToolCalls: []schema.ToolCall{{
							Index: intPtr(tIdx),
							ID:    callID,
							Type:  "function",
							Function: schema.FunctionCall{
								Name: frame.Item.Name,
							},
						}},
					}, nil) {
						return context.Canceled
					}
				}
			case "response.function_call_arguments.delta":
				if tIdx, ok := outputToToolIdx[frame.OutputIndex]; ok && frame.Delta != "" {
					if sw.Send(&schema.Message{
						Role: schema.Assistant,
						ToolCalls: []schema.ToolCall{{
							Index: intPtr(tIdx),
							Function: schema.FunctionCall{
								Arguments: frame.Delta,
							},
						}},
					}, nil) {
						return context.Canceled
					}
				}
			case "response.completed", "response.incomplete":
				finish := "stop"
				if evType == "response.incomplete" || (frame.Response != nil && frame.Response.IncompleteDetails != nil && frame.Response.IncompleteDetails.Reason == "max_output_tokens") {
					finish = "length"
				} else if sawToolCall {
					finish = "tool_calls"
				}
				var usage *schema.TokenUsage
				if frame.Response != nil {
					usage = mapOAIRespUsage(frame.Response.Usage)
				}
				if sw.Send(&schema.Message{
					Role: schema.Assistant,
					ResponseMeta: &schema.ResponseMeta{
						FinishReason: finish,
						Usage:        usage,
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

func openAIRespPartsFromMessage(msg *schema.Message) []map[string]any {
	if msg == nil {
		return nil
	}
	var content []map[string]any
	if len(msg.UserInputMultiContent) > 0 {
		if msg.Content != "" {
			content = append(content, map[string]any{"type": "input_text", "text": msg.Content})
		}
		for _, p := range msg.UserInputMultiContent {
			switch p.Type {
			case schema.ChatMessagePartTypeText:
				if p.Text != "" {
					content = append(content, map[string]any{"type": "input_text", "text": p.Text})
				}
			case schema.ChatMessagePartTypeImageURL:
				if imgURL := imageDataURL(p.Image); imgURL != "" {
					content = append(content, map[string]any{"type": "input_image", "image_url": imgURL})
				}
			}
		}
		return content
	}
	if msg.Content != "" {
		content = append(content, map[string]any{"type": "input_text", "text": msg.Content})
	}
	return content
}

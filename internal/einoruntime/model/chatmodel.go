package model

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// Compile-time check that *ChatModel satisfies Eino's ToolCallingChatModel.
var _ einomodel.ToolCallingChatModel = (*ChatModel)(nil)

// GetType identifies the wire protocol for Eino callbacks.RunInfo.
func (m *ChatModel) GetType() string {
	if m == nil || m.cfg.Format == "" {
		return "artex"
	}
	return "artex:" + string(m.cfg.Format)
}

// ChatModel is ARTEX's pure-Go net/http implementation of Eino's
// model.ToolCallingChatModel. It is immutable after construction and safe to
// share across goroutines; WithTools returns a lightweight derived copy.
type ChatModel struct {
	cfg     Config
	client  *http.Client
	limiter *rateLimiter
	tools   []*schema.ToolInfo
}

// NewChatModel constructs a ChatModel from cfg.
func NewChatModel(cfg Config) (*ChatModel, error) {
	if cfg.Format == "" {
		cfg.Format = FormatAnthropic
	}
	switch cfg.Format {
	case FormatAnthropic, FormatOpenAI, FormatOpenAIResponses:
	default:
		return nil, fmt.Errorf("einomodel: unsupported format %q", cfg.Format)
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		switch cfg.Format {
		case FormatAnthropic:
			cfg.BaseURL = "https://api.anthropic.com"
		case FormatOpenAI, FormatOpenAIResponses:
			cfg.BaseURL = "https://api.openai.com/v1"
		}
	}
	if cfg.APIVersion == "" {
		cfg.APIVersion = "2023-06-01"
	}
	hc := cfg.HTTPClient
	if hc == nil {
		built, err := buildHTTPClient(cfg.Proxy)
		if err != nil {
			return nil, err
		}
		hc = built
	}
	return &ChatModel{
		cfg:     cfg,
		client:  hc,
		limiter: newRateLimiter(cfg.RateLimit),
	}, nil
}

func buildHTTPClient(proxy string) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 5 * time.Minute
	proxy = strings.TrimSpace(proxy)
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil {
			return nil, fmt.Errorf("einomodel: invalid proxy %q: %w", proxy, err)
		}
		switch u.Scheme {
		case "http", "https", "socks5":
		case "":
			return nil, fmt.Errorf("einomodel: proxy %q missing scheme", proxy)
		default:
			return nil, fmt.Errorf("einomodel: unsupported proxy scheme %q", u.Scheme)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: tr}, nil
}

// Config returns a copy of this model's configuration.
func (m *ChatModel) Config() Config { return m.cfg }

// WithTools returns a new ChatModel bound to tools without mutating m.
func (m *ChatModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	cp := *m
	if len(tools) > 0 {
		cp.tools = make([]*schema.ToolInfo, len(tools))
		copy(cp.tools, tools)
	} else {
		cp.tools = nil
	}
	return &cp, nil
}

type resolvedCall struct {
	modelName       string
	tools           []*schema.ToolInfo
	maxTokens       int
	temperature     *float32
	stop            []string
	toolChoice      *schema.ToolChoice
	allowedTools    []string
	thinking        string
	dynamicBoundary int
	nonStreaming    bool
}

func (m *ChatModel) resolveOptions(opts []einomodel.Option) resolvedCall {
	common := einomodel.GetCommonOptions(&einomodel.Options{
		Model: &m.cfg.Model,
		Tools: m.tools,
	}, opts...)
	impl := einomodel.GetImplSpecificOptions(&CallOptions{}, opts...)

	rc := resolvedCall{
		modelName:       m.cfg.Model,
		tools:           m.tools,
		maxTokens:       m.cfg.MaxTokens,
		thinking:        impl.Thinking,
		dynamicBoundary: impl.DynamicBoundary,
		nonStreaming:    m.cfg.NonStreaming,
	}
	if common.Model != nil && *common.Model != "" {
		rc.modelName = *common.Model
	}
	if len(common.Tools) > 0 {
		rc.tools = common.Tools
	}
	if common.MaxTokens != nil && *common.MaxTokens > 0 {
		rc.maxTokens = *common.MaxTokens
	}
	if common.Temperature != nil {
		rc.temperature = common.Temperature
	}
	if len(common.Stop) > 0 {
		rc.stop = common.Stop
	}
	if common.ToolChoice != nil {
		rc.toolChoice = common.ToolChoice
	}
	if len(common.AllowedToolNames) > 0 {
		rc.allowedTools = common.AllowedToolNames
	}
	if impl.NonStreaming != nil {
		rc.nonStreaming = *impl.NonStreaming
	}
	return rc
}

// Generate sends a single non-streaming completion request.
func (m *ChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.Message, error) {
	rc := m.resolveOptions(opts)
	input, sentImages := sanitizeMessagesForVision(input, m.cfg.DisableVision)
	msg, err := m.generateWithRetry(ctx, func() (*schema.Message, error) {
		switch m.cfg.Format {
		case FormatAnthropic:
			return m.generateAnthropic(ctx, input, rc)
		case FormatOpenAI:
			return m.generateOpenAIChat(ctx, input, rc)
		case FormatOpenAIResponses:
			return m.generateOpenAIResponses(ctx, input, rc)
		default:
			return nil, wrapConnectError(fmt.Errorf("einomodel: unsupported format %q", m.cfg.Format))
		}
	})
	return msg, annotateVisionError(err, sentImages)
}

// Stream sends a streaming completion request and yields chunks through a
// schema.StreamReader[*schema.Message]. When NonStreaming is enabled on the
// model or call options, Stream performs an atomic Generate and emits one frame.
func (m *ChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	rc := m.resolveOptions(opts)
	if rc.nonStreaming {
		msg, err := m.Generate(ctx, input, opts...)
		if err != nil {
			return nil, err
		}
		sr, sw := schema.Pipe[*schema.Message](1)
		sw.Send(msg, nil)
		sw.Close()
		return sr, nil
	}
	input, sentImages := sanitizeMessagesForVision(input, m.cfg.DisableVision)
	sr, err := m.streamWithRetry(ctx, func() (*schema.StreamReader[*schema.Message], error) {
		switch m.cfg.Format {
		case FormatAnthropic:
			return m.streamAnthropic(ctx, input, rc)
		case FormatOpenAI:
			return m.streamOpenAIChat(ctx, input, rc)
		case FormatOpenAIResponses:
			return m.streamOpenAIResponses(ctx, input, rc)
		default:
			return nil, wrapConnectError(fmt.Errorf("einomodel: unsupported format %q", m.cfg.Format))
		}
	})
	return sr, annotateVisionError(err, sentImages)
}

// splitLeadingSystem separates leading schema.System messages from conversation turns.
func splitLeadingSystem(msgs []*schema.Message) (system []*schema.Message, rest []*schema.Message) {
	i := 0
	for i < len(msgs) && msgs[i] != nil && msgs[i].Role == schema.System {
		system = append(system, msgs[i])
		i++
	}
	return system, msgs[i:]
}

func messageText(msg *schema.Message) string {
	if msg == nil {
		return ""
	}
	if msg.Content != "" {
		return msg.Content
	}
	if len(msg.UserInputMultiContent) > 0 {
		var sb strings.Builder
		for _, p := range msg.UserInputMultiContent {
			if p.Type == schema.ChatMessagePartTypeText && p.Text != "" {
				sb.WriteString(p.Text)
			}
		}
		return sb.String()
	}
	if len(msg.MultiContent) > 0 {
		var sb strings.Builder
		for _, p := range msg.MultiContent {
			if p.Type == schema.ChatMessagePartTypeText && p.Text != "" {
				sb.WriteString(p.Text)
			}
		}
		return sb.String()
	}
	return ""
}

func isEmptyAssistantMessage(msg *schema.Message) bool {
	if msg == nil {
		return true
	}
	return strings.TrimSpace(msg.Content) == "" &&
		strings.TrimSpace(msg.ReasoningContent) == "" &&
		len(msg.ToolCalls) == 0
}

func hasImageParts(msg *schema.Message) bool {
	if msg == nil {
		return false
	}
	for _, p := range msg.UserInputMultiContent {
		if p.Type == schema.ChatMessagePartTypeImageURL && p.Image != nil && imageDataURL(p.Image) != "" {
			return true
		}
	}
	return false
}

func imageDataURL(img *schema.MessageInputImage) string {
	if img == nil {
		return ""
	}
	if img.URL != nil && *img.URL != "" {
		return *img.URL
	}
	if img.Base64Data != nil && *img.Base64Data != "" {
		mt := img.MIMEType
		if mt == "" {
			mt = "image/jpeg"
		}
		return "data:" + mt + ";base64," + *img.Base64Data
	}
	return ""
}

func sanitizeMessagesForVision(input []*schema.Message, disableVision bool) ([]*schema.Message, bool) {
	anyImages := false
	for _, msg := range input {
		if hasImageParts(msg) {
			anyImages = true
			break
		}
	}
	if !anyImages {
		return input, false
	}
	if !disableVision {
		return input, true
	}
	out := make([]*schema.Message, len(input))
	for i, msg := range input {
		if !hasImageParts(msg) {
			out[i] = msg
			continue
		}
		cp := *msg
		var parts []string
		if cp.Content != "" {
			parts = append(parts, cp.Content)
		}
		for _, p := range msg.UserInputMultiContent {
			switch p.Type {
			case schema.ChatMessagePartTypeText:
				if p.Text != "" {
					parts = append(parts, p.Text)
				}
			case schema.ChatMessagePartTypeImageURL:
				path := ""
				if p.Extra != nil {
					path, _ = p.Extra["path"].(string)
				}
				if path != "" {
					parts = append(parts, fmt.Sprintf("[图片未发送：当前模型已关闭直接读图（路径: %s）]", path))
				} else {
					parts = append(parts, "[图片未发送：当前模型已关闭直接读图]")
				}
			}
		}
		cp.UserInputMultiContent = nil
		cp.Content = strings.Join(parts, "\n")
		out[i] = &cp
	}
	return out, false
}

func annotateVisionError(err error, sentImages bool) error {
	if err == nil || !sentImages {
		return err
	}
	if StatusCode(err) != http.StatusBadRequest {
		return err
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "image") || strings.Contains(low, "vision") || strings.Contains(low, "multimodal") {
		return fmt.Errorf("%w（当前模型可能不支持直接读图，请在「系统 → LLM 配置」关闭该配置的「支持直接读图」开关，并按需在「视觉兜底」绑定多模态模型）", err)
	}
	return err
}

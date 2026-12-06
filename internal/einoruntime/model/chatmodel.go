package model

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// Compile-time check that *ChatModel satisfies Eino's ToolCallingChatModel.
var _ einomodel.ToolCallingChatModel = (*ChatModel)(nil)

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
	switch m.cfg.Format {
	case FormatAnthropic:
		return m.generateAnthropic(ctx, input, rc)
	case FormatOpenAI:
		return m.generateOpenAIChat(ctx, input, rc)
	case FormatOpenAIResponses:
		return m.generateOpenAIResponses(ctx, input, rc)
	default:
		return nil, fmt.Errorf("einomodel: unsupported format %q", m.cfg.Format)
	}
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
	switch m.cfg.Format {
	case FormatAnthropic:
		return m.streamAnthropic(ctx, input, rc)
	case FormatOpenAI:
		return m.streamOpenAIChat(ctx, input, rc)
	case FormatOpenAIResponses:
		return m.streamOpenAIResponses(ctx, input, rc)
	default:
		return nil, fmt.Errorf("einomodel: unsupported format %q", m.cfg.Format)
	}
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

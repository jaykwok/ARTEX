// Package model implements ARTEX's pure-Go net/http model.ToolCallingChatModel
// for CloudWeGo Eino, supporting Anthropic Messages, OpenAI Chat Completions,
// and OpenAI Responses API without heavy third-party LLM SDK dependencies.
package model

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// Format selects the wire protocol of a ChatModel.
type Format string

const (
	FormatAnthropic       Format = "anthropic"
	FormatOpenAI          Format = "openai"
	FormatOpenAIResponses Format = "openai-responses"
)

// MaxTokensFieldCompletion moves the OpenAI Chat Completions output cap onto
// "max_completion_tokens". Any other value keeps classic "max_tokens".
const MaxTokensFieldCompletion = "max_completion_tokens"

// Extra keys stored on schema.Message.Extra for wire-fidelity round-tripping.
const (
	ExtraKeyThinkingSignature = "thinking_signature"
	ExtraKeyToolIsError       = "is_error"
)

// RateLimit bounds the shared request rate across callers of a ChatModel.
type RateLimit struct {
	PerSecond float64
	PerMinute float64
}

// Config configures a pure-Go Eino ToolCallingChatModel.
type Config struct {
	Format     Format
	BaseURL    string
	APIKey     string
	Model      string
	APIVersion string // Anthropic only; default "2023-06-01"
	HTTPClient *http.Client
	// Proxy routes requests through http/https/socks5 when HTTPClient is nil.
	Proxy string

	// MaxRetries bounds transient establishment retries (0 = default 3, <0 = off).
	MaxRetries int
	// RetryInterval, when >0, uses a fixed interval instead of exponential backoff.
	RetryInterval time.Duration

	// EmptyResponseRetries bounds retries on completed-but-empty OpenAI responses
	// (0 = default 2, <0 = off).
	EmptyResponseRetries int
	// EmptyResponseInterval, when >0, replaces exponential backoff before empty retries.
	EmptyResponseInterval time.Duration

	// StreamRetries bounds pre-commit retries on the same provider when a stream
	// or post-200 response read fails transiently before any substantive output
	// has been delivered (0 = default 2, <0 = off).
	StreamRetries int
	// StreamRetryInterval, when >0, replaces exponential backoff before stream retries.
	StreamRetryInterval time.Duration

	// RateLimit bounds shared request throughput across all goroutines using the model.
	RateLimit *RateLimit

	// ThinkingType toggles extended/reasoning mode via "thinking":{"type":...}.
	// "" omits the field; "enabled"/"disabled" are sent verbatim.
	ThinkingType string
	// ReasoningEffort sets reasoning strength independently of ThinkingType.
	// OpenAI -> "reasoning_effort"; Responses -> "reasoning":{"effort":...};
	// Anthropic -> "output_config":{"effort":...}.
	ReasoningEffort string
	// MaxTokensField selects "max_tokens" (default) vs "max_completion_tokens"
	// on FormatOpenAI.
	MaxTokensField string
	// MaxTokens sets a default output cap when per-call model.WithMaxTokens is unset.
	MaxTokens int
	// NonStreaming makes Stream() call Generate() atomically and emit one frame.
	NonStreaming bool
	// DisableVision strips multimodal image blocks before sending requests to
	// text-only endpoints (zero value = direct vision enabled).
	DisableVision bool
}

func (c Config) effectiveRetries() int {
	if c.MaxRetries == 0 {
		return 3
	}
	if c.MaxRetries < 0 {
		return 0
	}
	return c.MaxRetries
}

func (c Config) effectiveEmptyRetries() int {
	if c.EmptyResponseRetries == 0 {
		return 2
	}
	if c.EmptyResponseRetries < 0 {
		return 0
	}
	return c.EmptyResponseRetries
}

func (c Config) effectiveStreamRetries() int {
	if c.StreamRetries == 0 {
		return 2
	}
	if c.StreamRetries < 0 {
		return 0
	}
	return c.StreamRetries
}

// MsgCommitsOutput reports whether a streamed assistant chunk carries
// substantive output (text, reasoning, tool call, or terminal finish reason).
// Once any chunk satisfies this predicate, the response has committed to the
// caller and must not be replayed on error.
func MsgCommitsOutput(m *schema.Message) bool {
	if m == nil {
		return false
	}
	if m.Content != "" || m.ReasoningContent != "" || len(m.ToolCalls) > 0 {
		return true
	}
	return m.ResponseMeta != nil && m.ResponseMeta.FinishReason != ""
}

// CallOptions holds implementation-specific Eino model.Option overrides.
type CallOptions struct {
	// Thinking overrides Config.ThinkingType for a single call (e.g. "disabled"
	// for summarization/compaction). Empty inherits Config.ThinkingType.
	Thinking string
	// DynamicBoundary marks the number of leading system messages to place behind
	// an Anthropic prompt cache breakpoint (0 = no explicit breakpoint).
	DynamicBoundary int
	// NonStreaming overrides Config.NonStreaming for a single call when non-nil.
	NonStreaming *bool
}

// WithThinking overrides the thinking.type setting for a single model call.
func WithThinking(mode string) einomodel.Option {
	return einomodel.WrapImplSpecificOptFn(func(o *CallOptions) {
		o.Thinking = mode
	})
}

// WithDynamicBoundary places an Anthropic prompt-cache breakpoint after the
// leading n system messages (if n >= len(system), caches the whole system prompt).
func WithDynamicBoundary(n int) einomodel.Option {
	return einomodel.WrapImplSpecificOptFn(func(o *CallOptions) {
		o.DynamicBoundary = n
	})
}

// WithNonStreaming overrides streaming vs non-streaming for a single call.
func WithNonStreaming(nonStreaming bool) einomodel.Option {
	return einomodel.WrapImplSpecificOptFn(func(o *CallOptions) {
		v := nonStreaming
		o.NonStreaming = &v
	})
}

type sessionIDContextKey struct{}

// WithSessionID attaches a stable session identifier to ctx (used by sticky-route
// HTTP headers and llmrec usage attribution).
func WithSessionID(ctx context.Context, id string) context.Context {
	id = strings.TrimSpace(id)
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionIDContextKey{}, id)
}

// SessionIDFrom reads the session identifier attached via WithSessionID.
func SessionIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(sessionIDContextKey{}).(string)
	return strings.TrimSpace(s)
}

// ThinkingSignature returns the Anthropic thinking signature stored on msg.Extra.
func ThinkingSignature(msg *schema.Message) string {
	if msg == nil || msg.Extra == nil {
		return ""
	}
	s, _ := msg.Extra[ExtraKeyThinkingSignature].(string)
	return s
}

// SetThinkingSignature stores an Anthropic thinking signature on msg.Extra.
func SetThinkingSignature(msg *schema.Message, sig string) {
	if msg == nil || sig == "" {
		return
	}
	if msg.Extra == nil {
		msg.Extra = map[string]any{}
	}
	msg.Extra[ExtraKeyThinkingSignature] = sig
}

var fallbackHTTPStatusRE = regexp.MustCompile(`(?i)status\s*[=:]?\s*(\d{3})\b`)

// StatusCode extracts the HTTP status from a typed *APIError, falling back to
// matching "status <NNN>" only for non-APIError errors (such as wrapped test errors).
func StatusCode(err error) int {
	if err == nil {
		return 0
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	if m := fallbackHTTPStatusRE.FindStringSubmatch(err.Error()); m != nil {
		code, _ := strconv.Atoi(m[1])
		return code
	}
	return 0
}

// IsPromptTooLongError reports whether err indicates context window overflow.
func IsPromptTooLongError(err error) bool {
	if err == nil {
		return false
	}
	if StatusCode(err) == http.StatusRequestEntityTooLarge {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "prompt is too long") ||
		strings.Contains(s, "input is too long") ||
		strings.Contains(s, "too long") ||
		strings.Contains(s, "context length") ||
		strings.Contains(s, "context_length") ||
		strings.Contains(s, "maximum context") ||
		strings.Contains(s, "context window") ||
		strings.Contains(s, "request too large")
}

// IsQuotaExhausted reports whether err explicitly identifies account balance,
// billing, credit, or quota exhaustion (excluding auth errors, ordinary rate
// limits, and 5xx server failures).
func IsQuotaExhausted(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusPaymentRequired {
			return true
		}
		if apiErr.StatusCode == http.StatusUnauthorized ||
			apiErr.StatusCode == http.StatusForbidden ||
			apiErr.StatusCode >= 500 {
			return false
		}
		return IsQuotaExhaustedMessage(apiErr.Body)
	}
	return IsQuotaExhaustedMessage(err.Error())
}

var (
	nonFailoverHTTPStatus = regexp.MustCompile(`(?:status(?:\s+code)?|http(?:\s+status)?)\s*[=:]?\s*(?:401|403|5\d\d)\b`)
	transientQuotaLimit   = regexp.MustCompile(`(?i)(?:\b(?:rpm|tpm|rpd|qps)\b|quota[_\s-]*metric|rate[_\s-]*limit|too many requests|(?:requests?|tokens?)\s+(?:per|/)\s*(?:second|minute)|(?:per|/)\s*(?:second|minute)\s+(?:requests?|tokens?)|generate[_\s-]*requests[_\s-]*per[_\s-]*(?:minute|second)|tokens?[_\s-]*per[_\s-]*(?:minute|second))`)
)

// IsQuotaExhaustedMessage recognizes explicit account balance, billing, credit,
// or quota-exhaustion errors while excluding ordinary rate limits, auth errors,
// and 5xx server failures.
func IsQuotaExhaustedMessage(message string) bool {
	message = strings.ToLower(message)
	if nonFailoverHTTPStatus.MatchString(message) {
		return false
	}
	if transientQuotaLimit.MatchString(message) {
		return false
	}
	markers := []string{
		"insufficient_quota", "quota_exceeded", "quota exceeded", "quota exhausted",
		"exceeded your current quota", "billing_hard_limit_reached",
		"billing hard limit", "billing_not_active", "credit balance", "insufficient credit",
		"insufficient balance", "balance is too low", "payment required", "status 402",
		"余额不足", "额度不足", "额度已用尽", "欠费",
	}
	for _, marker := range markers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return strings.Contains(message, "resource_exhausted") &&
		!strings.Contains(message, "rate limit") &&
		!strings.Contains(message, "too many requests")
}

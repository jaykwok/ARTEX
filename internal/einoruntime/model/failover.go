package model

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// Compile-time check that *FailoverChatModel satisfies Eino's ToolCallingChatModel.
var _ einomodel.ToolCallingChatModel = (*FailoverChatModel)(nil)

// StreamRetryPolicy configures pre-commit same-provider retries.
type StreamRetryPolicy struct {
	// Attempts: 0 = default (2), <0 = disabled, >0 = explicit count.
	Attempts int
	// Interval: 0 = exponential backoff (0.5s, 1s, ..., 4s), >0 = fixed wait.
	Interval time.Duration
}

// FailoverSelection identifies the currently selected underlying ChatModel.
type FailoverSelection struct {
	ProfileID int64
	Revision  int64
	Model     einomodel.ToolCallingChatModel
	Retry     StreamRetryPolicy
}

// FailoverOutcome describes the state transition after marking a profile exhausted.
type FailoverOutcome struct {
	NextAvailable  bool
	Stale          bool
	ChainExhausted bool
}

// FailoverHooks binds FailoverChatModel to the host's profile chain storage.
type FailoverHooks struct {
	Current func() (FailoverSelection, error)
	Exhaust func(sel FailoverSelection, cause error) (FailoverOutcome, error)
	OnRetry func(attempt, maxAttempts int, backoff time.Duration, cause error)
}

// ChainExhaustedError indicates all profiles in a failover chain are quota-exhausted.
type ChainExhaustedError struct {
	Cause error
}

func (e *ChainExhaustedError) Error() string {
	if e.Cause == nil {
		return "LLM profile chain exhausted"
	}
	return fmt.Sprintf("LLM profile chain exhausted: %v", e.Cause)
}

func (e *ChainExhaustedError) Unwrap() error { return e.Cause }

// FailoverChatModel wraps dynamic profile selection with pre-commit streaming
// retries, atomic Generate retries, and automatic quota-exhaustion failover.
type FailoverChatModel struct {
	hooks FailoverHooks
	tools []*schema.ToolInfo
}

// NewFailoverChatModel creates a ToolCallingChatModel backed by hooks.
func NewFailoverChatModel(hooks FailoverHooks) *FailoverChatModel {
	return &FailoverChatModel{hooks: hooks}
}

// WithTools returns a shallow clone with tools attached (safe across goroutines).
func (f *FailoverChatModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	cp := *f
	if len(tools) > 0 {
		cp.tools = make([]*schema.ToolInfo, len(tools))
		copy(cp.tools, tools)
	} else {
		cp.tools = nil
	}
	return &cp, nil
}

func (f *FailoverChatModel) bindTools(m einomodel.ToolCallingChatModel) (einomodel.ToolCallingChatModel, error) {
	if len(f.tools) == 0 {
		return m, nil
	}
	return m.WithTools(f.tools)
}

// DefaultStreamRetryBackoff is exposed as a variable so tests can zero it out.
var DefaultStreamRetryBackoff = func(attempt int) time.Duration {
	d := 500 * time.Millisecond * (1 << attempt)
	if d > 4*time.Second {
		d = 4 * time.Second
	}
	return d
}

func resolveStreamRetry(p StreamRetryPolicy) (int, func(int) time.Duration) {
	retries := 2
	if p.Attempts != 0 {
		retries = p.Attempts
		if retries < 0 {
			retries = 0
		}
	}
	backoff := DefaultStreamRetryBackoff
	if p.Interval > 0 {
		d := p.Interval
		backoff = func(int) time.Duration { return d }
	}
	return retries, backoff
}

// IsRetryableStreamError reports whether a pre-commit stream/atomic failure is
// transient and safe to replay on the same provider.
func IsRetryableStreamError(err error) bool {
	if err == nil || IsQuotaExhaustedMessage(err.Error()) || IsPromptTooLongError(err) {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, code := range []string{"status 400", "status 401", "status 402", "status 403", "status 404", "status 422"} {
		if strings.Contains(s, code) {
			return false
		}
	}
	return true
}

func chunkCommitsOutput(msg *schema.Message) bool {
	if msg == nil {
		return false
	}
	if msg.Content != "" || msg.ReasoningContent != "" || len(msg.ToolCalls) > 0 {
		return true
	}
	if msg.ResponseMeta != nil && msg.ResponseMeta.FinishReason != "" {
		return true
	}
	return false
}

// Generate runs an atomic non-streaming call with same-provider retries and
// quota failover across profiles.
func (f *FailoverChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.Message, error) {
	for {
		sel, err := f.hooks.Current()
		if err != nil {
			return nil, err
		}
		cm, err := f.bindTools(sel.Model)
		if err != nil {
			return nil, err
		}
		retries, backoffOf := resolveStreamRetry(sel.Retry)
		var (
			msg     *schema.Message
			callErr error
		)
		for attempt := 0; ; attempt++ {
			msg, callErr = cm.Generate(ctx, input, opts...)
			if callErr != nil && ctx.Err() == nil && attempt < retries && IsRetryableStreamError(callErr) {
				d := backoffOf(attempt)
				if f.hooks.OnRetry != nil {
					f.hooks.OnRetry(attempt+1, retries, d, callErr)
				}
				if sleepContext(ctx, d) != nil {
					break
				}
				continue
			}
			break
		}
		if callErr == nil {
			return msg, nil
		}
		if sel.ProfileID == 0 || !IsQuotaExhaustedMessage(callErr.Error()) || f.hooks.Exhaust == nil {
			return nil, callErr
		}
		out, markErr := f.hooks.Exhaust(sel, callErr)
		if markErr != nil {
			return nil, fmt.Errorf("mark profile quota exhausted after %v: %w", callErr, markErr)
		}
		if !out.Stale && !out.NextAvailable {
			return nil, &ChainExhaustedError{Cause: callErr}
		}
	}
}

// Stream runs a streaming call with pre-commit buffering so transient drops or
// quota exhaustion before any substantive token/tool is delivered can replay
// transparently on the same provider or fail over to the next profile.
func (f *FailoverChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, sw := schema.Pipe[*schema.Message](16)
	go func() {
		defer sw.Close()
		for {
			sel, err := f.hooks.Current()
			if err != nil {
				sw.Send(nil, err)
				return
			}
			cm, err := f.bindTools(sel.Model)
			if err != nil {
				sw.Send(nil, err)
				return
			}
			retries, backoffOf := resolveStreamRetry(sel.Retry)

			var (
				committed bool
				pending   []*schema.Message
				streamErr error
			)
			for attempt := 0; ; attempt++ {
				committed = false
				pending = nil
				streamErr = nil

				innerSR, openErr := cm.Stream(ctx, input, opts...)
				if openErr != nil {
					streamErr = openErr
				} else {
					for {
						chunk, rErr := innerSR.Recv()
						if errors.Is(rErr, io.EOF) {
							break
						}
						if rErr != nil {
							streamErr = rErr
							break
						}
						if !committed && !chunkCommitsOutput(chunk) {
							pending = append(pending, chunk)
							continue
						}
						if !committed {
							for _, buf := range pending {
								if sw.Send(buf, nil) {
									innerSR.Close()
									return
								}
							}
							pending = nil
							committed = true
						}
						if sw.Send(chunk, nil) {
							innerSR.Close()
							return
						}
					}
					innerSR.Close()
				}

				if streamErr != nil && !committed && ctx.Err() == nil && attempt < retries && IsRetryableStreamError(streamErr) {
					d := backoffOf(attempt)
					if f.hooks.OnRetry != nil {
						f.hooks.OnRetry(attempt+1, retries, d, streamErr)
					}
					if sleepContext(ctx, d) != nil {
						break
					}
					continue
				}
				break
			}

			if streamErr == nil {
				for _, buf := range pending {
					if sw.Send(buf, nil) {
						return
					}
				}
				return
			}
			if sel.ProfileID == 0 || !IsQuotaExhaustedMessage(streamErr.Error()) || f.hooks.Exhaust == nil {
				for _, buf := range pending {
					if sw.Send(buf, nil) {
						return
					}
				}
				sw.Send(nil, streamErr)
				return
			}
			out, markErr := f.hooks.Exhaust(sel, streamErr)
			if markErr != nil {
				sw.Send(nil, fmt.Errorf("mark profile quota exhausted after %v: %w", streamErr, markErr))
				return
			}
			if committed || (!out.Stale && !out.NextAvailable) {
				sw.Send(nil, &ChainExhaustedError{Cause: streamErr})
				return
			}
		}
	}()
	return sr, nil
}

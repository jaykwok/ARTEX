package model

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
)

// connectExhaustedError tags an error returned by doJSONRequest after it has
// already exhausted ConnectAttempts (or hit a non-retryable establishment error),
// so the outer StreamRetries layer does not multiply establishment retries.
// It is always unwrapped before returning to external callers.
type connectExhaustedError struct {
	err error
}

func (e *connectExhaustedError) Error() string { return e.err.Error() }
func (e *connectExhaustedError) Unwrap() error { return e.err }

func wrapConnectError(err error) error {
	if err == nil {
		return nil
	}
	var ce *connectExhaustedError
	if errors.As(err, &ce) {
		return err
	}
	return &connectExhaustedError{err: err}
}

func unwrapConnectError(err error) error {
	var ce *connectExhaustedError
	if errors.As(err, &ce) {
		return ce.err
	}
	return err
}

func streamRetryDelay(attempt int, fixed time.Duration) time.Duration {
	if fixed > 0 {
		return fixed
	}
	d := 500 * time.Millisecond * (1 << attempt)
	if d > 4*time.Second {
		d = 4 * time.Second
	}
	return d
}

func isRetryableStreamError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var ce *connectExhaustedError
	if errors.As(err, &ce) {
		return false
	}
	if IsQuotaExhausted(err) || IsPromptTooLongError(err) {
		return false
	}
	// HTTP 4xx errors are deterministic and 429/5xx APIErrors already exhausted
	// ConnectAttempts retries in doJSONRequest; only post-connect stream/read
	// drops and in-stream transient protocol errors retry here.
	if code := StatusCode(err); code >= 400 {
		return false
	}
	return true
}

// APIError is returned when an upstream model endpoint answers with a non-2xx
// HTTP status code or an in-stream protocol error.
type APIError struct {
	Provider   string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s: status %d: %s", e.Provider, e.StatusCode, strings.TrimSpace(e.Body))
	}
	return fmt.Sprintf("%s: %s", e.Provider, strings.TrimSpace(e.Body))
}

func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, // 408
		http.StatusTooManyRequests,     // 429 (explicit quota exhaustion is excluded by !IsQuotaExhaustedMessage below)
		http.StatusInternalServerError, // 500
		http.StatusBadGateway,          // 502
		http.StatusServiceUnavailable,  // 503
		http.StatusGatewayTimeout,      // 504
		529:                            // Anthropic overloaded
		return true
	default:
		return false
	}
}

func retryDelay(attempt int, fixed time.Duration, retryAfterHeader string) time.Duration {
	if fixed > 0 {
		return fixed
	}
	if retryAfterHeader != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(retryAfterHeader)); err == nil && secs > 0 {
			d := time.Duration(secs) * time.Second
			if d > 8*time.Second {
				d = 8 * time.Second
			}
			return d
		}
	}
	d := 500 * time.Millisecond * (1 << attempt)
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	return d
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// doJSONRequest posts payload to endpoint with establishment retries.
// Every attempt creates its request with bytes.NewReader(payload) so net/http
// populates req.GetBody (required by llmrec raw wire capture).
func (m *ChatModel) doJSONRequest(ctx context.Context, endpoint string, headers map[string]string, payload []byte) (*http.Response, error) {
	if err := m.limiter.Wait(ctx); err != nil {
		return nil, wrapConnectError(err)
	}
	maxRetries := m.cfg.effectiveRetries()
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, wrapConnectError(ctx.Err())
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, wrapConnectError(err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := m.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, wrapConnectError(ctx.Err())
			}
			lastErr = fmt.Errorf("%s: request failed: %w", m.cfg.Format, err)
			if attempt < maxRetries {
				if sErr := sleepContext(ctx, retryDelay(attempt, m.cfg.RetryInterval, "")); sErr != nil {
					return nil, wrapConnectError(sErr)
				}
				continue
			}
			return nil, wrapConnectError(lastErr)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		_ = resp.Body.Close()
		apiErr := &APIError{
			Provider:   string(m.cfg.Format),
			StatusCode: resp.StatusCode,
			Body:       string(rawBody),
		}
		if isRetryableStatus(resp.StatusCode) && attempt < maxRetries && !IsQuotaExhaustedMessage(apiErr.Body) {
			lastErr = apiErr
			if sErr := sleepContext(ctx, retryDelay(attempt, m.cfg.RetryInterval, resp.Header.Get("Retry-After"))); sErr != nil {
				return nil, wrapConnectError(sErr)
			}
			continue
		}
		return nil, wrapConnectError(apiErr)
	}
	if lastErr == nil {
		lastErr = errors.New("request failed without response")
	}
	return nil, wrapConnectError(lastErr)
}

// generateWithRetry replays atomic Generate calls when a post-200 body read or
// in-body transient error fails before returning a response. Establishment
// errors already handled by doJSONRequest are not multiplied.
func (m *ChatModel) generateWithRetry(ctx context.Context, callFn func() (*schema.Message, error)) (*schema.Message, error) {
	maxRetries := m.cfg.effectiveStreamRetries()
	for attempt := 0; ; attempt++ {
		msg, err := callFn()
		if err == nil {
			return msg, nil
		}
		if ctx.Err() != nil || attempt >= maxRetries || !isRetryableStreamError(err) {
			return nil, unwrapConnectError(err)
		}
		backoff := streamRetryDelay(attempt, m.cfg.StreamRetryInterval)
		log.Printf("[einomodel] %s/%s 非流式响应读取失败，%v 后同端点重试 (%d/%d): %v",
			m.cfg.Format, m.cfg.Model, backoff, attempt+1, maxRetries, unwrapConnectError(err))
		if sErr := sleepContext(ctx, backoff); sErr != nil {
			return nil, sErr
		}
	}
}

// streamWithRetry buffers leading non-committing frames until the first
// substantive output (MsgCommitsOutput). If the stream fails transiently before
// committing, it closes the failed stream and replays on the same endpoint.
// Once substantive output arrives, buffered and subsequent frames are piped to
// the caller and any later errors surface unchanged (no duplicate output).
func (m *ChatModel) streamWithRetry(ctx context.Context, openFn func() (*schema.StreamReader[*schema.Message], error)) (*schema.StreamReader[*schema.Message], error) {
	maxRetries := m.cfg.effectiveStreamRetries()
	for attempt := 0; ; attempt++ {
		sr, err := openFn()
		if err != nil {
			// openFn only fails on request encoding or after doJSONRequest already
			// exhausted ConnectAttempts; do not multiply establishment retries.
			return nil, unwrapConnectError(err)
		}
		var pending []*schema.Message
		var streamErr error
		for {
			chunk, rErr := sr.Recv()
			if rErr == nil {
				pending = append(pending, chunk)
				if MsgCommitsOutput(chunk) {
					outReader, outWriter := schema.Pipe[*schema.Message](0)
					go func(src *schema.StreamReader[*schema.Message], initChunks []*schema.Message) {
						defer src.Close()
						defer outWriter.Close()
						for _, b := range initChunks {
							if outWriter.Send(b, nil) {
								return
							}
						}
						for {
							next, nr := src.Recv()
							if errors.Is(nr, io.EOF) {
								return
							}
							if nr != nil {
								outWriter.Send(nil, unwrapConnectError(nr))
								return
							}
							if outWriter.Send(next, nil) {
								return
							}
						}
					}(sr, pending)
					return outReader, nil
				}
				continue
			}
			sr.Close()
			if errors.Is(rErr, io.EOF) {
				return schema.StreamReaderFromArray(pending), nil
			}
			streamErr = rErr
			break
		}
		if ctx.Err() != nil || attempt >= maxRetries || !isRetryableStreamError(streamErr) {
			return nil, unwrapConnectError(streamErr)
		}
		backoff := streamRetryDelay(attempt, m.cfg.StreamRetryInterval)
		log.Printf("[einomodel] %s/%s 提交前流失败，%v 后同端点重试 (%d/%d): %v",
			m.cfg.Format, m.cfg.Model, backoff, attempt+1, maxRetries, unwrapConnectError(streamErr))
		if sErr := sleepContext(ctx, backoff); sErr != nil {
			return nil, sErr
		}
	}
}

package model

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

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
		return nil, err
	}
	maxRetries := m.cfg.effectiveRetries()
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := m.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = fmt.Errorf("%s: request failed: %w", m.cfg.Format, err)
			if attempt < maxRetries {
				if sErr := sleepContext(ctx, retryDelay(attempt, m.cfg.RetryInterval, "")); sErr != nil {
					return nil, sErr
				}
				continue
			}
			return nil, lastErr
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
				return nil, sErr
			}
			continue
		}
		return nil, apiErr
	}
	if lastErr == nil {
		lastErr = errors.New("request failed without response")
	}
	return nil, lastErr
}

package server

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jaykwok/artex/agent"
)

// flakyModel fails its first `fails` stream/generate calls with a transient
// error, then emits the scripted chunks.
type flakyModel struct {
	fails  int
	calls  int
	chunks []*schema.Message
}

var errStreamBroken = errors.New("openai-responses: stream error")

func (m *flakyModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) { return m, nil }

func (m *flakyModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	m.calls++
	if m.calls <= m.fails {
		return nil, errStreamBroken
	}
	return schema.AssistantMessage("ok", nil), nil
}

func (m *flakyModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.calls++
	if m.calls <= m.fails {
		return nil, errStreamBroken
	}
	return schema.StreamReaderFromArray(m.chunks), nil
}

func noBackoff(t *testing.T) {
	t.Helper()
	prev := sameProviderRetryBackoff
	sameProviderRetryBackoff = func(int) time.Duration { return 0 }
	t.Cleanup(func() { sameProviderRetryBackoff = prev })
}

func collect(t *testing.T, sr *schema.StreamReader[*schema.Message]) ([]*schema.Message, error) {
	t.Helper()
	defer sr.Close()
	var out []*schema.Message
	for {
		c, err := sr.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out = append(out, c)
	}
}

// A stream that breaks before any substantive output is replayed on the same
// provider, and the caller only ever sees the successful attempt.
func TestStreamRetryReplaysBeforeCommit(t *testing.T) {
	noBackoff(t)
	// Two leading non-committing frames (usage-only), then text.
	chunks := []*schema.Message{
		{Role: schema.Assistant, ResponseMeta: &schema.ResponseMeta{}},
		{Role: schema.Assistant},
		schema.AssistantMessage("hello", nil),
	}
	inner := &flakyModel{fails: 2, chunks: chunks}
	p := wrapStreamRetry(inner, agent.Config{Retry: agent.RetryConfig{StreamAttempts: 3}}, "test")

	out, err := collect(t, mustStream(t, p))
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if inner.calls != 3 {
		t.Fatalf("calls=%d, want 3 (2 retries)", inner.calls)
	}
	if len(out) != 3 || out[2].Content != "hello" {
		t.Fatalf("got %+v, want the 3 chunks once", out)
	}
}

// Past the configured attempt budget the error is returned instead of looping.
func TestStreamRetryGivesUpAfterBudget(t *testing.T) {
	noBackoff(t)
	inner := &flakyModel{fails: 100}
	p := wrapStreamRetry(inner, agent.Config{Retry: agent.RetryConfig{StreamAttempts: 2}}, "test")

	sr, err := p.Stream(context.Background(), nil)
	if sr != nil {
		sr.Close()
	}
	if !errors.Is(err, errStreamBroken) {
		t.Fatalf("err=%v, want stream error", err)
	}
	if inner.calls != 3 { // 1 + 2 retries
		t.Fatalf("calls=%d, want 3", inner.calls)
	}
}

// A deterministic 4xx rejection is not retried.
func TestStreamRetrySkipsDeterministicError(t *testing.T) {
	noBackoff(t)
	inner := &rejectModel{}
	p := wrapStreamRetry(inner, agent.Config{Retry: agent.RetryConfig{StreamAttempts: 5}}, "test")

	sr, err := p.Stream(context.Background(), nil)
	if sr != nil {
		sr.Close()
	}
	if err == nil || inner.calls != 1 {
		t.Fatalf("err=%v calls=%d, want one attempt then error", err, inner.calls)
	}
}

type rejectModel struct{ calls int }

func (m *rejectModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}
func (m *rejectModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return nil, errors.New("status 401: unauthorized")
}
func (m *rejectModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.calls++
	return nil, errors.New("status 401: unauthorized")
}

func mustStream(t *testing.T, cm model.ToolCallingChatModel) *schema.StreamReader[*schema.Message] {
	t.Helper()
	sr, err := cm.Stream(context.Background(), nil)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	return sr
}

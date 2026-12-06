package model

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type scriptedChatModel struct {
	streamFn func(ctx context.Context, call int) (*schema.StreamReader[*schema.Message], error)
	genFn    func(ctx context.Context, call int) (*schema.Message, error)
	calls    atomic.Int32
	tools    []*schema.ToolInfo
}

func (s *scriptedChatModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	cp := *s
	cp.tools = tools
	return &cp, nil
}

func (s *scriptedChatModel) Generate(ctx context.Context, _ []*schema.Message, _ ...einomodel.Option) (*schema.Message, error) {
	n := int(s.calls.Add(1))
	if s.genFn != nil {
		return s.genFn(ctx, n)
	}
	return schema.AssistantMessage("ok", nil), nil
}

func (s *scriptedChatModel) Stream(ctx context.Context, _ []*schema.Message, _ ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	n := int(s.calls.Add(1))
	return s.streamFn(ctx, n)
}

func TestFailoverStreamPreCommitRetryAndQuotaSwitch(t *testing.T) {
	prev := DefaultStreamRetryBackoff
	DefaultStreamRetryBackoff = func(int) time.Duration { return 0 }
	defer func() { DefaultStreamRetryBackoff = prev }()

	// Profile 1: attempt 1 transient pre-commit EOF (retried!), attempt 2 quota exhausted -> failover!
	p1 := &scriptedChatModel{
		streamFn: func(_ context.Context, call int) (*schema.StreamReader[*schema.Message], error) {
			sr, sw := schema.Pipe[*schema.Message](4)
			go func() {
				defer sw.Close()
				// Non-committing usage-only header chunk.
				sw.Send(&schema.Message{
					Role:         schema.Assistant,
					ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 10}},
				}, nil)
				if call == 1 {
					sw.Send(nil, io.ErrUnexpectedEOF)
					return
				}
				sw.Send(nil, &APIError{Provider: "openai", StatusCode: 402, Body: `{"error":{"code":"insufficient_quota"}}`})
			}()
			return sr, nil
		},
	}

	// Profile 2: succeeds cleanly.
	p2 := &scriptedChatModel{
		streamFn: func(_ context.Context, _ int) (*schema.StreamReader[*schema.Message], error) {
			sr, sw := schema.Pipe[*schema.Message](4)
			go func() {
				defer sw.Close()
				sw.Send(schema.AssistantMessage("recovered", nil), nil)
			}()
			return sr, nil
		},
	}

	activeProfile := int64(1)
	var exhaustCount int
	fm := NewFailoverChatModel(FailoverHooks{
		Current: func() (FailoverSelection, error) {
			if activeProfile == 1 {
				return FailoverSelection{ProfileID: 1, Revision: 1, Model: p1}, nil
			}
			return FailoverSelection{ProfileID: 2, Revision: 2, Model: p2}, nil
		},
		Exhaust: func(sel FailoverSelection, _ error) (FailoverOutcome, error) {
			exhaustCount++
			if sel.ProfileID == 1 {
				activeProfile = 2
				return FailoverOutcome{NextAvailable: true}, nil
			}
			return FailoverOutcome{ChainExhausted: true}, nil
		},
	})

	sr, err := fm.Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	msg, err := schema.ConcatMessageStream(sr)
	if err != nil {
		t.Fatalf("ConcatMessageStream: %v", err)
	}
	if msg.Content != "recovered" {
		t.Fatalf("content=%q want recovered", msg.Content)
	}
	if p1.calls.Load() != 2 || p2.calls.Load() != 1 || exhaustCount != 1 {
		t.Fatalf("calls p1=%d p2=%d exhaust=%d", p1.calls.Load(), p2.calls.Load(), exhaustCount)
	}
}

func TestFailoverGenerateExhaustsChain(t *testing.T) {
	p1 := &scriptedChatModel{
		genFn: func(_ context.Context, _ int) (*schema.Message, error) {
			return nil, &APIError{Provider: "anthropic", StatusCode: 402, Body: "credit balance is too low"}
		},
	}
	fm := NewFailoverChatModel(FailoverHooks{
		Current: func() (FailoverSelection, error) {
			return FailoverSelection{ProfileID: 7, Model: p1}, nil
		},
		Exhaust: func(_ FailoverSelection, _ error) (FailoverOutcome, error) {
			return FailoverOutcome{NextAvailable: false, ChainExhausted: true}, nil
		},
	})
	_, err := fm.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	var ce *ChainExhaustedError
	if !errors.As(err, &ce) {
		t.Fatalf("expected ChainExhaustedError, got %v", err)
	}
}

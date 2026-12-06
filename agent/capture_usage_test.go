package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/einoruntime/middleware"
	"github.com/Autumn-27/artex/internal/einoruntime/runner"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type captureUsageChatModel struct {
	stream func(context.Context, *schema.StreamWriter[*schema.Message])
}

var _ model.ToolCallingChatModel = (*captureUsageChatModel)(nil)

func (p captureUsageChatModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return p, nil
}

func (p captureUsageChatModel) Stream(ctx context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, sw := schema.Pipe[*schema.Message](4)
	go func() {
		defer sw.Close()
		p.stream(ctx, sw)
	}()
	return sr, nil
}

func (p captureUsageChatModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return schema.AssistantMessage("", nil), nil
}

func TestCaptureRunPersistsUsageOnProviderFailure(t *testing.T) {
	wantErr := errors.New("provider failed after reporting usage")
	cm := captureUsageChatModel{stream: func(_ context.Context, sw *schema.StreamWriter[*schema.Message]) {
		if sw.Send(&schema.Message{
			Role: schema.Assistant,
			ResponseMeta: &schema.ResponseMeta{
				Usage: &schema.TokenUsage{
					PromptTokens:       11,
					PromptTokenDetails: schema.PromptTokenDetails{CachedTokens: 3},
				},
			},
		}, nil) {
			return
		}
		if sw.Send(schema.AssistantMessage("partial", nil), nil) {
			return
		}
		if sw.Send(&schema.Message{
			Role: schema.Assistant,
			ResponseMeta: &schema.ResponseMeta{
				Usage: &schema.TokenUsage{
					PromptTokens:       11,
					CompletionTokens:   7,
					PromptTokenDetails: schema.PromptTokenDetails{CachedTokens: 3, CacheWriteTokens: 2},
				},
			},
		}, nil) {
			return
		}
		sw.Send(nil, wantErr)
	}}

	var activities []db.Activity
	_, _, err := captureRun(context.Background(), runner.Options{
		Model:      cm,
		Settlement: &middleware.SettlementConfig{MaxTurns: 1},
	}, "test", func(a db.Activity) {
		activities = append(activities, a)
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("captureRun error=%v, want %v", err, wantErr)
	}
	assertCapturedResultUsage(t, activities, 11, 7, 3, 2)
}

func TestCaptureRunPersistsUsageOnCancellation(t *testing.T) {
	started := make(chan struct{})
	cm := captureUsageChatModel{stream: func(ctx context.Context, sw *schema.StreamWriter[*schema.Message]) {
		if sw.Send(&schema.Message{
			Role: schema.Assistant,
			ResponseMeta: &schema.ResponseMeta{
				Usage: &schema.TokenUsage{
					PromptTokens:       13,
					PromptTokenDetails: schema.PromptTokenDetails{CachedTokens: 5},
				},
			},
		}, nil) {
			return
		}
		if sw.Send(schema.AssistantMessage("partial", nil), nil) {
			return
		}
		if sw.Send(&schema.Message{
			Role: schema.Assistant,
			ResponseMeta: &schema.ResponseMeta{
				Usage: &schema.TokenUsage{
					PromptTokens:       13,
					CompletionTokens:   9,
					PromptTokenDetails: schema.PromptTokenDetails{CachedTokens: 5, CacheWriteTokens: 4},
				},
			},
		}, nil) {
			return
		}
		close(started)
		<-ctx.Done()
		sw.Send(nil, ctx.Err())
	}}

	ctx, cancel := context.WithCancel(context.Background())
	var activities []db.Activity
	done := make(chan error, 1)
	go func() {
		_, _, err := captureRun(ctx, runner.Options{
			Model:      cm,
			Settlement: &middleware.SettlementConfig{MaxTurns: 1},
		}, "test", func(a db.Activity) {
			activities = append(activities, a)
		})
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("captureRun error=%v, want context canceled", err)
	}
	assertCapturedResultUsage(t, activities, 13, 9, 5, 4)
}

func assertCapturedResultUsage(t *testing.T, activities []db.Activity, input, output, read, write int) {
	t.Helper()
	results := 0
	for _, activity := range activities {
		if activity.Kind != "result" {
			continue
		}
		results++
		if activity.InputTokens == nil || *activity.InputTokens != input ||
			activity.OutputTokens == nil || *activity.OutputTokens != output ||
			activity.CacheReadTokens == nil || *activity.CacheReadTokens != read ||
			activity.CacheWriteTokens == nil || *activity.CacheWriteTokens != write {
			t.Fatalf("result usage=%+v, want input=%d output=%d read=%d write=%d", activity, input, output, read, write)
		}
	}
	if results != 1 {
		t.Fatalf("result activity count=%d, activities=%+v", results, activities)
	}
}

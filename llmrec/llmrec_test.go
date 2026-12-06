package llmrec

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	einomodel "github.com/Autumn-27/artex/internal/einoruntime/model"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
)

type completeChatModel struct{}

var _ model.ToolCallingChatModel = (*completeChatModel)(nil)

func (completeChatModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return completeChatModel{}, nil
}

func (completeChatModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Close()
	return sr, nil
}

func (completeChatModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return &schema.Message{
		Role:             schema.Assistant,
		Content:          "answer",
		ReasoningContent: "reasoning",
		ResponseMeta: &schema.ResponseMeta{
			FinishReason: "stop",
			Usage:        &schema.TokenUsage{PromptTokens: 7, CompletionTokens: 3},
		},
	}, nil
}

func TestTaskIDContextUsesExplicitRegistryID(t *testing.T) {
	ctx := WithTaskID(context.Background(), " 42 ")
	if got := TaskIDFrom(ctx); got != "42" {
		t.Fatalf("TaskIDFrom()=%q want 42", got)
	}
	if got := TaskIDFrom(WithTaskID(ctx, "   ")); got != "42" {
		t.Fatalf("blank task id should preserve parent context, got %q", got)
	}
	if got := TaskIDFrom(nil); got != "" {
		t.Fatalf("nil context returned %q", got)
	}
}

func TestParseSessionFallbackIsExplorationScoped(t *testing.T) {
	taskID, worker := parseSession("exp12-worker-i99")
	if taskID != "12" || worker != "worker" {
		t.Fatalf("parseSession()=(%q,%q)", taskID, worker)
	}
	if taskID, worker := parseSession("not-a-task"); taskID != "" || worker != "" {
		t.Fatalf("unexpected non-session parse: (%q,%q)", taskID, worker)
	}
}

func TestCompleteForwardsAtomicResponse(t *testing.T) {
	recorder := Wrap(completeChatModel{}, nil, "model", "profile", "", "", func() bool { return false })
	msg, err := recorder.Generate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Generate() error: %v", err)
	}
	if msg.Content != "answer" {
		t.Fatalf("Generate() text=%q want answer", msg.Content)
	}
	if msg.ResponseMeta.FinishReason != "stop" {
		t.Fatalf("Generate() stop reason=%q want stop", msg.ResponseMeta.FinishReason)
	}
	if msg.ResponseMeta.Usage.PromptTokens != 7 || msg.ResponseMeta.Usage.CompletionTokens != 3 {
		t.Fatalf("Generate() usage=%+v", msg.ResponseMeta.Usage)
	}
}

type meteredStreamChatModel struct{ completeChatModel }

func (meteredStreamChatModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, sw := schema.Pipe[*schema.Message](4)
	go func() {
		defer sw.Close()
		if sw.Send(&schema.Message{
			Role:         schema.Assistant,
			ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 23}},
		}, nil) {
			return
		}
		if sw.Send(&schema.Message{
			Role:         schema.Assistant,
			Content:      "ok",
			ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 23, CompletionTokens: 5}},
		}, nil) {
			return
		}
		sw.Send(&schema.Message{
			Role:         schema.Assistant,
			ResponseMeta: &schema.ResponseMeta{FinishReason: "stop"},
		}, nil)
	}()
	return sr, nil
}

func TestSideUsageRecordedOnceOnConsumerCancellation(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "llmrec.sqlite")
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if err = pg.EnsureLLMUsageTable(); err != nil {
		t.Fatal(err)
	}
	for _, early := range []bool{false, true} {
		profile := "btw-metering-" + uuid.NewString()
		ctx, cancel := context.WithCancel(einomodel.WithSessionID(t.Context(), "exp0-btw-test"))
		recorder := Wrap(meteredStreamChatModel{}, pg, "fixture", profile, "", "", func() bool { return false })
		sr, err := recorder.Stream(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for {
			chunk, rErr := sr.Recv()
			if errors.Is(rErr, io.EOF) {
				break
			}
			if rErr != nil {
				t.Fatal(rErr)
			}
			if early && chunk != nil && chunk.Content == "ok" {
				cancel()
				break
			}
		}
		sr.Close()
		cancel()

		// Wait briefly for recorder's pipe goroutine to finish persisting the row.
		var count, input, output int
		var worker, status string
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			err = pg.QueryRow(`SELECT count(*),coalesce(max(input_tokens),0),coalesce(max(output_tokens),0),coalesce(max(worker),''),coalesce(max(status),'')
FROM llm_usage WHERE profile_name=$1`, profile).Scan(&count, &input, &output, &worker, &status)
			if err == nil && count >= 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_, _ = pg.Exec(`DELETE FROM llm_usage WHERE profile_name=$1`, profile)
		if err != nil {
			t.Fatal(err)
		}
		wantStatus := "ok"
		if early {
			wantStatus = "error"
		}
		if count != 1 || input != 23 || output != 5 || worker != "btw" || status != wantStatus {
			t.Fatalf("early=%v: count=%d usage=%d/%d worker=%q status=%q", early, count, input, output, worker, status)
		}
	}
}

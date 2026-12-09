package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
)

type chunkedDeltaModel struct {
	chunks []*schema.Message
}

func (m *chunkedDeltaModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func (m *chunkedDeltaModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	return schema.ConcatMessages(m.chunks)
}

func (m *chunkedDeltaModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, sw := schema.Pipe[*schema.Message](len(m.chunks) + 1)
	go func() {
		defer sw.Close()
		for _, c := range m.chunks {
			sw.Send(c, nil)
		}
	}()
	return sr, nil
}

func TestCaptureRunStreamsDeltasWithoutExtraPersistedActivities(t *testing.T) {
	cm := &chunkedDeltaModel{
		chunks: []*schema.Message{
			{Role: schema.Assistant, ReasoningContent: "step 1 "},
			{Role: schema.Assistant, ReasoningContent: "step 2"},
			{Role: schema.Assistant, Content: "hello "},
			{Role: schema.Assistant, Content: "world"},
		},
	}

	type deltaItem struct{ kind, text string }
	var (
		mu         sync.Mutex
		deltas     []deltaItem
		activities []db.Activity
	)

	ctx := WithDeltaSink(context.Background(), func(kind, text string) {
		mu.Lock()
		deltas = append(deltas, deltaItem{kind: kind, text: text})
		mu.Unlock()
	})

	text, _, err := captureRun(ctx, runner.Options{
		Name:  "delta-test",
		Model: cm,
	}, "hi", func(a db.Activity) {
		mu.Lock()
		activities = append(activities, a)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("captureRun error: %v", err)
	}
	if text != "hello world" {
		t.Fatalf("text = %q, want %q", text, "hello world")
	}

	wantDeltas := []deltaItem{
		{kind: "thinking", text: "step 1 "},
		{kind: "thinking", text: "step 2"},
		{kind: "text", text: "hello "},
		{kind: "text", text: "world"},
	}
	if len(deltas) != len(wantDeltas) {
		t.Fatalf("deltas = %+v, want %+v", deltas, wantDeltas)
	}
	for i := range wantDeltas {
		if deltas[i] != wantDeltas[i] {
			t.Fatalf("delta[%d] = %+v, want %+v", i, deltas[i], wantDeltas[i])
		}
	}

	// Persisted activities must remain coalesced (one thinking + one result, no per-token rows).
	if len(activities) != 2 {
		t.Fatalf("expected 2 coalesced activities (thinking + result), got %d: %+v", len(activities), activities)
	}
	if activities[0].Kind != "thinking" || activities[0].Detail != "step 1 step 2" {
		t.Fatalf("unexpected activity[0]: %+v", activities[0])
	}
	if activities[1].Kind != "result" || activities[1].Detail != "hello world" {
		t.Fatalf("unexpected activity[1]: %+v", activities[1])
	}
}

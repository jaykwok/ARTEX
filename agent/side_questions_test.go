package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/einoruntime/checkpoint"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type sideAgentChatModel struct {
	calls int
	path  string
}

var _ model.ToolCallingChatModel = (*sideAgentChatModel)(nil)

func (p *sideAgentChatModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return p, nil
}

func (p *sideAgentChatModel) Stream(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := p.Generate(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
}

func (p *sideAgentChatModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	p.calls++
	if p.calls == 1 {
		input, _ := json.Marshal(map[string]string{"file_path": p.path})
		return &schema.Message{
			Role: schema.Assistant,
			ToolCalls: []schema.ToolCall{{
				ID:       "fixture-read",
				Type:     "function",
				Function: schema.FunctionCall{Name: "Read", Arguments: string(input)},
			}},
			ResponseMeta: &schema.ResponseMeta{FinishReason: "tool_use"},
		}, nil
	}
	return &schema.Message{
		Role:         schema.Assistant,
		Content:      "main finished",
		ResponseMeta: &schema.ResponseMeta{FinishReason: "end_turn"},
	}, nil
}

func TestSideActualChatCheckpointToolResultAndSessionIsolation(t *testing.T) {
	d := testDB(t)
	defer d.Close()
	sessions := checkpoint.NewSessionStore(d)

	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{true: "stream", false: "atomic"}[streaming], func(t *testing.T) {
			conv, err := d.CreateConversation("mainagent", "side-isolation", nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.DeleteConversation(conv.ID) })
			sessionID := fmt.Sprintf("conv-%d", conv.ID)

			dir := t.TempDir()
			file := filepath.Join(dir, "asset.txt")
			if err := os.WriteFile(file, []byte("controlled-homepage-result"), 0600); err != nil {
				t.Fatal(err)
			}
			p := &sideAgentChatModel{path: file}
			bound := sidequestion.Bind(p, sidequestion.Model{Model: "fixture", Streaming: streaming})
			chat := NewChatAgent(bound, "fixture", dir, sessions, 100000)
			chat.SetNonStreaming(func() bool { return !streaming })
			var snapshots []sidequestion.Snapshot
			var activities []db.Activity
			ctx := sidequestion.WithPublisher(t.Context(), func(s sidequestion.Snapshot) { snapshots = append(snapshots, s) })
			if _, err := chat.Chat(ctx, "mainagent", sessionID, "Read the local fixture", 5, time.Minute, false, func(a db.Activity) { activities = append(activities, a) }); err != nil {
				t.Fatal(err)
			}
			if len(snapshots) < 3 {
				t.Fatalf("actual Chat missed capture hooks: %d", len(snapshots))
			}
			last := snapshots[len(snapshots)-1]
			raw, _ := json.Marshal(last)
			if last.Parent.ConversationID != conv.ID || !strings.Contains(string(raw), "controlled-homepage-result") || !strings.Contains(string(raw), "main finished") {
				t.Fatalf("missing real tool result/final reply: %s", raw)
			}
			beforeMsgs, err := sessions.Load(t.Context(), sessionID)
			if err != nil || len(beforeMsgs) == 0 {
				t.Fatalf("session history not saved: %d %v", len(beforeMsgs), err)
			}
			before, _ := json.Marshal(beforeMsgs)

			count := len(activities)
			tools := 0
			for _, a := range activities {
				if a.Kind == "tool_use" {
					tools++
				}
			}
			if tools != 1 {
				t.Fatalf("main fixture tool executions: %d", tools)
			}
			req, err := sidequestion.BuildRequest(last, nil, "side-only-question")
			if err != nil {
				t.Fatal(err)
			}
			// Reset the fake to request another Read; the side executor cannot run it.
			p.calls = 0
			p.path = filepath.Join(dir, "nonexistent")
			answer, err := (sidequestion.SideQuestionService{Provider: bound}).Answer(t.Context(), req, streaming, nil)
			if err != nil || !answer.ToolUse || p.calls != 1 || !strings.Contains(answer.Text, "不能执行工具") {
				t.Fatalf("tool denial %+v %v", answer, err)
			}
			afterMsgs, err := sessions.Load(t.Context(), sessionID)
			if err != nil {
				t.Fatal(err)
			}
			after, _ := json.Marshal(afterMsgs)
			if string(before) != string(after) || len(activities) != count {
				t.Fatal("side question modified main session/activity")
			}
			if len(snapshots) == 0 || snapshots[len(snapshots)-1].Version != last.Version {
				t.Fatal("side request replaced main checkpoint")
			}
		})
	}
}

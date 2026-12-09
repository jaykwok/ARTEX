package middleware

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudwego/eino/adk"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

func TestPruneHistoricalImagesKeepsLatestN(t *testing.T) {
	var msgs []*schema.Message
	for i := 1; i <= 6; i++ {
		b64 := fmt.Sprintf("IMG_%d", i)
		msgs = append(msgs, &schema.Message{
			Role:       schema.Tool,
			ToolCallID: fmt.Sprintf("call_%d", i),
			ToolName:   "Read",
			UserInputMultiContent: []schema.MessageInputPart{
				{Type: schema.ChatMessagePartTypeText, Text: fmt.Sprintf("loaded %d", i)},
				{
					Type: schema.ChatMessagePartTypeImageURL,
					Image: &schema.MessageInputImage{
						MessagePartCommon: schema.MessagePartCommon{Base64Data: &b64, MIMEType: "image/jpeg"},
					},
					Extra: map[string]any{"path": fmt.Sprintf("shot-%d.png", i)},
				},
			},
		})
	}

	pruned, changed := PruneHistoricalImages(msgs, 3)
	if !changed {
		t.Fatal("expected pruning to report changed=true")
	}
	// First 3 images should be replaced by text placeholders referencing shot-1..3.png.
	for i := 0; i < 3; i++ {
		for _, p := range pruned[i].UserInputMultiContent {
			if p.Type == schema.ChatMessagePartTypeImageURL {
				t.Fatalf("message %d still contains inline image after pruning", i)
			}
		}
		got := einotools.MessageDisplayText(pruned[i])
		wantPath := fmt.Sprintf("shot-%d.png", i+1)
		if !strings.Contains(got, wantPath) || !strings.Contains(got, "历史图片已从上下文省去") {
			t.Fatalf("message %d missing pruned placeholder: %q", i, got)
		}
	}
	// Latest 3 images (shot-4..6.png) must stay intact.
	for i := 3; i < 6; i++ {
		foundImg := false
		for _, p := range pruned[i].UserInputMultiContent {
			if p.Type == schema.ChatMessagePartTypeImageURL && p.Image != nil && p.Image.Base64Data != nil {
				foundImg = true
			}
		}
		if !foundImg {
			t.Fatalf("recent message %d lost its inline image", i)
		}
	}
	// Calling again on already-pruned history is a no-op.
	if _, changedAgain := PruneHistoricalImages(pruned, 3); changedAgain {
		t.Fatal("expected second prune pass to be a no-op")
	}
}

type denyAllGuardEval struct{}

func (denyAllGuardEval) DrainSteer(context.Context) (string, bool) { return "", false }
func (denyAllGuardEval) PreToolUse(context.Context, string, json.RawMessage) GuardVerdict {
	return GuardVerdict{Action: "deny", Reason: "blocked by policy"}
}
func (denyAllGuardEval) CreatePendingApproval(context.Context, string, json.RawMessage, GuardVerdict) (int64, error) {
	return 0, nil
}
func (denyAllGuardEval) PostToolUse(context.Context, string, json.RawMessage, string, bool) {}

func TestGuardInterruptMiddlewareWrapsEnhancedTool(t *testing.T) {
	mw := NewGuardInterruptMiddleware(denyAllGuardEval{})
	called := false
	ep, err := mw.WrapEnhancedInvokableToolCall(
		context.Background(),
		func(context.Context, *schema.ToolArgument, ...einotool.Option) (*schema.ToolResult, error) {
			called = true
			return einotools.ToolResultFromText("should not run"), nil
		},
		&adk.ToolContext{Name: "mcp__browser__browser_take_screenshot", CallID: "c1"},
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ep(context.Background(), &schema.ToolArgument{Text: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("denied EnhancedInvokableTool should not execute")
	}
	if got := einotools.ToolResultText(res); !strings.Contains(got, "blocked by policy") {
		t.Fatalf("unexpected block result: %q", got)
	}
}

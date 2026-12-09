package middleware

import (
	"context"
	"fmt"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/jaykwok/artex/internal/einoruntime/media"
)

// DefaultMaxRetainedImages bounds how many historical multimodal images stay
// inline with full base64 payloads across turns; older images degrade to compact
// text placeholders pointing back to their workspace path so Read can reload them.
const DefaultMaxRetainedImages = 4

// VisionPruneMiddleware keeps conversation history and SQLite session storage
// bounded by retaining full base64 data only for the most recent N images.
type VisionPruneMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	maxRetained int
}

// NewVisionPruneMiddleware constructs a history image pruner keeping up to
// maxRetained recent images (<=0 uses DefaultMaxRetainedImages).
func NewVisionPruneMiddleware(maxRetained int) *VisionPruneMiddleware {
	if maxRetained <= 0 {
		maxRetained = DefaultMaxRetainedImages
	}
	return &VisionPruneMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		maxRetained:                  maxRetained,
	}
}

func (m *VisionPruneMiddleware) BeforeModelRewriteState(
	ctx context.Context,
	state *adk.ChatModelAgentState,
	_ *adk.ModelContext,
) (context.Context, *adk.ChatModelAgentState, error) {
	if m == nil || state == nil || len(state.Messages) == 0 {
		return ctx, state, nil
	}
	pruned, changed := PruneHistoricalImages(state.Messages, m.maxRetained)
	if changed {
		state.Messages = pruned
	}
	return ctx, state, nil
}

// PruneHistoricalImages retains the most recent maxRetained inline images across
// msgs and replaces any older image parts with compact path placeholders. It
// returns the original slice unchanged (changed=false) when already within budget.
func PruneHistoricalImages(msgs []*schema.Message, maxRetained int) ([]*schema.Message, bool) {
	if maxRetained <= 0 {
		maxRetained = DefaultMaxRetainedImages
	}
	total := 0
	for _, msg := range msgs {
		if msg == nil {
			continue
		}
		for _, p := range msg.UserInputMultiContent {
			if isInlineImagePart(p) {
				total++
			}
		}
	}
	if total <= maxRetained {
		return msgs, false
	}

	dropCount := total - maxRetained
	out := make([]*schema.Message, len(msgs))
	for i, msg := range msgs {
		if msg == nil || len(msg.UserInputMultiContent) == 0 || dropCount <= 0 {
			out[i] = msg
			continue
		}
		msgHasInline := false
		for _, p := range msg.UserInputMultiContent {
			if isInlineImagePart(p) {
				msgHasInline = true
				break
			}
		}
		if !msgHasInline {
			out[i] = msg
			continue
		}
		cp := *msg
		newParts := make([]schema.MessageInputPart, 0, len(msg.UserInputMultiContent))
		for _, p := range msg.UserInputMultiContent {
			if dropCount > 0 && isInlineImagePart(p) {
				dropCount--
				path := media.ImagePartPath(p)
				note := "[历史图片已从上下文省去，如需再次查看请用 Read 读取对应文件]"
				if path != "" {
					note = fmt.Sprintf("[历史图片已从上下文省去，路径: %s，如需再次查看请用 Read 读取]", path)
				}
				newParts = append(newParts, schema.MessageInputPart{
					Type: schema.ChatMessagePartTypeText,
					Text: note,
				})
				continue
			}
			newParts = append(newParts, p)
		}
		cp.UserInputMultiContent = newParts
		out[i] = &cp
	}
	return out, true
}

func isInlineImagePart(p schema.MessageInputPart) bool {
	if p.Type != schema.ChatMessagePartTypeImageURL || p.Image == nil {
		return false
	}
	return (p.Image.Base64Data != nil && *p.Image.Base64Data != "") ||
		(p.Image.URL != nil && *p.Image.URL != "")
}

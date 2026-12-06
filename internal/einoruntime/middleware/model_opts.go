package middleware

import (
	"context"

	einomodel "github.com/Autumn-27/artex/internal/einoruntime/model"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// ModelOptionsMiddleware injects per-run Eino model.Options (Anthropic
// DynamicBoundary cache breakpoint, MaxTokens output cap, NonStreaming mode)
// cleanly on every main model call without altering state messages.
type ModelOptionsMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	opts []model.Option
}

// NewModelOptionsMiddleware creates a middleware attaching default model options.
func NewModelOptionsMiddleware(dynamicBoundary, maxTokens int, nonStreaming bool) *ModelOptionsMiddleware {
	var opts []model.Option
	if dynamicBoundary > 0 {
		opts = append(opts, einomodel.WithDynamicBoundary(dynamicBoundary))
	}
	if maxTokens > 0 {
		opts = append(opts, model.WithMaxTokens(maxTokens))
	}
	if nonStreaming {
		opts = append(opts, einomodel.WithNonStreaming(true))
	}
	return &ModelOptionsMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		opts:                         opts,
	}
}

func (m *ModelOptionsMiddleware) WrapModel(_ context.Context, inner model.BaseChatModel, _ *adk.ModelContext) (model.BaseChatModel, error) {
	if m == nil || len(m.opts) == 0 {
		return inner, nil
	}
	return &defaultOptsModel{inner: inner, opts: m.opts}, nil
}

type defaultOptsModel struct {
	inner model.BaseChatModel
	opts  []model.Option
}

func (d *defaultOptsModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	merged := append(append([]model.Option(nil), d.opts...), opts...)
	return d.inner.Generate(ctx, input, merged...)
}

func (d *defaultOptsModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	merged := append(append([]model.Option(nil), d.opts...), opts...)
	return d.inner.Stream(ctx, input, merged...)
}

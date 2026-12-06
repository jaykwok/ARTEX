package middleware

import (
	"context"
	"errors"
	"io"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// SideQuestionSnapshot is an immutable checkpoint of a main agent's live model
// conversation captured before and after each main inference step (isolated from
// summarization and judge calls).
type SideQuestionSnapshot struct {
	Messages []*schema.Message
	Tools    []*schema.ToolInfo
}

// SideQuestionMiddleware captures main-turn model inputs and completed outputs
// via WrapModel so auxiliary compaction calls never overwrite the checkpoint.
type SideQuestionMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	publish func(SideQuestionSnapshot)
}

// NewSideQuestionMiddleware builds a side-question capture middleware.
func NewSideQuestionMiddleware(publish func(SideQuestionSnapshot)) *SideQuestionMiddleware {
	return &SideQuestionMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		publish:                      publish,
	}
}

func (m *SideQuestionMiddleware) WrapModel(_ context.Context, inner model.BaseChatModel, _ *adk.ModelContext) (model.BaseChatModel, error) {
	if m == nil || m.publish == nil {
		return inner, nil
	}
	return &sideQuestionModel{inner: inner, publish: m.publish}, nil
}

type sideQuestionModel struct {
	inner   model.BaseChatModel
	publish func(SideQuestionSnapshot)
}

func cloneMessages(in []*schema.Message) []*schema.Message {
	out := make([]*schema.Message, len(in))
	for i, msg := range in {
		if msg == nil {
			continue
		}
		cp := *msg
		if len(msg.ToolCalls) > 0 {
			cp.ToolCalls = append([]schema.ToolCall(nil), msg.ToolCalls...)
		}
		out[i] = &cp
	}
	return out
}

func (s *sideQuestionModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	common := model.GetCommonOptions(nil, opts...)
	base := cloneMessages(input)
	s.publish(SideQuestionSnapshot{Messages: base, Tools: common.Tools})

	msg, err := s.inner.Generate(ctx, input, opts...)
	if err == nil && msg != nil && ctx.Err() == nil {
		after := append(cloneMessages(base), msg)
		s.publish(SideQuestionSnapshot{Messages: after, Tools: common.Tools})
	}
	return msg, err
}

func (s *sideQuestionModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	common := model.GetCommonOptions(nil, opts...)
	base := cloneMessages(input)
	s.publish(SideQuestionSnapshot{Messages: base, Tools: common.Tools})

	innerSR, err := s.inner.Stream(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](16)
	go func() {
		defer innerSR.Close()
		defer sw.Close()
		var chunks []*schema.Message
		for {
			chunk, rErr := innerSR.Recv()
			if errors.Is(rErr, io.EOF) {
				if ctx.Err() == nil && len(chunks) > 0 {
					if merged, mErr := schema.ConcatMessages(chunks); mErr == nil && merged != nil {
						after := append(cloneMessages(base), merged)
						s.publish(SideQuestionSnapshot{Messages: after, Tools: common.Tools})
					}
				}
				return
			}
			if rErr != nil {
				sw.Send(nil, rErr)
				return
			}
			if chunk != nil {
				chunks = append(chunks, chunk)
			}
			if sw.Send(chunk, nil) {
				return
			}
		}
	}()
	return sr, nil
}

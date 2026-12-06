package sidequestion

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/cloudwego/eino/components/model"
)

// SideQuestionService has no harness, tool executor, transcript writer or model
// failover chain. Answer is one completion; Respond adds bounded preparation
// and at most one context-overflow recovery around that completion.
type SideQuestionService struct {
	Provider model.ToolCallingChatModel
}

type Answer struct {
	Text    string
	Usage   Usage
	ToolUse bool
}

func (s SideQuestionService) Answer(ctx context.Context, req Request, streaming bool, update func(Answer)) (out Answer, err error) {
	msgs, opts := requestToEino(req)
	if streaming {
		sr, sErr := s.Provider.Stream(ctx, msgs, opts...)
		if sErr != nil {
			err = sErr
		} else {
			defer sr.Close()
			complete := false
			for {
				chunk, rErr := sr.Recv()
				if errors.Is(rErr, io.EOF) {
					complete = true
					break
				}
				if rErr != nil {
					err = rErr
					break
				}
				if chunk != nil {
					if chunk.Content != "" {
						out.Text += chunk.Content
					}
					if len(chunk.ToolCalls) > 0 {
						out.ToolUse = true
					}
					if chunk.ResponseMeta != nil && chunk.ResponseMeta.Usage != nil {
						mergeMaxUsage(&out.Usage, chunk.ResponseMeta.Usage)
					}
				}
				if update != nil {
					update(out)
				}
				if ctx.Err() != nil {
					err = ctx.Err()
					break
				}
			}
			if err == nil && !complete {
				err = errors.New("模型响应中断，请重新提问")
			}
		}
	} else {
		msg, gErr := s.Provider.Generate(ctx, msgs, opts...)
		err = gErr
		if msg != nil {
			out.Text = msg.Content
			out.ToolUse = len(msg.ToolCalls) > 0
			if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
				out.Usage = usageFromTokenUsage(msg.ResponseMeta.Usage)
			}
		}
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && strings.TrimSpace(out.Text) == "" {
		if out.ToolUse {
			out.Text = "当前旁路提问不能执行工具操作，请在主会话中发出操作请求。"
		} else {
			err = errors.New("模型没有返回回答")
		}
	}
	return out, err
}

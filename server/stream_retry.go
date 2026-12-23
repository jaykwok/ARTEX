package server

import (
	"context"
	"errors"
	"io"
	"log"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jaykwok/artex/agent"
)

// streamRetryProvider 把「提交前流失败 → 同 provider 重放」补到会话聊天路径上。
//
// 这层重试原本只存在于 taskLLMRuntime (task_llm.go),任务的 planner/worker 走得到;
// 会话 (conv-*,auto 等 agent) 直接拿 provider,流一断就 model_error 收场,零重试——
// 用户在「LLM 重试策略」里配的 stream 次数对聊天完全不生效。本包装器复用同一套
// 判定 (sameProviderRetryPolicy / isRetryableStreamError / streamEventCommitsOutput),
// 只在「还没向调用方交付任何输出」时重放,语义与任务路径一致。
//
// 只包在会话用的 provider 外层;任务路径自己已有这层,别重复包。
// 上游 v1.1 起模型层迁到 Eino,这里实现 model.ToolCallingChatModel。
type streamRetryProvider struct {
	inner model.ToolCallingChatModel
	retry agent.RetryConfig
	label string
}

// wrapStreamRetry 给会话 provider 套上 stream 重试。Generate 也一并重试——
// 非流式调用是原子的,任何瞬时失败都可安全重放。
func wrapStreamRetry(inner model.ToolCallingChatModel, cfg agent.Config, label string) model.ToolCallingChatModel {
	if inner == nil {
		return nil
	}
	return &streamRetryProvider{inner: inner, retry: cfg.Retry, label: label}
}

func (p *streamRetryProvider) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	inner, err := p.inner.WithTools(tools)
	if err != nil {
		return nil, err
	}
	return &streamRetryProvider{inner: inner, retry: p.retry, label: p.label}, nil
}

func (p *streamRetryProvider) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	retries, backoffOf := sameProviderRetryPolicy(p.retry)
	for attempt := 0; ; attempt++ {
		msg, err := p.inner.Generate(ctx, input, opts...)
		if err == nil || ctx.Err() != nil || attempt >= retries || !isRetryableStreamError(err) {
			return msg, err
		}
		backoff := backoffOf(attempt)
		log.Printf("[chat-llm] %s 非流式调用失败,%v 后同 provider 重试 (%d/%d): %v",
			p.label, backoff, attempt+1, retries, err)
		if sleepCtx(ctx, backoff) {
			return msg, err
		}
	}
}

func (p *streamRetryProvider) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	retries, backoffOf := sameProviderRetryPolicy(p.retry)
	for attempt := 0; ; attempt++ {
		sr, err := p.inner.Stream(ctx, input, opts...)
		if err == nil {
			// 逐块缓冲到第一个「实质输出」(正文/思考/工具调用/结束原因)为止。
			// 到达前断流 → 关掉这条流,退避后原样重放,调用方什么都还没收到。
			var pending []*schema.Message
			for {
				chunk, rErr := sr.Recv()
				if rErr == nil {
					pending = append(pending, chunk)
					if msgCommitsOutput(chunk) {
						// 已交付:把缓冲和剩余部分接到调用方的流上,之后的错误原样透出。
						outReader, outWriter := schema.Pipe[*schema.Message](0)
						go func(src *schema.StreamReader[*schema.Message]) {
							defer src.Close()
							defer outWriter.Close()
							for _, b := range pending {
								if outWriter.Send(b, nil) {
									return
								}
							}
							for {
								next, nr := src.Recv()
								if errors.Is(nr, io.EOF) {
									return
								}
								if nr != nil {
									outWriter.Send(nil, nr)
									return
								}
								if outWriter.Send(next, nil) {
									return
								}
							}
						}(sr)
						return outReader, nil
					}
					continue
				}
				sr.Close()
				if errors.Is(rErr, io.EOF) {
					// 整条流都没有实质输出(非流式单帧之外的空流):按原样交给调用方。
					return schema.StreamReaderFromArray(pending), nil
				}
				err = rErr
				break
			}
		}
		if ctx.Err() != nil || attempt >= retries || !isRetryableStreamError(err) {
			return nil, err
		}
		backoff := backoffOf(attempt)
		log.Printf("[chat-llm] %s 提交前流失败,%v 后同 provider 重试 (%d/%d): %v",
			p.label, backoff, attempt+1, retries, err)
		if sleepCtx(ctx, backoff) {
			return nil, err
		}
	}
}

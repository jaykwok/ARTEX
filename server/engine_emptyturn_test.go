package server

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/internal/einoruntime/middleware"
	"github.com/cloudwego/eino/schema"
)

// 空转回合(仅思考、无正文无工具)的识别与续跑，见 steerHooks.CheckStop。

func assistantThinking(text string) *schema.Message {
	return &schema.Message{Role: schema.Assistant, ReasoningContent: text}
}

func TestIsThinkingOnlyTurn(t *testing.T) {
	toolUse := &schema.Message{
		Role:             schema.Assistant,
		ReasoningContent: "先扫端口",
		ToolCalls:        []schema.ToolCall{{ID: "t1", Function: schema.FunctionCall{Name: "run_nuclei"}}},
	}
	cases := []struct {
		name string
		msgs []*schema.Message
		want bool
	}{
		{"仅思考", []*schema.Message{schema.UserMessage("开始"), assistantThinking("想想")}, true},
		{"思考+工具", []*schema.Message{schema.UserMessage("开始"), toolUse}, false},
		{"思考+正文", []*schema.Message{assistantThinking("想想"), {
			Role:             schema.Assistant,
			ReasoningContent: "x",
			Content:          "结论",
		}}, false},
		{"正文只有空白字符", []*schema.Message{{
			Role:             schema.Assistant,
			ReasoningContent: "x",
			Content:          "  \n ",
		}}, true},
		{"完全空的 assistant 回合", []*schema.Message{{Role: schema.Assistant}}, true},
		{"最后一条是工具结果", []*schema.Message{toolUse, schema.ToolMessage("ok", "t1")}, false},
		{"没有 assistant 消息", []*schema.Message{schema.UserMessage("开始")}, false},
		{"空历史", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isThinkingOnlyTurn(c.msgs); got != c.want {
				t.Fatalf("isThinkingOnlyTurn = %v, want %v", got, c.want)
			}
		})
	}
}

// fakeHooks 是一个可编程的 inner GuardEvaluator + StopEvaluator，用来验证 steerHooks 对 inner 决定的尊重。
type fakeHooks struct {
	prevent  bool
	blocking []string
	msg      string
}

func (f fakeHooks) DrainSteer(context.Context) (string, bool) { return "", false }
func (f fakeHooks) PreToolUse(context.Context, string, json.RawMessage) middleware.GuardVerdict {
	return middleware.GuardVerdict{Action: "allow"}
}
func (f fakeHooks) CreatePendingApproval(context.Context, string, json.RawMessage, middleware.GuardVerdict) (int64, error) {
	return 0, nil
}
func (f fakeHooks) PostToolUse(context.Context, string, json.RawMessage, string, bool) {}
func (f fakeHooks) CheckStop(context.Context, []*schema.Message) (bool, []string, string) {
	return f.prevent, f.blocking, f.msg
}

func TestSteerHooksStopNudgesEmptyTurn(t *testing.T) {
	empty := []*schema.Message{assistantThinking("我应该先枚举子域名")}

	t.Run("空转回合注入续跑指令", func(t *testing.T) {
		h := steerHooks{nudges: &atomic.Int64{}, limit: defaultEmptyTurnNudges, label: "worker-1 · #1"}
		prevent, blocking, _ := h.CheckStop(context.Background(), empty)
		if prevent {
			t.Fatal("空转回合不应硬停")
		}
		if len(blocking) != 1 || blocking[0] != emptyTurnNudge {
			t.Fatalf("blocking = %v, want [emptyTurnNudge]", blocking)
		}
	})

	t.Run("有正文或工具时不介入", func(t *testing.T) {
		h := steerHooks{nudges: &atomic.Int64{}, limit: defaultEmptyTurnNudges}
		normal := []*schema.Message{schema.AssistantMessage("已完成扫描，未发现开放端口", nil)}
		if _, blocking, _ := h.CheckStop(context.Background(), normal); blocking != nil {
			t.Fatalf("正常收场被误判为空转: %v", blocking)
		}
		if n := h.nudges.Load(); n != 0 {
			t.Fatalf("未介入时不应计数, got %d", n)
		}
	})

	t.Run("达到上限后放行收场", func(t *testing.T) {
		const limit = 5
		h := steerHooks{nudges: &atomic.Int64{}, limit: limit}
		for i := 1; i <= limit; i++ {
			if _, blocking, _ := h.CheckStop(context.Background(), empty); len(blocking) != 1 {
				t.Fatalf("第 %d 次应仍在配额内, blocking = %v", i, blocking)
			}
		}
		if _, blocking, _ := h.CheckStop(context.Background(), empty); blocking != nil {
			t.Fatalf("超出上限仍在注入: %v", blocking)
		}
	})

	t.Run("配置关闭时不介入", func(t *testing.T) {
		h := steerHooks{nudges: &atomic.Int64{}, limit: 0}
		if _, blocking, _ := h.CheckStop(context.Background(), empty); blocking != nil {
			t.Fatalf("已关闭仍在注入: %v", blocking)
		}
	})

	t.Run("inner 决定硬停时不叠加", func(t *testing.T) {
		h := steerHooks{inner: fakeHooks{prevent: true, msg: "guard 拒绝收场"}, nudges: &atomic.Int64{}, limit: defaultEmptyTurnNudges}
		prevent, blocking, msg := h.CheckStop(context.Background(), empty)
		if !prevent || msg != "guard 拒绝收场" || blocking != nil {
			t.Fatalf("inner 的硬停被改写: prevent=%v blocking=%v msg=%q", prevent, blocking, msg)
		}
		if n := h.nudges.Load(); n != 0 {
			t.Fatalf("让位给 inner 时不应消耗配额, got %d", n)
		}
	})

	t.Run("inner 已要续跑时不叠加", func(t *testing.T) {
		h := steerHooks{inner: fakeHooks{blocking: []string{"guard 的续跑理由"}}, nudges: &atomic.Int64{}, limit: defaultEmptyTurnNudges}
		_, blocking, _ := h.CheckStop(context.Background(), empty)
		if len(blocking) != 1 || blocking[0] != "guard 的续跑理由" {
			t.Fatalf("inner 的续跑消息被改写: %v", blocking)
		}
	})

	t.Run("未装计数器时行为不变", func(t *testing.T) {
		h := steerHooks{limit: defaultEmptyTurnNudges}
		if _, blocking, _ := h.CheckStop(context.Background(), empty); blocking != nil {
			t.Fatalf("无计数器时不应注入: %v", blocking)
		}
	})
}

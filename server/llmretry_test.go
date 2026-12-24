package server

import (
	"testing"
	"time"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
)

// 没有任何配置时，解析结果必须是全零 —— 也就是 einomodel 各自的内置默认，
// 与「重试可配」这个特性上线之前逐字节一致。
func TestResolveRetryUnconfigured(t *testing.T) {
	got := resolveRetry(db.RetryOverride{}, db.LLMRetryPolicy{})
	if got != (agent.RetryConfig{}) {
		t.Fatalf("resolveRetry=%+v, want zero", got)
	}
	cfg := agent.ConfigFrom("openai", "gpt-4o", "https://example.invalid/v1", "sk-test", "")
	cfg.Retry = got
	cm, err := cfg.NewChatModel()
	if err != nil {
		t.Fatalf("NewChatModel: %v", err)
	}
	mc := cm.(*einomodel.ChatModel).Config()
	if mc.MaxRetries != 0 || mc.EmptyResponseRetries != 0 || mc.StreamRetries != 0 || mc.StreamRetryInterval != 0 {
		t.Fatalf("unexpected non-zero einomodel retry defaults: %+v", mc)
	}
}

// The global policy applies to a profile that overrides nothing and wires all
// three endpoint-level retry layers into einomodel.Config.
func TestResolveRetryFromGlobal(t *testing.T) {
	pol := db.LLMRetryPolicy{
		Connect: db.RetryRule{Attempts: 5, IntervalMS: 2000},
		Empty:   db.RetryRule{Attempts: -1},
		Stream:  db.RetryRule{Attempts: 4, IntervalMS: 1500},
	}
	got := resolveRetry(db.RetryOverride{}, pol)
	want := agent.RetryConfig{
		ConnectAttempts: 5, ConnectInterval: 2 * time.Second,
		EmptyAttempts:  -1,
		StreamAttempts: 4, StreamInterval: 1500 * time.Millisecond,
	}
	if got != want {
		t.Fatalf("resolveRetry=%+v, want %+v", got, want)
	}
	cfg := agent.ConfigFrom("openai-responses", "gpt-5", "https://example.invalid/v1", "sk-test", "")
	cfg.Retry = got
	cm, err := cfg.NewChatModel()
	if err != nil {
		t.Fatalf("NewChatModel: %v", err)
	}
	mc := cm.(*einomodel.ChatModel).Config()
	if mc.MaxRetries != 5 || mc.RetryInterval != 2*time.Second ||
		mc.EmptyResponseRetries != -1 ||
		mc.StreamRetries != 4 || mc.StreamRetryInterval != 1500*time.Millisecond {
		t.Fatalf("einomodel config did not receive resolved retry policy: %+v", mc)
	}
}

// A profile override wins field by field: the pinned count replaces the global
// one, while the interval it left alone still comes from the global policy.
func TestResolveRetryProfileOverridesPerField(t *testing.T) {
	pol := db.LLMRetryPolicy{
		Connect: db.RetryRule{Attempts: 5, IntervalMS: 2000},
		Stream:  db.RetryRule{Attempts: 4, IntervalMS: 1500},
	}
	over := db.RetryOverride{
		Connect: db.RetryRule{Attempts: 1},
		Stream:  db.RetryRule{IntervalMS: 250},
	}
	got := resolveRetry(over, pol)
	if got.ConnectAttempts != 1 || got.ConnectInterval != 2*time.Second {
		t.Fatalf("connect=%d/%v, want 1 attempt inheriting the 2s interval", got.ConnectAttempts, got.ConnectInterval)
	}
	if got.StreamAttempts != 4 || got.StreamInterval != 250*time.Millisecond {
		t.Fatalf("stream=%d/%v, want the global 4 attempts with a pinned 250ms", got.StreamAttempts, got.StreamInterval)
	}
}

// -1 turns the same-provider layer off entirely rather than being mistaken for "unset".
func TestSameProviderRetryDisabled(t *testing.T) {
	cfg := agent.ConfigFrom("openai", "gpt-4o", "https://example.invalid/v1", "sk-test", "")
	cfg.Retry = agent.RetryConfig{StreamAttempts: -1}
	cm, err := cfg.NewChatModel()
	if err != nil {
		t.Fatalf("NewChatModel: %v", err)
	}
	if got := cm.(*einomodel.ChatModel).Config().StreamRetries; got != -1 {
		t.Fatalf("StreamRetries=%d, want -1 (disabled)", got)
	}
}

// Values beyond the sane range are clamped on the way into the DB, so a hostile
// or fat-fingered payload can't park a worker for a day.
func TestRetryRuleClamp(t *testing.T) {
	pol := db.LLMRetryPolicy{
		Connect: db.RetryRule{Attempts: -50, IntervalMS: -1},
		Stream:  db.RetryRule{Attempts: 9999, IntervalMS: 99_999_999},
	}
	got := resolveRetry(db.RetryOverride{}, pol.Clamped())
	if got.ConnectAttempts != -1 || got.ConnectInterval != 0 {
		t.Fatalf("connect=%d/%v, want -1 attempts and no interval", got.ConnectAttempts, got.ConnectInterval)
	}
	if got.StreamAttempts != 20 || got.StreamInterval != time.Hour {
		t.Fatalf("stream=%d/%v, want the 20-attempt / 1h caps", got.StreamAttempts, got.StreamInterval)
	}
}

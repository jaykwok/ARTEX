package agent

import (
	"testing"

	einomodel "github.com/Autumn-27/artex/internal/einoruntime/model"
)

func TestConfigFromOpenAIResponses(t *testing.T) {
	c := ConfigFrom("openai-responses", "gpt-5", "https://gw.example/v1/responses", "sk-x", "")
	if c.Format != einomodel.FormatOpenAIResponses {
		t.Fatalf("format=%v, want FormatOpenAIResponses", c.Format)
	}
	if c.BaseURL != "https://gw.example/v1" {
		t.Fatalf("base_url=%q, want the /responses suffix stripped", c.BaseURL)
	}
	if c.Provider() != "openai-responses" {
		t.Fatalf("Provider()=%q", c.Provider())
	}
	if !c.Stream {
		t.Fatal("Stream should default true")
	}
	if _, err := c.NewChatModel(); err != nil {
		t.Fatalf("NewChatModel: %v", err)
	}
}

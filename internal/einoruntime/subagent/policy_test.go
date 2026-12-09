package subagent

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func stubTool(name string, readOnly bool) einotool.BaseTool {
	return einotools.NewFuncTool(name, name, map[string]any{"type": "object"}, readOnly, true,
		func(context.Context, string) (string, error) { return "ok", nil })
}

func TestFilterReadOnlyToolsHardStripsMutatingAndRecursiveTools(t *testing.T) {
	in := []einotool.BaseTool{
		stubTool("Read", true),
		stubTool("Grep", true),
		stubTool("traffic_search", true),
		stubTool("Bash", true),        // read-only flag cannot bypass the deny list
		stubTool("WebFetch", true),    // supports POST/PUT/DELETE
		stubTool("Agent", true),       // recursive
		stubTool("RunWorkflow", true), // recursive
		stubTool("shell_open", true),  // exec prefix
		stubTool("create_custom_tool", true),
		stubTool("record_fact", true),
		stubTool("insert_assets", true),
		stubTool("Write", false),
	}
	got := FilterReadOnlyTools(in)
	names := make([]string, len(got))
	for i, tool := range got {
		names[i] = einotools.ToolName(tool)
	}
	want := []string{"Read", "Grep", "traffic_search"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("kept tools = %v, want %v", names, want)
	}
}

func TestAgentToolRejectsUnknownRoleAndDepthAsText(t *testing.T) {
	f := NewFactory(Config{
		Roles: map[string]RoleSpec{"recon": {Key: "recon", Name: "recon"}},
		Run:   func(context.Context, RoleSpec, string) (string, error) { return "ok", nil },
	})
	tool := NewAgentTool(f).(einotool.InvokableTool)

	out, err := tool.InvokableRun(context.Background(), `{"role":"bogus","task":"x"}`)
	if err != nil || !strings.HasPrefix(out, "Error:") {
		t.Fatalf("unknown role: out=%q err=%v", out, err)
	}
	out, err = tool.InvokableRun(withDepth(context.Background(), maxDepth), `{"role":"recon","task":"x"}`)
	if err != nil || !strings.HasPrefix(out, "Error:") {
		t.Fatalf("depth: out=%q err=%v", out, err)
	}
}

type askOnlyGuard struct {
	pendingCalls atomic.Int32
	steerCalls   atomic.Int32
}

func (g *askOnlyGuard) DrainSteer(context.Context) (string, bool) {
	g.steerCalls.Add(1)
	return "parent steer directive", true
}
func (g *askOnlyGuard) PreToolUse(_ context.Context, toolName string, _ json.RawMessage) middleware.GuardVerdict {
	if toolName == "Read" {
		return middleware.GuardVerdict{Action: "ask", Reason: "sensitive file"}
	}
	return middleware.GuardVerdict{Action: "allow"}
}
func (g *askOnlyGuard) CreatePendingApproval(context.Context, string, json.RawMessage, middleware.GuardVerdict) (int64, error) {
	g.pendingCalls.Add(1)
	return 99, nil
}
func (g *askOnlyGuard) PostToolUse(context.Context, string, json.RawMessage, string, bool) {}

type subagentFakeModel struct {
	calls        atomic.Int32
	sawToolReply string
}

func (m *subagentFakeModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}
func (m *subagentFakeModel) Generate(_ context.Context, msgs []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	if m.calls.Add(1) == 1 {
		i0 := 0
		return schema.AssistantMessage("", []schema.ToolCall{
			{Index: &i0, ID: "c_read", Type: "function", Function: schema.FunctionCall{Name: "Read", Arguments: `{"file_path":"secret.txt"}`}},
		}), nil
	}
	for _, msg := range msgs {
		if msg.Role == schema.Tool && msg.ToolCallID == "c_read" {
			m.sawToolReply = msg.Content
		}
	}
	return schema.AssistantMessage("blocked cleanly, reported back to parent", nil), nil
}
func (m *subagentFakeModel) Stream(ctx context.Context, msgs []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, msgs, opts...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr, nil
}

func TestSubagentDowngradesAskVerdictToDenyWithoutCreatingPending(t *testing.T) {
	var readInvoked atomic.Int32
	readTool := einotools.NewFuncTool("Read", "read file", map[string]any{
		"type":       "object",
		"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
	}, true, true, func(context.Context, string) (string, error) {
		readInvoked.Add(1)
		return "secret", nil
	})
	guard := &askOnlyGuard{}
	fm := &subagentFakeModel{}
	f := NewFactory(Config{
		Roles: map[string]RoleSpec{
			"recon": {Key: "recon", Name: "recon", SystemPrompt: "readonly recon", Model: fm, MaxTurns: 4},
		},
		Tools:        []einotool.BaseTool{readTool},
		Guard:        guard,
		NonStreaming: true,
	})

	text, err := f.RunSubagent(context.Background(), "recon", "inspect secret.txt", "")
	if err != nil {
		t.Fatalf("RunSubagent failed on ask rule: %v", err)
	}
	if guard.pendingCalls.Load() != 0 {
		t.Fatalf("CreatePendingApproval called %d times; want 0", guard.pendingCalls.Load())
	}
	if guard.steerCalls.Load() != 0 {
		t.Fatalf("subagent stole parent DrainSteer %d times; want 0", guard.steerCalls.Load())
	}
	if readInvoked.Load() != 0 {
		t.Fatalf("Read executed %d times despite ask->deny; want 0", readInvoked.Load())
	}
	if !strings.Contains(fm.sawToolReply, "只读子代理不支持交互式审批") {
		t.Fatalf("unexpected downgraded block reply: %q", fm.sawToolReply)
	}
	if !strings.Contains(text, "blocked cleanly") {
		t.Fatalf("unexpected subagent output: %q", text)
	}
}

func TestAgentToolRoleEnumOrderIsDeterministic(t *testing.T) {
	f := NewFactory(Config{
		Roles: map[string]RoleSpec{
			"traffic_analyst": {Key: "traffic_analyst", Name: "traffic"},
			"recon":           {Key: "recon", Name: "recon"},
		},
	})
	for i := 0; i < 20; i++ {
		info, err := NewAgentTool(f).Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		js, err := info.ParamsOneOf.ToJSONSchema()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(js)
		if !strings.Contains(string(b), `"enum":["recon","traffic_analyst"]`) {
			t.Fatalf("role enum not deterministically sorted on run %d: %s", i, b)
		}
	}
}

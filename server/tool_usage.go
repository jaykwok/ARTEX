package server

import (
	"context"
	"log"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	einotools "github.com/Autumn-27/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

type toolUsageRecorder interface {
	InsertToolUsage(*db.ToolUsage) error
}

// meteredTool records one row immediately before a catalog tool is invoked. It
// delegates Info and metadata interfaces so schema overrides, defaults, and
// read-only/concurrency behavior remain unchanged.
type meteredTool struct {
	inner    einotool.InvokableTool
	recorder toolUsageRecorder
	toolKey  string
	agentKey string
	ri       agent.RunInfo
}

var _ einotool.InvokableTool = (*meteredTool)(nil)

func meterTool(t einotool.BaseTool, recorder toolUsageRecorder, toolKey, agentKey string, ri agent.RunInfo) einotool.BaseTool {
	if recorder == nil || t == nil {
		return t
	}
	inv, ok := t.(einotool.InvokableTool)
	if !ok {
		return t
	}
	return &meteredTool{inner: inv, recorder: recorder, toolKey: toolKey, agentKey: agentKey, ri: ri}
}

func (m *meteredTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return m.inner.Info(ctx)
}

func (m *meteredTool) ReadOnly() bool {
	if ro, ok := m.inner.(einotools.ReadOnlyTool); ok {
		return ro.ReadOnly()
	}
	return false
}

func (m *meteredTool) ConcurrencySafe() bool {
	if cs, ok := m.inner.(einotools.ConcurrencySafeTool); ok {
		return cs.ConcurrencySafe()
	}
	return false
}

func (m *meteredTool) ShortDescription() string {
	if s, ok := m.inner.(interface{ ShortDescription() string }); ok {
		return s.ShortDescription()
	}
	return ""
}

func (m *meteredTool) AllowedAgent(agentKey string) bool {
	if a, ok := m.inner.(interface{ AllowedAgent(string) bool }); ok {
		return a.AllowedAgent(agentKey)
	}
	return true
}

func (m *meteredTool) InvokableRun(ctx context.Context, input string, opts ...einotool.Option) (string, error) {
	if err := m.recorder.InsertToolUsage(&db.ToolUsage{
		ToolKey:       m.toolKey,
		AgentKey:      m.agentKey,
		TaskID:        m.ri.TaskID,
		ExplorationID: m.ri.ExplorationID,
		IntentID:      m.ri.IntentID,
		SessionID:     m.ri.SessionID,
	}); err != nil {
		log.Printf("[toolusage] insert %s: %v", m.toolKey, err)
	}
	return m.inner.InvokableRun(ctx, input, opts...)
}

package server

import (
	"context"
	"log"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

type toolUsageRecorder interface {
	InsertToolUsage(*db.ToolUsage) error
}

// meteredTool records one row immediately before a catalog tool is invoked. It
// embeds ToolDecorator so schema overrides, defaults, and read-only/concurrency
// traits remain intact.
type meteredTool struct {
	einotools.ToolDecorator
	recorder toolUsageRecorder
	toolKey  string
	agentKey string
	ri       agent.RunInfo
}

var _ einotool.InvokableTool = (*meteredTool)(nil)

type meteredEnhancedTool struct {
	einotools.EnhancedToolDecorator
	recorder toolUsageRecorder
	toolKey  string
	agentKey string
	ri       agent.RunInfo
}

var _ einotool.EnhancedInvokableTool = (*meteredEnhancedTool)(nil)

func meterTool(t einotool.BaseTool, recorder toolUsageRecorder, toolKey, agentKey string, ri agent.RunInfo) einotool.BaseTool {
	if recorder == nil || t == nil {
		return t
	}
	if enh, ok := t.(einotool.EnhancedInvokableTool); ok {
		return &meteredEnhancedTool{
			EnhancedToolDecorator: einotools.EnhancedToolDecorator{Inner: enh},
			recorder:              recorder,
			toolKey:               toolKey,
			agentKey:              agentKey,
			ri:                    ri,
		}
	}
	inv, ok := t.(einotool.InvokableTool)
	if !ok {
		return t
	}
	return &meteredTool{
		ToolDecorator: einotools.ToolDecorator{Inner: inv},
		recorder:      recorder,
		toolKey:       toolKey,
		agentKey:      agentKey,
		ri:            ri,
	}
}

func recordToolUsageRow(recorder toolUsageRecorder, toolKey, agentKey string, ri agent.RunInfo) {
	if err := recorder.InsertToolUsage(&db.ToolUsage{
		ToolKey:       toolKey,
		AgentKey:      agentKey,
		TaskID:        ri.TaskID,
		ExplorationID: ri.ExplorationID,
		IntentID:      ri.IntentID,
		SessionID:     ri.SessionID,
	}); err != nil {
		log.Printf("[toolusage] insert %s: %v", toolKey, err)
	}
}

func (m *meteredTool) InvokableRun(ctx context.Context, input string, opts ...einotool.Option) (string, error) {
	recordToolUsageRow(m.recorder, m.toolKey, m.agentKey, m.ri)
	return m.Inner.InvokableRun(ctx, input, opts...)
}

func (m *meteredEnhancedTool) InvokableRun(ctx context.Context, arg *schema.ToolArgument, opts ...einotool.Option) (*schema.ToolResult, error) {
	recordToolUsageRow(m.recorder, m.toolKey, m.agentKey, m.ri)
	return m.Inner.InvokableRun(ctx, arg, opts...)
}

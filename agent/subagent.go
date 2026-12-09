package agent

import (
	"context"
	"time"

	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	"github.com/jaykwok/artex/internal/einoruntime/subagent"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
)

const (
	subagentMaxTurns    = 15
	subagentMaxDuration = 5 * time.Minute
)

// subagentDeniedAgents never receive the Agent/RunWorkflow tools. The planner and
// goals decomposer own macro scheduling; subagent roles must not recurse.
var subagentDeniedAgents = map[string]bool{
	"planner":         true,
	"goals":           true,
	"recon":           true,
	"traffic_analyst": true,
}

type subagentVars struct{ Now string }

// withSubagentTools appends the read-only Agent and RunWorkflow tools to a
// parent run's final tool list. It must be called AFTER AugmentTools so the
// snapshot only contains the tools that agent is actually allowed to use.
func withSubagentTools(ctx context.Context, agentKey string, tools []einotool.BaseTool, prov model.ToolCallingChatModel, eval middleware.GuardEvaluator, emit func(db.Activity), nonStreaming bool, maxTokens int) []einotool.BaseTool {
	if prov == nil || subagentDeniedAgents[agentKey] {
		return nil
	}
	tc := taskClockFrom(ctx)
	maxDur, _ := clampMaxDuration(tc.DeadlineUnix, subagentMaxDuration)
	if maxDur <= 0 {
		maxDur = subagentMaxDuration
	}
	hooks := RuntimeHooksFrom(ctx)
	roles := map[string]subagent.RoleSpec{}
	for key, def := range subagentRoleDefaults {
		model := prov
		if hooks != nil && hooks.SubagentModelResolver != nil {
			if m := hooks.SubagentModelResolver(ctx, key, prov); m != nil {
				model = m
			}
		}
		roles[key] = subagent.RoleSpec{
			Key:          key,
			Name:         def.name,
			SystemPrompt: renderSystem(ctx, key, def.prompt, subagentVars{Now: nowStr()}),
			Model:        model,
			MaxTurns:     subagentMaxTurns,
			MaxDuration:  maxDur,
		}
	}
	if len(roles) == 0 {
		return nil
	}
	factory := subagent.NewFactory(subagent.Config{
		Roles:         roles,
		Tools:         tools,
		Guard:         eval,
		Emit:          emit,
		MaxConcurrent: 4,
		NonStreaming:  nonStreaming,
		MaxTokens:     maxTokens,
	})
	return []einotool.BaseTool{guardPanic(subagent.NewAgentTool(factory)), guardPanic(subagent.NewWorkflowTool(factory))}
}

var subagentRoleDefaults = map[string]struct {
	name   string
	prompt string
}{
	"recon": {
		name:   "只读侦察子代理",
		prompt: reconDefaultTmpl,
	},
	"traffic_analyst": {
		name:   "只读流量分析子代理",
		prompt: trafficAnalystDefaultTmpl,
	},
}

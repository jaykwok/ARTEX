// Package subagent implements read-only, context-isolated subagents and a
// declarative read-only analysis workflow for ARTEX's Eino ADK agents.
//
// The design is deliberately narrow: a subagent is a tool the parent model can
// call to fan out read-only analysis without polluting its own context. It can
// never write the dual graph, execute shells, or spawn another subagent.
package subagent

import (
	"context"
	"fmt"
	"strings"

	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
)

const (
	// maxDepth is the hard recursion limit. A subagent may not create another
	// subagent; the tool list is stripped too, so this is defense in depth.
	maxDepth = 1

	// defaultMaxConcurrent bounds simultaneous subagent runs for one parent.
	defaultMaxConcurrent = 4
)

// deniedToolNames are mutating, executing, graph-writing, platform-control, or
// recursive tools that must never reach a read-only subagent. Names are matched
// exactly; deniedToolPrefixes covers the custom-tool families.
var deniedToolNames = map[string]bool{
	"Agent":                 true,
	"RunWorkflow":           true,
	"Bash":                  true,
	"Write":                 true,
	"Edit":                  true,
	"MultiEdit":             true,
	"WebFetch":              true, // supports POST/PUT/DELETE bodies; not read-only
	"TaskStop":              true,
	"insert_assets":         true,
	"add_company_scope":     true,
	"record_fact":           true,
	"report_finding":        true,
	"add_intent":            true,
	"add_hint":              true,
	"set_goals":             true,
	"set_constraints":       true,
	"prove_goal":            true,
	"goal_met":              true,
	"kill_work":             true,
	"steer_work":            true,
	"update_finding_report": true,
	"bind_finding_traffic":  true,
	"spawn_task":            true,
	"pause_task":            true,
}

var deniedToolPrefixes = []string{"shell_", "create_", "update_", "delete_"}

// FilterReadOnlyTools keeps only tools that are explicitly read-only and drop
// every mutating/recursive tool. A tool that does not implement ReadOnlyTool is
// treated as unsafe, so newly added tools default closed.
func FilterReadOnlyTools(in []einotool.BaseTool) []einotool.BaseTool {
	out := make([]einotool.BaseTool, 0, len(in))
	for _, t := range in {
		if t == nil {
			continue
		}
		name := einotools.ToolName(t)
		if name == "" || isDeniedTool(name) {
			continue
		}
		ro, ok := t.(einotools.ReadOnlyTool)
		if !ok || !ro.ReadOnly() {
			continue
		}
		out = append(out, t)
	}
	return out
}

func isDeniedTool(name string) bool {
	if deniedToolNames[name] {
		return true
	}
	for _, p := range deniedToolPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

type depthKey struct{}

func withDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, depthKey{}, depth)
}

func depthFrom(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	d, _ := ctx.Value(depthKey{}).(int)
	return d
}

// semaphore bounds concurrent subagent execution without a third-party dep.
type semaphore chan struct{}

func newSemaphore(n int) semaphore {
	if n <= 0 {
		n = defaultMaxConcurrent
	}
	return make(semaphore, n)
}

func (s semaphore) acquire(ctx context.Context) error {
	select {
	case s <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s semaphore) release() { <-s }

// errDepthExceeded is returned when a nested subagent is attempted.
func errDepthExceeded() error {
	return fmt.Errorf("subagent depth limit reached (max %d)", maxDepth)
}

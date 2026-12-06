package agent

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	"time"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/internal/einoruntime/middleware"
	einotools "github.com/Autumn-27/artex/internal/einoruntime/tools"
	"github.com/Autumn-27/artex/internal/toolrun"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// DeferredInfo carries the deferred-tools and skill-gating wiring an agent needs
// to build its runner.Options.
type DeferredInfo struct {
	Executions        *toolrun.Manager
	FindingGuidance   string // derived from the final permitted tools, including DB overrides
	DeferredTools     []einotool.BaseTool
	SkillCatalog      *middleware.SkillCatalog
	SkillGatedTools   map[string][]string // skill name -> MCP tool names unlocked by that skill
	ServerTools       map[string][]string // MCP server -> tool names
	OnSkillInvoke     func(middleware.SkillEntry)
	OnSkillAttempt    func(name string, argsLen int, found bool, entry middleware.SkillEntry)
	GlobalNames       []string          // MCP/recipe names listed in <available-deferred-tools>
	ShortDescriptions map[string]string // recipe summaries; full schema loads on tool_search
}

// ToolAugment, if set, returns the EXTRA tools an agent should see beyond its
// built-in base set — host tools (e.g. PTY shells, orchestration, subagent) plus
// DeferredInfo describing visible skills, deferred MCPs, and recipes. cleanup
// releases any spawned MCP clients or shell managers.
var ToolAugment func(ctx context.Context, agentKey string) (extra []einotool.BaseTool, def DeferredInfo, cleanup func())

// AugmentTools returns base plus the agent's visible skill/MCP/host tools, the
// DeferredInfo, and a cleanup func the caller must defer.
func AugmentTools(ctx context.Context, agentKey string, base []einotool.BaseTool) ([]einotool.BaseTool, DeferredInfo, func()) {
	var (
		def     DeferredInfo
		cleanup = func() {}
		out     = base
	)
	if ToolAugment != nil {
		var extra []einotool.BaseTool
		var cl func()
		extra, def, cl = ToolAugment(ctx, agentKey)
		if cl != nil {
			cleanup = cl
		}
		if len(extra) > 0 {
			out = append(append([]einotool.BaseTool{}, base...), extra...)
		}
	}
	// DB tools table has the final say on the built-in tools: drop the ones this
	// agent isn't bound to (or that are disabled) and swap in overridden
	// descriptions/schemas + default injection.
	if ToolResolve != nil {
		out = ToolResolve(ctx, agentKey, out)
	}
	out, def.FindingGuidance = findingWorkflowTools(agentKey, out)
	manager := toolrun.New(ctx)
	def.Executions = manager
	hasAsync := false
	for i, t := range out {
		name := einotools.ToolName(t)
		if strings.HasPrefix(name, "mcp__") || strings.HasPrefix(name, "recipe__") {
			hasAsync = true
		}
		out[i] = manager.Wrap(guardPanic(t))
	}
	for i, t := range def.DeferredTools {
		name := einotools.ToolName(t)
		if strings.HasPrefix(name, "mcp__") || strings.HasPrefix(name, "recipe__") {
			hasAsync = true
		}
		def.DeferredTools[i] = manager.Wrap(guardPanic(t))
	}
	if hasAsync {
		out = append(out, manager.Tools()...)
	}
	priorCleanup := cleanup
	cleanup = func() { manager.Close(); priorCleanup() }
	return out, def, cleanup
}

// buildBuiltinTools builds ARTEX's native Eino built-in toolset (Read/Write/Edit/
// LS/Glob/Grep/Bash/Sleep/TaskOutput/TaskStop/TaskList/WebFetch/WebSearch) along
// with its session RunContext and cleanup function.
func buildBuiltinTools(ctx context.Context, workDir, outputDir, proxyAddr, proxyCACert string, ws WebSearchOpts, exclude ...string) ([]einotool.BaseTool, einotools.RunContext, func()) {
	noOutput := time.Duration(config.RuntimeOptions().NoOutputSeconds) * time.Second
	tasks := einotools.NewTaskManager(ctx, outputDir, noOutput)
	shells := einotools.NewShellManager(ctx)
	env := proxyEnv(proxyAddr, proxyCACert)
	cfg := einotools.Config{
		WorkingDir:      workDir,
		OutputDir:       outputDir,
		MaxOutputChars:  30000,
		BashEnv:         env,
		NoOutputTimeout: noOutput,
		EnableWebFetch:  true,
		WebFetchProxy:   proxyAddr,
		WebFetchCACert:  proxyCACert,
		WebSearch: einotools.WebSearchConfig{
			Enabled:         ws.Enabled,
			Backend:         ws.Backend,
			BraveKey:        ws.BraveKey,
			TavilyKey:       ws.TavilyKey,
			DeepSeekBaseURL: ws.DeepSeekBaseURL,
			DeepSeekAPIKey:  ws.DeepSeekAPIKey,
			DeepSeekModel:   ws.DeepSeekModel,
			Proxy:           ws.Proxy,
		},
		Tasks:  tasks,
		Shells: shells,
	}
	rc := einotools.RunContext{
		WorkingDir:     workDir,
		OutputDir:      outputDir,
		MaxOutputChars: 30000,
		Env:            env,
		Tasks:          tasks,
		Shells:         shells,
	}
	var list []einotool.BaseTool
	if len(exclude) > 0 {
		list = einotools.DefaultToolsExcept(cfg, exclude...)
	} else {
		list = einotools.DefaultTools(cfg)
	}
	return list, rc, func() { shells.Close(); tasks.Close() }
}

// guardPanic turns a panicking tool handler into an ordinary tool error string.
func guardPanic(t einotool.BaseTool) einotool.BaseTool {
	inv, ok := t.(einotool.InvokableTool)
	if !ok {
		return t
	}
	return &guardedTool{inner: inv, name: einotools.ToolName(t)}
}

type guardedTool struct {
	inner einotool.InvokableTool
	name  string
}

var _ einotool.InvokableTool = (*guardedTool)(nil)

func (g *guardedTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return g.inner.Info(ctx)
}

func (g *guardedTool) ReadOnly() bool {
	if ro, ok := g.inner.(einotools.ReadOnlyTool); ok {
		return ro.ReadOnly()
	}
	return false
}

func (g *guardedTool) ConcurrencySafe() bool {
	if cs, ok := g.inner.(einotools.ConcurrencySafeTool); ok {
		return cs.ConcurrencySafe()
	}
	return false
}

func (g *guardedTool) ShortDescription() string {
	if s, ok := g.inner.(interface{ ShortDescription() string }); ok {
		return s.ShortDescription()
	}
	return ""
}

func (g *guardedTool) AllowedAgent(agent string) bool {
	if a, ok := g.inner.(interface{ AllowedAgent(string) bool }); ok {
		return a.AllowedAgent(agent)
	}
	return true
}

func (g *guardedTool) InvokableRun(ctx context.Context, in string, opts ...einotool.Option) (res string, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[tools] %s panic: %v\n%s", g.name, r, debug.Stack())
			res, err = fmt.Sprintf("工具 %s 内部错误：%v（本次调用已失败，可换个参数或改用别的工具）", g.name, r), nil
		}
	}()
	return g.inner.InvokableRun(ctx, in, opts...)
}

// Package tools implements ARTEX's built-in penetration-testing tools as native
// CloudWeGo Eino tool.InvokableTool instances (Bash, background tasks, files,
// interactive PTY shell, MITM-aware WebFetch, and 4-backend WebSearch).
package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	einomodel "github.com/Autumn-27/artex/internal/einoruntime/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// ConcurrencySafeTool marks tools that may safely execute in parallel within a
// single model turn (e.g. read-only tools and isolated subagents).
type ConcurrencySafeTool interface {
	ConcurrencySafe() bool
}

// ReadOnlyTool marks tools with no side effects on target or workspace state.
type ReadOnlyTool interface {
	ReadOnly() bool
}

// RunContext carries per-session workspace, output spill, environment, and
// background task state across Eino InvokableRun calls via context.Context.
type RunContext struct {
	WorkingDir     string
	OutputDir      string
	MaxOutputChars int
	Env            []string
	Tasks          *TaskManager
	Shells         *ShellManager
}

type runCtxKey struct{}

// WithRunContext attaches rc to ctx.
func WithRunContext(ctx context.Context, rc RunContext) context.Context {
	return context.WithValue(ctx, runCtxKey{}, rc)
}

// RunContextFrom returns the RunContext stored in ctx (zero value if absent).
func RunContextFrom(ctx context.Context) RunContext {
	if ctx == nil {
		return RunContext{}
	}
	rc, _ := ctx.Value(runCtxKey{}).(RunContext)
	return rc
}

// ToolName returns the declared tool name of t, or "" on error.
func ToolName(t einotool.BaseTool) string {
	if t == nil {
		return ""
	}
	info, err := t.Info(context.Background())
	if err != nil || info == nil {
		return ""
	}
	return info.Name
}

// DecoratedTool overrides the description and/or JSON schema of an Eino
// InvokableTool while preserving its invocation behavior and optional metadata.
type decoratedTool struct {
	inner     einotool.InvokableTool
	desc      string
	rawSchema map[string]any
}

// DecorateTool wraps t with an optional custom description and/or input schema.
// If t is not an InvokableTool or both overrides are empty, t is returned as-is.
func DecorateTool(t einotool.BaseTool, desc string, rawSchema map[string]any) einotool.BaseTool {
	if t == nil || (desc == "" && len(rawSchema) == 0) {
		return t
	}
	inv, ok := t.(einotool.InvokableTool)
	if !ok {
		return t
	}
	return &decoratedTool{inner: inv, desc: desc, rawSchema: rawSchema}
}

func (d *decoratedTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	info, err := d.inner.Info(ctx)
	if err != nil || info == nil {
		return info, err
	}
	cp := *info
	if d.desc != "" {
		cp.Desc = d.desc
	}
	if len(d.rawSchema) > 0 {
		over, oErr := einomodel.ToolInfoFromMap(cp.Name, cp.Desc, d.rawSchema)
		if oErr == nil && over != nil {
			return over, nil
		}
	}
	return &cp, nil
}

func (d *decoratedTool) InvokableRun(ctx context.Context, argumentsInJSON string, opts ...einotool.Option) (string, error) {
	return d.inner.InvokableRun(ctx, argumentsInJSON, opts...)
}

func (d *decoratedTool) ReadOnly() bool {
	if ro, ok := d.inner.(ReadOnlyTool); ok {
		return ro.ReadOnly()
	}
	return false
}

func (d *decoratedTool) ConcurrencySafe() bool {
	if cs, ok := d.inner.(ConcurrencySafeTool); ok {
		return cs.ConcurrencySafe()
	}
	return false
}

// FuncTool adapts a plain Go function + raw JSON schema map into an Eino
// tool.InvokableTool with optional concurrency/read-only metadata.
type FuncTool struct {
	name       string
	desc       string
	rawSchema  map[string]any
	readOnly   bool
	concurrent bool
	run        func(ctx context.Context, args string) (string, error)
}

var (
	_ einotool.InvokableTool = (*FuncTool)(nil)
	_ ConcurrencySafeTool    = (*FuncTool)(nil)
	_ ReadOnlyTool           = (*FuncTool)(nil)
)

// NewFuncTool builds a native Eino InvokableTool.
func NewFuncTool(name, desc string, rawSchema map[string]any, readOnly, concurrent bool, run func(ctx context.Context, args string) (string, error)) *FuncTool {
	return &FuncTool{
		name:       name,
		desc:       desc,
		rawSchema:  rawSchema,
		readOnly:   readOnly,
		concurrent: concurrent,
		run:        run,
	}
}

func (f *FuncTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return einomodel.ToolInfoFromMap(f.name, f.desc, f.rawSchema)
}

func (f *FuncTool) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...einotool.Option) (string, error) {
	return f.run(ctx, argumentsInJSON)
}

func (f *FuncTool) ReadOnly() bool        { return f.readOnly }
func (f *FuncTool) ConcurrencySafe() bool { return f.concurrent }

// WebSearchConfig configures the 4-backend web_search tool.
type WebSearchConfig struct {
	Enabled         bool
	Backend         string // ddgs | brave-free | tavily | deepseek
	BraveKey        string
	TavilyKey       string
	DeepSeekBaseURL string
	DeepSeekAPIKey  string
	DeepSeekModel   string
	Proxy           string
	CACert          string
	InsecureTLS     bool
}

// Config configures built-in tools for a single agent run.
type Config struct {
	WorkingDir          string
	OutputDir           string
	MaxOutputChars      int
	BashEnv             []string
	NoOutputTimeout     time.Duration
	EnableWebFetch      bool
	WebFetchProxy       string
	WebFetchCACert      string
	WebFetchInsecureTLS bool
	WebSearch           WebSearchConfig
	Tasks               *TaskManager
	Shells              *ShellManager
}

// CaptureOutput bounds tool output to maxChars bytes (UTF-8 safe) and spills
// oversized content into outputDir with a relative path notice. Idempotent:
// content already containing "<persisted-output>" is returned unchanged.
func CaptureOutput(outputDir, workDir string, maxChars int, s string) string {
	if strings.Contains(s, "<persisted-output>") {
		return s
	}
	if maxChars <= 0 {
		maxChars = 30000
	}
	if len(s) <= maxChars {
		return s
	}
	head := maxChars / 2
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tail := len(s) - maxChars/2
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	note := "Full output could not be persisted (no output directory)."
	if outputDir != "" {
		if err := os.MkdirAll(outputDir, 0o700); err == nil {
			if f, err := os.CreateTemp(outputDir, "tool-*.log"); err == nil {
				_, wErr := f.WriteString(s)
				cErr := f.Close()
				if wErr == nil && cErr == nil {
					p := f.Name()
					if workDir != "" {
						if rel, err := filepath.Rel(workDir, p); err == nil && filepath.IsLocal(rel) {
							p = rel
						}
					}
					note = fmt.Sprintf("Full output persisted: %s (%d bytes). Use Read or Grep to inspect.", p, len(s))
				} else {
					_ = os.Remove(f.Name())
				}
			}
		}
	}
	return strings.ToValidUTF8(s[:head], "") + "\n...\n" + strings.ToValidUTF8(s[tail:], "") + "\n<persisted-output>" + note + "</persisted-output>"
}

// DefaultTools builds the standard built-in toolset for an Eino agent run.
func DefaultTools(cfg Config) []einotool.BaseTool {
	list := []einotool.BaseTool{
		NewReadTool(cfg),
		NewWriteTool(cfg),
		NewEditTool(cfg),
		NewMultiEditTool(cfg),
		NewLSTool(cfg),
		NewGlobTool(cfg),
		NewGrepTool(cfg),
		NewBashTool(cfg),
		NewSleepTool(),
	}
	if cfg.Tasks != nil {
		list = append(list,
			NewTaskOutputTool(cfg.Tasks, cfg),
			NewTaskStopTool(cfg.Tasks),
			NewTaskListTool(cfg.Tasks),
		)
	}
	if cfg.EnableWebFetch {
		list = append(list, NewWebFetchTool(cfg))
	}
	if cfg.WebSearch.Enabled {
		list = append(list, NewWebSearchTool(cfg))
	}
	return list
}

// DefaultToolsExcept returns DefaultTools minus any tools listed in exclude.
func DefaultToolsExcept(cfg Config, exclude ...string) []einotool.BaseTool {
	drop := make(map[string]bool, len(exclude))
	for _, n := range exclude {
		drop[n] = true
	}
	all := DefaultTools(cfg)
	out := make([]einotool.BaseTool, 0, len(all))
	for _, t := range all {
		info, err := t.Info(context.Background())
		if err == nil && info != nil && drop[info.Name] {
			continue
		}
		out = append(out, t)
	}
	return out
}

func resolvePath(workDir, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		if workDir != "" {
			return workDir
		}
		return "."
	}
	if filepath.IsAbs(p) || workDir == "" {
		return p
	}
	return filepath.Join(workDir, p)
}

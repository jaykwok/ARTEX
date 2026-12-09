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

	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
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

// ShortDescriber provides a compact tool summary for prompt catalogs.
type ShortDescriber interface {
	ShortDescription() string
}

// AgentScopedTool restricts which agent roles may bind a tool.
type AgentScopedTool interface {
	AllowedAgent(agent string) bool
}

// IsErrorOutput reports whether a tool output string represents a tool failure
// or platform governance block. Centralizing this check prevents consumers from
// drifting on ad-hoc prefix matching.
func IsErrorOutput(out string) bool {
	if out == "" {
		return false
	}
	return strings.HasPrefix(out, "Error:") ||
		strings.HasPrefix(out, "Error ") ||
		strings.HasPrefix(out, "【ARTEX 平台管控") ||
		strings.Contains(out, "\n[exit error:") ||
		strings.Contains(out, "\n[command timed out") ||
		strings.Contains(out, "\n[command cancelled]")
}

// RunContext carries per-session workspace, output spill, environment, vision
// policy, and background task state across Eino tool calls via context.Context.
type RunContext struct {
	WorkingDir     string
	OutputDir      string
	MaxOutputChars int
	Env            []string
	Tasks          *TaskManager
	Shells         *ShellManager
	// VisionDisabled marks a text-only model profile (supports_vision=false) so
	// Read/MCP tools emit text guidance instead of multimodal image blocks.
	// Zero value (false) keeps direct multimodal image reading enabled.
	VisionDisabled bool
	// VisionFallback reports whether an optional fallback vision profile is
	// configured for analyze_image when VisionDisabled is true.
	VisionFallback bool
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

// ToolDecorator embeds an InvokableTool and forwards Info, InvokableRun,
// ReadOnly, ConcurrencySafe, ShortDescription, and AllowedAgent so custom
// tool wrappers only override what they change without silently dropping traits.
type ToolDecorator struct {
	Inner einotool.InvokableTool
}

var (
	_ einotool.InvokableTool = (*ToolDecorator)(nil)
	_ ReadOnlyTool           = (*ToolDecorator)(nil)
	_ ConcurrencySafeTool    = (*ToolDecorator)(nil)
	_ ShortDescriber         = (*ToolDecorator)(nil)
	_ AgentScopedTool        = (*ToolDecorator)(nil)
)

func (d *ToolDecorator) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return d.Inner.Info(ctx)
}

func (d *ToolDecorator) InvokableRun(ctx context.Context, argumentsInJSON string, opts ...einotool.Option) (string, error) {
	return d.Inner.InvokableRun(ctx, argumentsInJSON, opts...)
}

func (d *ToolDecorator) ReadOnly() bool {
	if ro, ok := d.Inner.(ReadOnlyTool); ok {
		return ro.ReadOnly()
	}
	return false
}

func (d *ToolDecorator) ConcurrencySafe() bool {
	if cs, ok := d.Inner.(ConcurrencySafeTool); ok {
		return cs.ConcurrencySafe()
	}
	return false
}

func (d *ToolDecorator) ShortDescription() string {
	if s, ok := d.Inner.(ShortDescriber); ok {
		return s.ShortDescription()
	}
	return ""
}

func (d *ToolDecorator) AllowedAgent(agent string) bool {
	if a, ok := d.Inner.(AgentScopedTool); ok {
		return a.AllowedAgent(agent)
	}
	return true
}

// Unwrap returns the wrapped InvokableTool so callers can inspect inner decorators.
func (d *ToolDecorator) Unwrap() einotool.InvokableTool {
	return d.Inner
}

// UnwrapBase returns the wrapped BaseTool for generic decorator unwrapping.
func (d *ToolDecorator) UnwrapBase() einotool.BaseTool {
	return d.Inner
}

// EnhancedToolDecorator mirrors ToolDecorator for EnhancedInvokableTool tools
// (e.g. multimodal Read and MCP tools) so wrappers preserve ReadOnly,
// ConcurrencySafe, ShortDescription, AllowedAgent, and multimodal output.
type EnhancedToolDecorator struct {
	Inner einotool.EnhancedInvokableTool
}

var (
	_ einotool.EnhancedInvokableTool = (*EnhancedToolDecorator)(nil)
	_ ReadOnlyTool                   = (*EnhancedToolDecorator)(nil)
	_ ConcurrencySafeTool            = (*EnhancedToolDecorator)(nil)
	_ ShortDescriber                 = (*EnhancedToolDecorator)(nil)
	_ AgentScopedTool                = (*EnhancedToolDecorator)(nil)
)

func (d *EnhancedToolDecorator) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return d.Inner.Info(ctx)
}

func (d *EnhancedToolDecorator) InvokableRun(ctx context.Context, toolArgument *schema.ToolArgument, opts ...einotool.Option) (*schema.ToolResult, error) {
	return d.Inner.InvokableRun(ctx, toolArgument, opts...)
}

func (d *EnhancedToolDecorator) ReadOnly() bool {
	if ro, ok := d.Inner.(ReadOnlyTool); ok {
		return ro.ReadOnly()
	}
	return false
}

func (d *EnhancedToolDecorator) ConcurrencySafe() bool {
	if cs, ok := d.Inner.(ConcurrencySafeTool); ok {
		return cs.ConcurrencySafe()
	}
	return false
}

func (d *EnhancedToolDecorator) ShortDescription() string {
	if s, ok := d.Inner.(ShortDescriber); ok {
		return s.ShortDescription()
	}
	return ""
}

func (d *EnhancedToolDecorator) AllowedAgent(agent string) bool {
	if a, ok := d.Inner.(AgentScopedTool); ok {
		return a.AllowedAgent(agent)
	}
	return true
}

// UnwrapBase returns the wrapped BaseTool for generic decorator unwrapping.
func (d *EnhancedToolDecorator) UnwrapBase() einotool.BaseTool {
	return d.Inner
}

// EnhancedFuncTool adapts a Go function returning multimodal *schema.ToolResult
// into an Eino tool.EnhancedInvokableTool with read-only/concurrency metadata.
type EnhancedFuncTool struct {
	name       string
	desc       string
	rawSchema  map[string]any
	readOnly   bool
	concurrent bool
	run        func(ctx context.Context, args string) (*schema.ToolResult, error)
}

var (
	_ einotool.EnhancedInvokableTool = (*EnhancedFuncTool)(nil)
	_ ConcurrencySafeTool            = (*EnhancedFuncTool)(nil)
	_ ReadOnlyTool                   = (*EnhancedFuncTool)(nil)
)

// NewEnhancedFuncTool builds a native Eino EnhancedInvokableTool.
func NewEnhancedFuncTool(name, desc string, rawSchema map[string]any, readOnly, concurrent bool, run func(ctx context.Context, args string) (*schema.ToolResult, error)) *EnhancedFuncTool {
	return &EnhancedFuncTool{
		name:       name,
		desc:       desc,
		rawSchema:  rawSchema,
		readOnly:   readOnly,
		concurrent: concurrent,
		run:        run,
	}
}

func (f *EnhancedFuncTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return einomodel.ToolInfoFromMap(f.name, f.desc, f.rawSchema)
}

func (f *EnhancedFuncTool) InvokableRun(ctx context.Context, toolArgument *schema.ToolArgument, _ ...einotool.Option) (*schema.ToolResult, error) {
	args := ""
	if toolArgument != nil {
		args = toolArgument.Text
	}
	return f.run(ctx, args)
}

func (f *EnhancedFuncTool) ReadOnly() bool        { return f.readOnly }
func (f *EnhancedFuncTool) ConcurrencySafe() bool { return f.concurrent }

// ToolResultFromText wraps a plain text tool output as a *schema.ToolResult.
func ToolResultFromText(s string) *schema.ToolResult {
	return &schema.ToolResult{
		Parts: []schema.ToolOutputPart{
			{Type: schema.ToolPartTypeText, Text: s},
		},
	}
}

// ToolResultText extracts a human-readable text summary from a *schema.ToolResult
// for logging, error detection, and audit trails.
func ToolResultText(res *schema.ToolResult) string {
	if res == nil || len(res.Parts) == 0 {
		return ""
	}
	var parts []string
	imgCount := 0
	for _, p := range res.Parts {
		switch p.Type {
		case schema.ToolPartTypeText:
			if p.Text != "" {
				parts = append(parts, p.Text)
			}
		case schema.ToolPartTypeImage:
			imgCount++
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	if imgCount > 0 {
		return fmt.Sprintf("[图片输出 ×%d]", imgCount)
	}
	return ""
}

// MessageDisplayText extracts readable text from a schema.Message regardless of
// whether it stores plain Content or multimodal UserInputMultiContent.
func MessageDisplayText(msg *schema.Message) string {
	if msg == nil {
		return ""
	}
	if msg.Content != "" && len(msg.UserInputMultiContent) == 0 {
		return msg.Content
	}
	var parts []string
	if msg.Content != "" {
		parts = append(parts, msg.Content)
	}
	imgCount := 0
	for _, p := range msg.UserInputMultiContent {
		switch p.Type {
		case schema.ChatMessagePartTypeText:
			if p.Text != "" {
				parts = append(parts, p.Text)
			}
		case schema.ChatMessagePartTypeImageURL:
			imgCount++
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	if imgCount > 0 {
		return fmt.Sprintf("[图片 ×%d]", imgCount)
	}
	return ""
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

// CaptureOptions configures how oversized tool outputs are bounded and spilled.
type CaptureOptions struct {
	OutputDir            string
	WorkDir              string
	MaxChars             int
	FilePattern          string // defaults to "tool-*.log"
	IgnoreExistingMarker bool   // true for untrusted remote content that may forge markers
}

// CaptureOutput bounds tool output to maxChars bytes (UTF-8 safe) and spills
// oversized content into outputDir with a relative path notice. Idempotent:
// content already containing "<persisted-output>" is returned unchanged.
func CaptureOutput(outputDir, workDir string, maxChars int, s string) string {
	return CaptureOutputWithOptions(CaptureOptions{
		OutputDir: outputDir,
		WorkDir:   workDir,
		MaxChars:  maxChars,
	}, s)
}

// CaptureOutputWithOptions is the shared UTF-8 safe bounding & temp-file spill engine.
func CaptureOutputWithOptions(opts CaptureOptions, s string) string {
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = 30000
	}
	pattern := opts.FilePattern
	if pattern == "" {
		pattern = "tool-*.log"
	}
	// Idempotence for content we already truncated: the marker is appended
	// after a bounded body. A target response can contain the literal tag, so
	// never let an oversized payload skip truncation just by embedding it.
	if !opts.IgnoreExistingMarker && strings.Contains(s, "<persisted-output>") && len(s) <= maxChars+4096 {
		return s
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
	if opts.OutputDir != "" {
		err := os.MkdirAll(opts.OutputDir, 0o700)
		if err == nil {
			var f *os.File
			f, err = os.CreateTemp(opts.OutputDir, pattern)
			if err == nil {
				_, wErr := f.WriteString(s)
				cErr := f.Close()
				if wErr == nil {
					err = cErr
				} else {
					err = wErr
				}
				if err == nil {
					p := f.Name()
					if opts.WorkDir != "" {
						if rel, relErr := filepath.Rel(opts.WorkDir, p); relErr == nil && filepath.IsLocal(rel) {
							p = rel
						}
					}
					note = fmt.Sprintf("Full output persisted: %s (%d bytes). Use Read or Grep to inspect.", p, len(s))
				} else {
					_ = os.Remove(f.Name())
				}
			}
		}
		if err != nil {
			note = "Full output persistence failed: " + err.Error()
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

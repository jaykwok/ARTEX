package middleware

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/dynamictool/toolsearch"
	"github.com/cloudwego/eino/adk/middlewares/plantask"
	"github.com/cloudwego/eino/adk/middlewares/skill"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"gopkg.in/yaml.v3"
)

// SkillEntry holds a parsed SKILL.md including ARTEX's optional `mcps:` gating.
type SkillEntry struct {
	Dir           string
	Name          string
	Description   string
	License       string
	Compatibility string
	MCPs          []string
	Context       skill.ContextMode
	Agent         string
	Model         string
	Body          string
}

type yamlStringList []string

func (l *yamlStringList) UnmarshalYAML(value *yaml.Node) error {
	if value == nil {
		return nil
	}
	if value.Kind == yaml.ScalarNode {
		raw := strings.TrimSpace(value.Value)
		if raw == "" {
			*l = nil
			return nil
		}
		var out []string
		for _, part := range strings.Split(raw, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		*l = out
		return nil
	}
	var seq []string
	if err := value.Decode(&seq); err != nil {
		return err
	}
	*l = seq
	return nil
}

type skillFrontmatter struct {
	Name          string            `yaml:"name"`
	Description   string            `yaml:"description"`
	License       string            `yaml:"license"`
	Compatibility string            `yaml:"compatibility"`
	MCPs          yamlStringList    `yaml:"mcps"`
	Context       skill.ContextMode `yaml:"context"`
	Agent         string            `yaml:"agent"`
	Model         string            `yaml:"model"`
}

// ScanSkillDir loads all valid <dir>/SKILL.md packages under baseDir.
// If allowedDirs is non-empty, only subdirectories whose basename is in allowedDirs
// are included (matching ARTEX's agent_skill_visibility directory-keyed bindings).
func ScanSkillDir(baseDir string, allowedDirs map[string]bool) ([]SkillEntry, error) {
	entries, err := os.ReadDir(baseDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []SkillEntry
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dirName := e.Name()
		if len(allowedDirs) > 0 && !allowedDirs[dirName] {
			continue
		}
		skillDir := filepath.Join(baseDir, dirName)
		raw, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
		if err != nil {
			continue
		}
		entry, ok := parseSkillMarkdown(skillDir, dirName, string(raw))
		if ok {
			out = append(out, entry)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func parseSkillMarkdown(dir, fallbackName, raw string) (SkillEntry, bool) {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	var fm skillFrontmatter
	body := raw
	if strings.HasPrefix(raw, "---\n") {
		if rest := raw[4:]; strings.Contains(rest, "\n---\n") || strings.HasSuffix(rest, "\n---") {
			idx := strings.Index(rest, "\n---")
			yamlPart := rest[:idx]
			after := rest[idx+4:]
			after = strings.TrimPrefix(after, "\n")
			if yaml.Unmarshal([]byte(yamlPart), &fm) == nil {
				body = strings.TrimSpace(after)
			}
		}
	}
	name := strings.TrimSpace(fm.Name)
	if name == "" {
		name = fallbackName
	}
	return SkillEntry{
		Dir:           dir,
		Name:          name,
		Description:   strings.TrimSpace(fm.Description),
		License:       strings.TrimSpace(fm.License),
		Compatibility: strings.TrimSpace(fm.Compatibility),
		MCPs:          []string(fm.MCPs),
		Context:       fm.Context,
		Agent:         fm.Agent,
		Model:         fm.Model,
		Body:          body,
	}, true
}

// SkillCatalog implements Eino's skill.Backend over ARTEX's filtered SkillEntries.
type SkillCatalog struct {
	entries []SkillEntry
	byName  map[string]SkillEntry
}

var _ skill.Backend = (*SkillCatalog)(nil)

// NewSkillCatalog constructs an Eino skill.Backend from entries.
func NewSkillCatalog(entries []SkillEntry) *SkillCatalog {
	byName := make(map[string]SkillEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	return &SkillCatalog{entries: entries, byName: byName}
}

func (c *SkillCatalog) List(_ context.Context) ([]skill.FrontMatter, error) {
	out := make([]skill.FrontMatter, 0, len(c.entries))
	for _, e := range c.entries {
		out = append(out, skill.FrontMatter{
			Name:        e.Name,
			Description: e.Description,
			Context:     e.Context,
			Agent:       e.Agent,
			Model:       e.Model,
		})
	}
	return out, nil
}

func (c *SkillCatalog) Get(_ context.Context, name string) (skill.Skill, error) {
	e, ok := c.byName[name]
	if !ok {
		return skill.Skill{}, fmt.Errorf("skill %q not found", name)
	}
	return skill.Skill{
		FrontMatter: skill.FrontMatter{
			Name:        e.Name,
			Description: e.Description,
			Context:     e.Context,
			Agent:       e.Agent,
			Model:       e.Model,
		},
		Content:       e.Body,
		BaseDirectory: e.Dir,
	}, nil
}

// Entry looks up the full ARTEX SkillEntry (including MCPs).
func (c *SkillCatalog) Entry(name string) (SkillEntry, bool) {
	e, ok := c.byName[name]
	return e, ok
}

// Entries returns all visible skills in the catalog.
func (c *SkillCatalog) Entries() []SkillEntry { return c.entries }

// SkillToolSearchConfig configures ARTEX's skill-gated MCP unlocking on top of
// Eino's native skill and dynamictool/toolsearch middlewares (eliminating
// ExecuteExtraTool envelope wrapping).
type SkillToolSearchConfig struct {
	Catalog *SkillCatalog
	// DeferredTools are all deferred MCP/recipe/custom tools managed by toolsearch.
	DeferredTools []einotool.BaseTool
	// SkillGatedTools maps toolName -> required skill names (empty = globally unlocked).
	SkillGatedTools map[string][]string
	// ServerTools maps MCP server name -> its tool names (used to reveal names when a skill loads).
	ServerTools map[string][]string
	// SkillToolName defaults to "skill".
	SkillToolName string
	// OnSkillInvoke is an optional callback for resolved skill loads.
	OnSkillInvoke func(entry SkillEntry)
	// OnSkillAttempt is an optional callback invoked for every skill tool call
	// (both hits and misses), receiving the raw requested name, args length,
	// whether it resolved in Catalog, and the resolved entry (if found).
	OnSkillAttempt func(name string, argsLen int, found bool, entry SkillEntry)
}

// SkillGateController tracks unlocked skills and gates skill-scoped deferred
// tools until their skill has been invoked (or replayed from resumed history).
type SkillGateController struct {
	*adk.BaseChatModelAgentMiddleware
	mu            sync.RWMutex
	gated         map[string]map[string]bool // toolName -> set of unlocking skill names
	unlockedSkill map[string]bool
	skillToolName string
	replayed      bool
}

func newSkillGateController(skillToolName string, gated map[string][]string) *SkillGateController {
	g := make(map[string]map[string]bool, len(gated))
	for toolName, skills := range gated {
		if len(skills) == 0 {
			continue
		}
		set := make(map[string]bool, len(skills))
		for _, s := range skills {
			set[s] = true
		}
		g[toolName] = set
	}
	return &SkillGateController{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		gated:                        g,
		unlockedSkill:                map[string]bool{},
		skillToolName:                skillToolName,
	}
}

// UnlockSkill marks skillName as loaded so its gated MCP tools become visible & callable.
func (c *SkillGateController) UnlockSkill(skillName string) {
	if c == nil || skillName == "" {
		return
	}
	c.mu.Lock()
	c.unlockedSkill[skillName] = true
	c.mu.Unlock()
}

func (c *SkillGateController) isToolLocked(toolName string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	reqSkills, isGated := c.gated[toolName]
	if !isGated {
		return false
	}
	for s := range reqSkills {
		if c.unlockedSkill[s] {
			return false
		}
	}
	return true
}

func (c *SkillGateController) replayHistory(msgs []*schema.Message) {
	c.mu.Lock()
	if c.replayed {
		c.mu.Unlock()
		return
	}
	c.replayed = true
	for _, m := range msgs {
		if m == nil || m.Role != schema.Assistant {
			continue
		}
		for _, tc := range m.ToolCalls {
			if !strings.EqualFold(tc.Function.Name, c.skillToolName) {
				continue
			}
			var in struct {
				Skill string `json:"skill"`
				Name  string `json:"name"`
			}
			if json.Unmarshal([]byte(tc.Function.Arguments), &in) == nil {
				name := in.Skill
				if name == "" {
					name = in.Name
				}
				if name != "" {
					c.unlockedSkill[name] = true
				}
			}
		}
	}
	c.mu.Unlock()
}

func (c *SkillGateController) BeforeModelRewriteState(
	ctx context.Context,
	state *adk.ChatModelAgentState,
	_ *adk.ModelContext,
) (context.Context, *adk.ChatModelAgentState, error) {
	c.replayHistory(state.Messages)
	if len(c.gated) == 0 || len(state.ToolInfos) == 0 {
		return ctx, state, nil
	}
	filtered := make([]*schema.ToolInfo, 0, len(state.ToolInfos))
	for _, ti := range state.ToolInfos {
		if ti != nil && c.isToolLocked(ti.Name) {
			continue
		}
		filtered = append(filtered, ti)
	}
	state.ToolInfos = filtered
	return ctx, state, nil
}

func (c *SkillGateController) WrapInvokableToolCall(
	_ context.Context,
	endpoint adk.InvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.InvokableToolCallEndpoint, error) {
	if c == nil || len(c.gated) == 0 || tCtx == nil {
		return endpoint, nil
	}
	toolName := tCtx.Name
	return func(ctx context.Context, args string, opts ...einotool.Option) (string, error) {
		if c.isToolLocked(toolName) {
			return fmt.Sprintf("Error: tool %q is skill-gated; load its corresponding skill via %s first.", toolName, c.skillToolName), nil
		}
		return endpoint(ctx, args, opts...)
	}, nil
}

func (c *SkillGateController) WrapEnhancedInvokableToolCall(
	_ context.Context,
	endpoint adk.EnhancedInvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.EnhancedInvokableToolCallEndpoint, error) {
	if c == nil || len(c.gated) == 0 || tCtx == nil {
		return endpoint, nil
	}
	toolName := tCtx.Name
	return func(ctx context.Context, arg *schema.ToolArgument, opts ...einotool.Option) (*schema.ToolResult, error) {
		if c.isToolLocked(toolName) {
			return einotools.ToolResultFromText(fmt.Sprintf("Error: tool %q is skill-gated; load its corresponding skill via %s first.", toolName, c.skillToolName)), nil
		}
		return endpoint(ctx, arg, opts...)
	}, nil
}

// BuildSkillAndToolSearchMiddlewares wires Eino's native skill + toolsearch
// middlewares together with ARTEX's skill-gated MCP unlock controller.
func BuildSkillAndToolSearchMiddlewares(ctx context.Context, cfg SkillToolSearchConfig) ([]adk.ChatModelAgentMiddleware, *SkillGateController, error) {
	toolName := cfg.SkillToolName
	if toolName == "" {
		toolName = "skill"
	}
	gate := newSkillGateController(toolName, cfg.SkillGatedTools)
	var handlers []adk.ChatModelAgentMiddleware

	if cfg.Catalog != nil && len(cfg.Catalog.Entries()) > 0 {
		nameCopy := toolName
		skillMW, err := skill.NewMiddleware(ctx, &skill.Config{
			Backend:       cfg.Catalog,
			SkillToolName: &nameCopy,
			BuildContent: func(_ context.Context, sk skill.Skill, _ string) (string, error) {
				gate.UnlockSkill(sk.Name)
				var extra string
				if entry, ok := cfg.Catalog.Entry(sk.Name); ok {
					if cfg.OnSkillInvoke != nil {
						cfg.OnSkillInvoke(entry)
					}
					var revealed []string
					for _, srv := range entry.MCPs {
						revealed = append(revealed, cfg.ServerTools[srv]...)
					}
					if len(revealed) > 0 {
						extra = "\n\n<unlocked-mcp-tools>\n已解锁以下 MCP 工具（可用 tool_search 加载后直接按原名调用）：\n- " + strings.Join(revealed, "\n- ") + "\n</unlocked-mcp-tools>"
					}
				}
				return sk.Content + extra, nil
			},
		})
		if err != nil {
			return nil, nil, err
		}
		handlers = append(handlers, skillMW)
		if cfg.OnSkillAttempt != nil {
			handlers = append(handlers, &skillMeterMiddleware{
				BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
				toolName:                     toolName,
				catalog:                      cfg.Catalog,
				onAttempt:                    cfg.OnSkillAttempt,
			})
		}
	}

	if len(cfg.DeferredTools) > 0 {
		tsMW, err := toolsearch.New(ctx, &toolsearch.Config{
			DynamicTools: cfg.DeferredTools,
		})
		if err != nil {
			return nil, nil, err
		}
		handlers = append(handlers, tsMW)
	}

	if len(cfg.SkillGatedTools) > 0 {
		// Place gate AFTER toolsearch so even if tool_search matched a gated tool
		// before its skill loaded, the gate filters it out until unlocked.
		handlers = append(handlers, gate)
	}
	return handlers, gate, nil
}

// BuildPlanTaskMiddleware wraps Eino's native plantask middleware backed by
// LocalFSBackend under baseDir (replacing TodoWrite; survives Planner wake-ups).
func BuildPlanTaskMiddleware(ctx context.Context, baseDir string) (adk.ChatModelAgentMiddleware, error) {
	return plantask.New(ctx, &plantask.Config{
		Backend: NewLocalFSBackend(baseDir),
		BaseDir: "tasks",
	})
}

type skillMeterMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	toolName  string
	catalog   *SkillCatalog
	onAttempt func(name string, argsLen int, found bool, entry SkillEntry)
}

func (m *skillMeterMiddleware) WrapInvokableToolCall(
	_ context.Context,
	endpoint adk.InvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.InvokableToolCallEndpoint, error) {
	if m == nil || m.onAttempt == nil || tCtx == nil || !strings.EqualFold(tCtx.Name, m.toolName) {
		return endpoint, nil
	}
	return func(ctx context.Context, args string, opts ...einotool.Option) (string, error) {
		var in struct {
			Skill string `json:"skill"`
			Name  string `json:"name"`
			Args  string `json:"args"`
		}
		if json.Unmarshal([]byte(args), &in) == nil {
			name := strings.TrimSpace(in.Skill)
			if name == "" {
				name = strings.TrimSpace(in.Name)
			}
			if name != "" {
				var entry SkillEntry
				found := false
				if m.catalog != nil {
					entry, found = m.catalog.Entry(name)
				}
				m.onAttempt(name, len(in.Args), found, entry)
			}
		}
		return endpoint(ctx, args, opts...)
	}, nil
}

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/jaykwok/artex/traffic"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// buildAgentAugment connects the DB agent_visibility table into the Eino agent
// runtime: an agent's visible skills are loaded into a SkillCatalog for Eino's
// skill middleware; its visible MCP servers (stdio/http/sse) are connected and
// mounted as DeferredTools via Eino's toolsearch middleware with skill-gating.
func buildAgentAugment(pg *db.DB, skillDir string, schemas *mcpSchemaStore, hostTools func() ([]einotool.BaseTool, map[string][]string)) func(ctx context.Context, agentKey string) ([]einotool.BaseTool, agent.DeferredInfo, func()) {
	return func(ctx context.Context, agentKey string) ([]einotool.BaseTool, agent.DeferredInfo, func()) {
		a, err := pg.GetAgentByKey(agentKey)
		if err != nil || a == nil {
			return nil, agent.DeferredInfo{}, nil
		}
		var extra []einotool.BaseTool

		// --- skills: load visible skills into Eino's SkillCatalog ---
		var catalog *middleware.SkillCatalog
		skillsForServer := map[string][]string{} // MCP server name -> unlocking skill names
		if names, _ := pg.AgentSkillNames(a.ID); len(names) > 0 {
			nameSet := make(map[string]bool, len(names))
			for _, n := range names {
				nameSet[n] = true
			}
			if entries, err := middleware.ScanSkillDir(skillDir, nameSet); err == nil && len(entries) > 0 {
				catalog = middleware.NewSkillCatalog(entries)
				for _, e := range entries {
					for _, srv := range e.MCPs {
						skillsForServer[srv] = append(skillsForServer[srv], e.Name)
					}
				}
			}
		}

		// --- mcp: mount enabled servers that are directly visible to this agent
		// OR skill-gated (named in a visible skill's mcps field). Uses cached
		// schemas + lazy per-run connections so turns that never invoke an MCP
		// tool do not spawn/teardown child processes on every wake-up. ---
		var closers []io.Closer
		var deferredTools []einotool.BaseTool
		serverTools := map[string][]string{}     // server name -> its tool names
		skillGatedTools := map[string][]string{} // tool name -> unlocking skill names
		var globalNames []string
		shortDescriptions := map[string]string{}
		{
			mcpIDs, _ := pg.AgentVisible(a.ID, "mcp")
			want := idSet(mcpIDs)
			all, _ := pg.ListMCP()
			for _, m := range all {
				if !m.Enabled {
					continue
				}
				directVisible := want[m.ID]
				reqSkills := skillsForServer[m.Name]
				skillGated := len(reqSkills) > 0
				if !directVisible && !skillGated {
					continue
				}
				infos, liveConn, err := loadMCPToolInfos(ctx, schemas, m)
				if err != nil {
					log.Printf("[mcp] %s 连接失败: %v", m.Name, err)
					continue
				}
				lc := &lazyMCPConn{srv: m, schemas: schemas}
				if liveConn != nil {
					lc.client = liveConn.client
					lc.tools = liveConn.tools
				}
				closers = append(closers, lc)
				for _, info := range infos {
					tName := info.Name
					deferredTools = append(deferredTools, &lazyMCPTool{info: info, conn: lc})
					serverTools[m.Name] = append(serverTools[m.Name], tName)
					if skillGated {
						skillGatedTools[tName] = reqSkills
					} else if directVisible {
						globalNames = append(globalNames, tName)
					}
				}
			}
		}

		// --- host tools (traffic / orchestration / platform / custom / recipes / vision) ---
		runInfo := agent.RunInfoFrom(ctx)
		if hostTools != nil {
			ht, deferredBinds := hostTools()
			for _, t := range ht {
				if scoped, ok := t.(interface{ AllowedAgent(string) bool }); ok && !scoped.AllowedAgent(a.Key) {
					continue
				}
				tName := einotools.ToolName(t)
				// Only expose the analyze_image fallback when the active model is
				// explicitly marked text-only (supports_vision=false); multimodal
				// models always read images directly to avoid second-hop distortion.
				if tName == "analyze_image" && agent.SupportsVisionFrom(ctx) {
					continue
				}
				if boundAgents, isDeferred := deferredBinds[tName]; isDeferred {
					if !contains(boundAgents, a.Key) {
						continue
					}
					if short, ok := t.(interface{ ShortDescription() string }); ok {
						shortDescriptions[tName] = short.ShortDescription()
					}
					if !strings.HasPrefix(tName, "recipe__") {
						t = meterTool(t, pg, tName, a.Key, runInfo)
					}
					deferredTools = append(deferredTools, t)
					globalNames = append(globalNames, tName)
					continue
				}
				extra = append(extra, t)
				if short, ok := t.(interface{ ShortDescription() string }); ok {
					shortDescriptions[tName] = short.ShortDescription()
				}
			}
		}

		cleanup := func() {
			for _, c := range closers {
				_ = c.Close()
			}
		}
		def := agent.DeferredInfo{
			DeferredTools:     deferredTools,
			SkillCatalog:      catalog,
			SkillGatedTools:   skillGatedTools,
			ServerTools:       serverTools,
			OnSkillAttempt:    skillAttemptRecorder(pg, a.Key, runInfo),
			GlobalNames:       globalNames,
			ShortDescriptions: shortDescriptions,
		}
		return extra, def, cleanup
	}
}

func idSet(ids []int64) map[int64]bool {
	m := make(map[int64]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

// mcpSchemaStore caches discovered Eino ToolInfo schemas per MCP server ID +
// config fingerprint on each Server instance so subsequent agent turns avoid
// spawning stdio MCP child processes just to list schemas for deferred tool_search,
// and CRUD/refresh operations can explicitly invalidate stale entries.
type mcpSchemaStore struct {
	mu   sync.RWMutex
	byID map[int64]cachedMCPSchema
}

type cachedMCPSchema struct {
	fingerprint string
	infos       []*schema.ToolInfo
}

func newMCPSchemaStore() *mcpSchemaStore {
	return &mcpSchemaStore{byID: map[int64]cachedMCPSchema{}}
}

func mcpConfigFingerprint(m *db.MCPServer) string {
	return fmt.Sprintf("%d|%s|%s|%s|%s|%s|%s|%t",
		m.ID, m.Name, m.Transport, m.Command, string(m.Args), m.URL, string(m.Env), m.Insecure)
}

func (st *mcpSchemaStore) Get(m *db.MCPServer) []*schema.ToolInfo {
	if st == nil || m == nil {
		return nil
	}
	fp := mcpConfigFingerprint(m)
	st.mu.RLock()
	entry, ok := st.byID[m.ID]
	st.mu.RUnlock()
	if ok && entry.fingerprint == fp && len(entry.infos) > 0 {
		return entry.infos
	}
	return nil
}

func (st *mcpSchemaStore) Set(m *db.MCPServer, ts []einotool.EnhancedInvokableTool) []*schema.ToolInfo {
	infos := make([]*schema.ToolInfo, 0, len(ts))
	for _, t := range ts {
		if info, err := t.Info(context.Background()); err == nil && info != nil {
			infos = append(infos, info)
		}
	}
	if st != nil && m != nil && len(infos) > 0 {
		st.mu.Lock()
		if st.byID == nil {
			st.byID = map[int64]cachedMCPSchema{}
		}
		st.byID[m.ID] = cachedMCPSchema{fingerprint: mcpConfigFingerprint(m), infos: infos}
		st.mu.Unlock()
	}
	return infos
}

func (st *mcpSchemaStore) Invalidate(id int64) {
	if st == nil || id <= 0 {
		return
	}
	st.mu.Lock()
	delete(st.byID, id)
	st.mu.Unlock()
}

type preconnectedMCP struct {
	client mcpClient
	tools  map[string]einotool.EnhancedInvokableTool
}

func loadMCPToolInfos(ctx context.Context, schemas *mcpSchemaStore, m *db.MCPServer) ([]*schema.ToolInfo, *preconnectedMCP, error) {
	if cached := schemas.Get(m); len(cached) > 0 {
		return cached, nil, nil
	}
	cl, err := connectMCP(ctx, m)
	if err != nil {
		return nil, nil, err
	}
	ts, err := cl.Tools(ctx)
	if err != nil {
		_ = cl.Close()
		return nil, nil, err
	}
	infos := schemas.Set(m, ts)
	byName := make(map[string]einotool.EnhancedInvokableTool, len(ts))
	for _, t := range ts {
		byName[einotools.ToolName(t)] = t
	}
	return infos, &preconnectedMCP{client: cl, tools: byName}, nil
}

type lazyMCPConn struct {
	srv     *db.MCPServer
	schemas *mcpSchemaStore
	mu      sync.Mutex
	client  mcpClient
	tools   map[string]einotool.EnhancedInvokableTool
}

func (c *lazyMCPConn) tool(ctx context.Context, name string) (einotool.EnhancedInvokableTool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client == nil {
		cl, err := connectMCP(ctx, c.srv)
		if err != nil {
			return nil, fmt.Errorf("connect mcp %s: %w", c.srv.Name, err)
		}
		ts, err := cl.Tools(ctx)
		if err != nil {
			_ = cl.Close()
			return nil, fmt.Errorf("list mcp %s tools: %w", c.srv.Name, err)
		}
		c.schemas.Set(c.srv, ts)
		byName := make(map[string]einotool.EnhancedInvokableTool, len(ts))
		for _, t := range ts {
			byName[einotools.ToolName(t)] = t
		}
		c.client = cl
		c.tools = byName
	}
	t := c.tools[name]
	if t == nil {
		return nil, fmt.Errorf("mcp tool %q not found on server %s", name, c.srv.Name)
	}
	return t, nil
}

func (c *lazyMCPConn) Close() error {
	c.mu.Lock()
	cl := c.client
	c.client = nil
	c.tools = nil
	c.mu.Unlock()
	if cl != nil {
		return cl.Close()
	}
	return nil
}

type lazyMCPTool struct {
	info *schema.ToolInfo
	conn *lazyMCPConn
}

var _ einotool.EnhancedInvokableTool = (*lazyMCPTool)(nil)

func (t *lazyMCPTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return t.info, nil
}

func (t *lazyMCPTool) InvokableRun(ctx context.Context, arg *schema.ToolArgument, opts ...einotool.Option) (*schema.ToolResult, error) {
	realTool, err := t.conn.tool(ctx, t.info.Name)
	if err != nil {
		return einotools.ToolResultFromText("Error: " + err.Error()), nil
	}
	return realTool.InvokableRun(ctx, arg, opts...)
}

// seedPrompts writes each built-in agent's code-default prompt body into
// agent_prompts on startup — first-insert only (SeedPromptIfEmpty is a no-op once
// any version exists), so the DB becomes the authoritative editable source while
// user edits survive restarts. Runs after seedBuiltins has created the agent rows.
func seedPrompts(pg *db.DB) {
	for key, tmpl := range agent.BuiltinPromptSeeds() {
		a, err := pg.GetAgentByKey(key)
		if err != nil || a == nil {
			log.Printf("[prompts] seed %s 跳过: agent 不存在 (%v)", key, err)
			continue
		}
		if err := pg.SeedPromptIfEmpty(a.ID, tmpl); err != nil {
			log.Printf("[prompts] seed %s 失败: %v", key, err)
		}
	}
}

// seedToolsAndResolver seeds the built-in tool catalog (idempotent, first-insert
// only so page edits survive restart) and returns the ToolResolve hook that
// filters each agent's tools by DB bindings, wraps overrides, and appends shell hints.
func seedToolsAndResolver(pg *db.DB, domainReg map[string]einotool.BaseTool) func(ctx context.Context, agentKey string, tools []einotool.BaseTool) []einotool.BaseTool {
	for _, s := range agent.BuiltinToolSeeds() {
		schema, _ := json.Marshal(s.Schema)
		agents, _ := json.Marshal(s.Agents)
		if err := pg.SeedTool(s.Key, s.Desc, schema, agents); err != nil {
			log.Printf("[tools] seed %s 失败: %v", s.Key, err)
		}
	}
	trafficAgents, _ := json.Marshal([]string{"worker"})
	for _, t := range traffic.SeedToolMetas() {
		name, desc, sc := agent.ToolMeta(t)
		schema, _ := json.Marshal(sc)
		if err := pg.SeedTool(name, desc, schema, trafficAgents); err != nil {
			log.Printf("[tools] seed %s 失败: %v", name, err)
		}
	}
	const bashInteractiveShellNote = "\n\n需要【交互输入】的程序（msfconsole / ssh 交互登录 / mysql、psql、python 等 REPL / 密码或 yes/no 提示 / nc 反弹 shell）不要用 Bash（它没有 stdin、会卡住），改用 shell_open 开交互会话（用完 shell_close）。一次性、非交互命令仍用 Bash。"
	return func(ctx context.Context, agentKey string, tools []einotool.BaseTool) []einotool.BaseTool {
		rows, err := pg.ListTools()
		if err != nil {
			log.Printf("[tools] 读取工具表失败，按代码默认放行: %v", err)
			return tools
		}
		byKey := make(map[string]*db.Tool, len(rows))
		for _, t := range rows {
			byKey[t.Key] = t
		}
		runInfo := agent.RunInfoFrom(ctx)
		resolve := func(t einotool.BaseTool, row *db.Tool) einotool.BaseTool {
			var schema map[string]any
			if len(row.Schema) > 0 {
				_ = json.Unmarshal(row.Schema, &schema)
			}
			return meterTool(agent.DecorateTool(t, row.Description, schema), pg, row.Key, agentKey, runInfo)
		}
		out := tools[:0:0]
		for _, t := range tools {
			tName := einotools.ToolName(t)
			row, known := byKey[tName]
			if !known { // MCP/skill/host tool: no row -> untouched
				out = append(out, t)
				continue
			}
			if !row.Enabled || !contains(row.Agents, agentKey) {
				continue // disabled globally or not bound to this agent -> drop
			}
			out = append(out, resolve(t, row))
		}
		if len(domainReg) > 0 {
			inList := make(map[string]bool, len(tools))
			for _, t := range tools {
				inList[einotools.ToolName(t)] = true
			}
			for _, row := range rows {
				if row.Kind == "shell" || !row.Enabled || !contains(row.Agents, agentKey) || inList[row.Key] {
					continue
				}
				inst, ok := domainReg[row.Key]
				if !ok {
					continue
				}
				out = append(out, resolve(inst, row))
			}
		}
		var shellHints []string
		for _, row := range rows {
			if row.Kind == "shell" && row.Enabled && contains(row.Agents, agentKey) {
				shellHints = append(shellHints, "- "+row.Key+": "+row.Description)
			}
		}
		if len(shellHints) > 0 {
			note := "\n\n以下工具已安装在此 bash 环境中，可直接通过 Bash 调用：\n" + strings.Join(shellHints, "\n")
			for i, t := range out {
				name, desc, sc := agent.ToolMeta(t)
				if name == "Bash" {
					out[i] = agent.DecorateTool(t, desc+note, sc)
					break
				}
			}
		}
		if !einotools.InteractiveShellDisabled() {
			if a, err := pg.GetAgentByKey(agentKey); err == nil && a != nil && a.InteractiveShell {
				out = append(out, einotools.ShellSessionTools(einotools.Config{})...)
				for i, t := range out {
					name, desc, sc := agent.ToolMeta(t)
					if name == "Bash" {
						out[i] = agent.DecorateTool(t, desc+bashInteractiveShellNote, sc)
						break
					}
				}
			}
		}
		return out
	}
}

func contains(ss []string, v string) bool {
	for _, s := range ss {
		if s == v {
			return true
		}
	}
	return false
}

// buildDomainReg builds a name->BaseTool registry from a server-level ToolSet
// (real AssetStore, nil ExplorationStore, taskID=0). Used by ToolResolve to inject
// domain tools into agents (Auto, custom) that don't own a per-task ToolSet.
func buildDomainReg(as *db.AssetStore) map[string]einotool.BaseTool {
	if as == nil {
		return nil
	}
	serverTS := agent.NewToolSet(nil, "")
	serverTS.SetAssetStore(as, as.Companies())
	reg := make(map[string]einotool.BaseTool)
	for _, t := range serverTS.AllDomainTools() {
		reg[einotools.ToolName(t)] = t
	}
	return reg
}

func jsonStrSlice(raw json.RawMessage) []string {
	var out []string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func jsonStrMap(raw json.RawMessage) map[string]string {
	out := map[string]string{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

package agent

import (
	"context"
	"encoding/json"

	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// ToolSeed 是一个内置工具的可播种快照：key 即工具名称（与 handler 死绑，UI 只读），
// Desc/Schema 取自代码里的工具定义，Agents 是代码默认把它给了哪些 agent。
type ToolSeed struct {
	Key    string         // 工具名称，主键，不可改
	Desc   string         // 顶层描述（可在 UI 覆盖）
	Schema map[string]any // 参数 JSON-Schema（结构只读，description/default 可在 UI 改）
	Agents []string       // 默认绑定的 agent key（worker/planner/mainagent）
}

// ToolMeta extracts name, description, and JSON-schema map from any Eino BaseTool.
func ToolMeta(t einotool.BaseTool) (name, desc string, schemaMap map[string]any) {
	if t == nil {
		return "", "", nil
	}
	for cur := t; cur != nil; {
		if o, ok := cur.(*overriddenTool); ok {
			return o.name, o.desc, o.schema
		}
		if o, ok := cur.(*overriddenEnhancedTool); ok {
			return o.name, o.desc, o.schema
		}
		if ub, ok := cur.(interface{ UnwrapBase() einotool.BaseTool }); ok {
			cur = ub.UnwrapBase()
			continue
		}
		if u, ok := cur.(interface{ Unwrap() einotool.InvokableTool }); ok {
			cur = u.Unwrap()
			continue
		}
		break
	}
	info, err := t.Info(context.Background())
	if err != nil || info == nil {
		return "", "", nil
	}
	name, desc = info.Name, info.Desc
	if info.ParamsOneOf != nil {
		if js, jErr := info.ParamsOneOf.ToJSONSchema(); jErr == nil && js != nil {
			if b, mErr := json.Marshal(js); mErr == nil {
				_ = json.Unmarshal(b, &schemaMap)
			}
		}
	}
	return name, desc, schemaMap
}

func builtinToolsByAgent() map[string][]einotool.BaseTool {
	ts := NewToolSet(nil, "")
	return map[string][]einotool.BaseTool{
		"mainagent": ts.MainAgentTools(),
		"planner":   ts.PlannerTools(),
		"worker":    ts.WorkerTools(),
		"goals":     {ts.setGoals(), ts.setConstraints()},
		"auto":      {ts.addFinding(), ts.insertAssets(), ts.addCompanyScope(), ts.listAssets(), ts.listCompanies()},
		"pentest":   {ts.listAssets(), ts.insertAssets(), ts.addFinding(), ts.listFindings(), ts.listCompanies()},
	}
}

var defaultUnbound = map[string]bool{"goal_met": true}

// BuiltinToolSeeds 把各 agent 的内置工具集去重合并成 seed 列表。
func BuiltinToolSeeds() []ToolSeed {
	byAgent := builtinToolsByAgent()
	order := []string{"mainagent", "goals", "planner", "worker", "auto", "pentest"}

	type acc struct {
		tool   einotool.BaseTool
		agents []string
	}
	m := map[string]*acc{}
	var keys []string
	for _, ak := range order {
		for _, t := range byAgent[ak] {
			name := einotools.ToolName(t)
			a, ok := m[name]
			if !ok {
				a = &acc{tool: t}
				m[name] = a
				keys = append(keys, name)
			}
			a.agents = append(a.agents, ak)
		}
	}

	out := make([]ToolSeed, 0, len(keys))
	for _, k := range keys {
		a := m[k]
		agents := a.agents
		if defaultUnbound[k] {
			agents = []string{}
		}
		_, desc, sc := ToolMeta(a.tool)
		out = append(out, ToolSeed{
			Key:    k,
			Desc:   desc,
			Schema: sc,
			Agents: agents,
		})
	}
	return out
}

// DecorateTool wraps t so Info() reports the DB overrides and InvokableRun()
// injects scalar parameter defaults whenever the model omitted them, while
// preserving EnhancedInvokableTool vs InvokableTool dispatch.
func DecorateTool(t einotool.BaseTool, desc string, schemaMap map[string]any) einotool.BaseTool {
	if t == nil {
		return nil
	}
	name, origDesc, origSchema := ToolMeta(t)
	if desc == "" {
		desc = origDesc
	}
	if len(schemaMap) == 0 {
		schemaMap = origSchema
	}
	if enh, ok := t.(einotool.EnhancedInvokableTool); ok {
		return &overriddenEnhancedTool{
			EnhancedToolDecorator: einotools.EnhancedToolDecorator{Inner: enh},
			name:                  name,
			desc:                  desc,
			schema:                schemaMap,
		}
	}
	inv, ok := t.(einotool.InvokableTool)
	if !ok {
		return t
	}
	return &overriddenTool{
		ToolDecorator: einotools.ToolDecorator{Inner: inv},
		name:          name,
		desc:          desc,
		schema:        schemaMap,
	}
}

type overriddenTool struct {
	einotools.ToolDecorator
	name   string
	desc   string
	schema map[string]any
}

var _ einotool.InvokableTool = (*overriddenTool)(nil)

func (o *overriddenTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return einomodel.ToolInfoFromMap(o.name, o.desc, o.schema)
}

func (o *overriddenTool) InvokableRun(ctx context.Context, in string, opts ...einotool.Option) (string, error) {
	patched := injectDefaults(json.RawMessage(in), o.schema)
	return o.Inner.InvokableRun(ctx, string(patched), opts...)
}

type overriddenEnhancedTool struct {
	einotools.EnhancedToolDecorator
	name   string
	desc   string
	schema map[string]any
}

var _ einotool.EnhancedInvokableTool = (*overriddenEnhancedTool)(nil)

func (o *overriddenEnhancedTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return einomodel.ToolInfoFromMap(o.name, o.desc, o.schema)
}

func (o *overriddenEnhancedTool) InvokableRun(ctx context.Context, arg *schema.ToolArgument, opts ...einotool.Option) (*schema.ToolResult, error) {
	in := ""
	if arg != nil {
		in = arg.Text
	}
	patched := injectDefaults(json.RawMessage(in), o.schema)
	return o.Inner.InvokableRun(ctx, &schema.ToolArgument{Text: string(patched)}, opts...)
}

func injectDefaults(in json.RawMessage, schemaMap map[string]any) json.RawMessage {
	defs := scalarDefaults(schemaMap)
	if len(defs) == 0 {
		return in
	}
	m := map[string]json.RawMessage{}
	if len(in) > 0 {
		if err := json.Unmarshal(in, &m); err != nil {
			return in
		}
	}
	changed := false
	for k, dv := range defs {
		if cur, ok := m[k]; !ok || isEmptyJSON(cur) {
			m[k] = dv
			changed = true
		}
	}
	if !changed {
		return in
	}
	b, err := json.Marshal(m)
	if err != nil {
		return in
	}
	return b
}

func scalarDefaults(schemaMap map[string]any) map[string]json.RawMessage {
	props, _ := schemaMap["properties"].(map[string]any)
	if len(props) == 0 {
		return nil
	}
	out := map[string]json.RawMessage{}
	for name, raw := range props {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		dv, ok := p["default"]
		if !ok || dv == nil {
			continue
		}
		switch p["type"] {
		case "string", "integer", "number", "boolean":
			if b, err := json.Marshal(dv); err == nil {
				out[name] = b
			}
		}
	}
	return out
}

func isEmptyJSON(raw json.RawMessage) bool {
	s := string(raw)
	return s == "null" || s == `""`
}

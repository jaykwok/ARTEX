package subagent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	einomodel "github.com/jaykwok/artex/internal/einoruntime/model"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"golang.org/x/sync/errgroup"
)

const (
	maxWorkflowDepth       = 3
	maxWorkflowNodes       = 12
	maxLoopIterations      = 5
	maxExpandedLeafRuns    = 12
	workflowTypeSequential = "sequential"
	workflowTypeParallel   = "parallel"
	workflowTypeLoop       = "loop"
	workflowTypeAgent      = "agent"
)

var (
	stepRefRE = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_-]+)\s*\}\}`)
	stepIDRE  = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	// defaultWorkflowRoles are the read-only roles available out of the box.
	defaultWorkflowRoles = map[string]bool{"recon": true, "traffic_analyst": true}
)

// WorkflowNode is one node of a declarative read-only analysis workflow.
type WorkflowNode struct {
	Type          string         `json:"type"`
	StepID        string         `json:"step_id,omitempty"`
	Role          string         `json:"role,omitempty"`
	Task          string         `json:"task,omitempty"`
	Steps         []WorkflowNode `json:"steps,omitempty"`
	MaxIterations int            `json:"max_iterations,omitempty"`
	StopPattern   string         `json:"stop_pattern,omitempty"`

	// Aliases accepted for model compatibility with the earlier draft schema.
	ID           string `json:"id,omitempty"`
	SubagentType string `json:"subagent_type,omitempty"`
	Prompt       string `json:"prompt,omitempty"`
}

func (n *WorkflowNode) normalize() {
	if n == nil {
		return
	}
	if n.StepID == "" {
		n.StepID = strings.TrimSpace(n.ID)
	}
	if n.Role == "" {
		n.Role = strings.TrimSpace(n.SubagentType)
	}
	if n.Task == "" {
		n.Task = n.Prompt
	}
	n.Type = strings.ToLower(strings.TrimSpace(n.Type))
	n.StepID = strings.TrimSpace(n.StepID)
	n.Role = strings.TrimSpace(n.Role)
	for i := range n.Steps {
		n.Steps[i].normalize()
	}
}

// ValidateWorkflow runs the complete pre-flight check. It must be called before
// executing step 1; any error means zero subagents were invoked.
func ValidateWorkflow(root *WorkflowNode) error {
	return validateWorkflowWithRoles(root, defaultWorkflowRoles)
}

func validateWorkflowWithRoles(root *WorkflowNode, roles map[string]bool) error {
	if root == nil {
		return fmt.Errorf("workflow is empty")
	}
	root.normalize()
	ids := map[string]bool{}
	count := 0
	if err := checkWorkflowShape(root, 1, roles, ids, &count); err != nil {
		return err
	}
	if count > maxWorkflowNodes {
		return fmt.Errorf("workflow has %d nodes, limit is %d (containers count too)", count, maxWorkflowNodes)
	}
	if leaves := expandedLeaves(root); leaves > maxExpandedLeafRuns {
		return fmt.Errorf("workflow expands to %d leaf runs, limit is %d", leaves, maxExpandedLeafRuns)
	}
	_, err := validateVisibility(root, 1, map[string]bool{})
	return err
}

func checkWorkflowShape(n *WorkflowNode, depth int, roles, ids map[string]bool, count *int) error {
	if depth > maxWorkflowDepth {
		return fmt.Errorf("workflow depth %d exceeds limit %d (root counts as 1)", depth, maxWorkflowDepth)
	}
	*count++
	switch n.Type {
	case workflowTypeAgent:
		if len(n.Steps) > 0 {
			return fmt.Errorf("agent step %q must not have children", n.StepID)
		}
		if n.StepID == "" {
			return fmt.Errorf("agent step is missing step_id")
		}
		if !stepIDRE.MatchString(n.StepID) {
			return fmt.Errorf("step_id %q must match [a-zA-Z0-9_-]+", n.StepID)
		}
		if ids[n.StepID] {
			return fmt.Errorf("duplicate step_id %q", n.StepID)
		}
		ids[n.StepID] = true
		if !roles[n.Role] {
			return fmt.Errorf("step %q has unknown read-only role %q", n.StepID, n.Role)
		}
		if strings.TrimSpace(n.Task) == "" {
			return fmt.Errorf("step %q is missing task", n.StepID)
		}
		return nil
	case workflowTypeSequential, workflowTypeParallel, workflowTypeLoop:
		if len(n.Steps) == 0 {
			return fmt.Errorf("%s node %q has no steps", n.Type, n.StepID)
		}
		if n.StepID != "" {
			if !stepIDRE.MatchString(n.StepID) {
				return fmt.Errorf("step_id %q must match [a-zA-Z0-9_-]+", n.StepID)
			}
			if ids[n.StepID] {
				return fmt.Errorf("duplicate step_id %q", n.StepID)
			}
			ids[n.StepID] = true
		}
		if n.Type == workflowTypeLoop && (n.MaxIterations < 1 || n.MaxIterations > maxLoopIterations) {
			return fmt.Errorf("loop %q max_iterations must be 1..%d", n.StepID, maxLoopIterations)
		}
		for i := range n.Steps {
			if err := checkWorkflowShape(&n.Steps[i], depth+1, roles, ids, count); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown workflow node type %q", n.Type)
	}
}

func expandedLeaves(n *WorkflowNode) int {
	switch n.Type {
	case workflowTypeAgent:
		return 1
	case workflowTypeSequential, workflowTypeParallel:
		sum := 0
		for i := range n.Steps {
			sum += expandedLeaves(&n.Steps[i])
		}
		return sum
	case workflowTypeLoop:
		sum := 0
		for i := range n.Steps {
			sum += expandedLeaves(&n.Steps[i])
		}
		return n.MaxIterations * sum
	default:
		return 0
	}
}

// validateVisibility checks {{step_id}} references against the set of outputs
// guaranteed complete at each node's entry. Parallel siblings see the same
// pre-join snapshot and therefore cannot reference each other; downstream steps
// after the join can reference every branch.
func validateVisibility(n *WorkflowNode, depth int, visible map[string]bool) (map[string]bool, error) {
	switch n.Type {
	case workflowTypeAgent:
		for _, m := range stepRefRE.FindAllStringSubmatch(n.Task, -1) {
			if !visible[m[1]] {
				return nil, fmt.Errorf("step %q references %q before it is guaranteed complete", n.StepID, m[1])
			}
		}
		return map[string]bool{n.StepID: true}, nil
	case workflowTypeSequential:
		cur := cloneSet(visible)
		produced := map[string]bool{}
		for i := range n.Steps {
			out, err := validateVisibility(&n.Steps[i], depth+1, cloneSet(cur))
			if err != nil {
				return nil, err
			}
			mergeSet(cur, out)
			mergeSet(produced, out)
		}
		return produced, nil
	case workflowTypeParallel:
		produced := map[string]bool{}
		for i := range n.Steps {
			out, err := validateVisibility(&n.Steps[i], depth+1, visible)
			if err != nil {
				return nil, err
			}
			mergeSet(produced, out)
		}
		return produced, nil
	case workflowTypeLoop:
		cur := cloneSet(visible)
		produced := map[string]bool{}
		for i := range n.Steps {
			out, err := validateVisibility(&n.Steps[i], depth+1, cur)
			if err != nil {
				return nil, err
			}
			cur = mergeSet(cur, out)
			mergeSet(produced, out)
		}
		return produced, nil
	default:
		return nil, fmt.Errorf("unknown workflow node type %q", n.Type)
	}
}

func cloneSet(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mergeSet(dst, src map[string]bool) map[string]bool {
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// ExecuteWorkflow validates first, then executes the tree against f. Any
// validation error returns before the first subagent starts.
func ExecuteWorkflow(ctx context.Context, f *Factory, root *WorkflowNode) (string, error) {
	return executeWorkflow(ctx, f, root)
}

func executeWorkflow(ctx context.Context, f *Factory, root *WorkflowNode, opts ...einotool.Option) (string, error) {
	if root == nil {
		return "", fmt.Errorf("workflow is empty")
	}
	root.normalize()
	roles := map[string]bool{}
	if f != nil {
		for key := range f.Roles {
			roles[key] = true
		}
	}
	if len(roles) == 0 {
		roles = defaultWorkflowRoles
	}
	if err := validateWorkflowWithRoles(root, roles); err != nil {
		return "", err
	}
	outputs, err := execWorkflowNode(ctx, f, root, map[string]string{}, opts...)
	if err != nil {
		return "", err
	}
	return formatWorkflowOutputs(outputs), nil
}

func execWorkflowNode(ctx context.Context, f *Factory, n *WorkflowNode, outputs map[string]string, opts ...einotool.Option) (map[string]string, error) {
	switch n.Type {
	case workflowTypeAgent:
		prompt, err := substituteStepRefs(n.Task, outputs)
		if err != nil {
			return nil, err
		}
		text, err := f.runSubagent(ctx, n.Role, prompt, n.StepID, opts...)
		if err != nil {
			return nil, fmt.Errorf("step %q: %w", n.StepID, err)
		}
		return map[string]string{n.StepID: text}, nil
	case workflowTypeSequential:
		cur := cloneStringMap(outputs)
		produced := map[string]string{}
		for i := range n.Steps {
			out, err := execWorkflowNode(ctx, f, &n.Steps[i], cur, opts...)
			if err != nil {
				return nil, err
			}
			mergeStringMap(cur, out)
			mergeStringMap(produced, out)
		}
		return produced, nil
	case workflowTypeParallel:
		results := make([]map[string]string, len(n.Steps))
		g, gctx := errgroup.WithContext(ctx)
		for i := range n.Steps {
			i := i
			snapshot := cloneStringMap(outputs)
			g.Go(func() error {
				out, err := execWorkflowNode(gctx, f, &n.Steps[i], snapshot, opts...)
				if err != nil {
					return err
				}
				results[i] = out
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
		produced := map[string]string{}
		for _, out := range results {
			mergeStringMap(produced, out)
		}
		return produced, nil
	case workflowTypeLoop:
		cur := cloneStringMap(outputs)
		produced := map[string]string{}
		stop := compileStopPattern(n.StopPattern)
		for iter := 0; iter < n.MaxIterations; iter++ {
			iterationText := strings.Builder{}
			for i := range n.Steps {
				out, err := execWorkflowNode(ctx, f, &n.Steps[i], cur, opts...)
				if err != nil {
					return nil, err
				}
				mergeStringMap(cur, out)
				mergeStringMap(produced, out)
				keys := make([]string, 0, len(out))
				for k := range out {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					iterationText.WriteString(out[k])
					iterationText.WriteByte('\n')
				}
			}
			if stop != nil && stop(iterationText.String()) {
				break
			}
		}
		return produced, nil
	default:
		return nil, fmt.Errorf("unknown workflow node type %q", n.Type)
	}
}

func substituteStepRefs(task string, outputs map[string]string) (string, error) {
	var missing string
	out := stepRefRE.ReplaceAllStringFunc(task, func(m string) string {
		sub := stepRefRE.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		v, ok := outputs[sub[1]]
		if !ok {
			missing = sub[1]
			return m
		}
		return v
	})
	if missing != "" {
		return "", fmt.Errorf("unresolved step reference %q", missing)
	}
	return out, nil
}

func compileStopPattern(pattern string) func(string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return nil
	}
	if re, err := regexp.Compile(pattern); err == nil {
		return re.MatchString
	}
	return func(s string) bool { return strings.Contains(s, pattern) }
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mergeStringMap(dst, src map[string]string) {
	for k, v := range src {
		dst[k] = v
	}
}

func formatWorkflowOutputs(outputs map[string]string) string {
	if len(outputs) == 0 {
		return "工作流完成（无步骤输出）。"
	}
	keys := make([]string, 0, len(outputs))
	for k := range outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("工作流完成，步骤结果：\n")
	for _, k := range keys {
		b.WriteString("\n### " + k + "\n")
		b.WriteString(outputs[k])
		b.WriteString("\n")
	}
	return b.String()
}

// workflowNodeSchema builds a bounded JSON schema for nested workflow nodes.
func workflowNodeSchema(depth int) map[string]any {
	props := map[string]any{
		"type": map[string]any{
			"type":        "string",
			"enum":        []any{"sequential", "parallel", "loop", "agent"},
			"description": "节点类型",
		},
		"step_id": map[string]any{
			"type":        "string",
			"description": "叶子 agent 必填；整棵树唯一，用于 {{step_id}} 引用",
		},
		"role": map[string]any{
			"type":        "string",
			"enum":        []any{"recon", "traffic_analyst"},
			"description": "只读子代理角色（仅 agent 叶子）",
		},
		"task": map[string]any{
			"type":        "string",
			"description": "任务提示词，可用 {{step_id}} 引用已保证完成的上游步骤输出",
		},
		"max_iterations": map[string]any{
			"type":        "integer",
			"description": "loop 专用，1..5",
		},
		"stop_pattern": map[string]any{
			"type":        "string",
			"description": "loop 专用，某轮输出命中该子串/正则时提前结束",
		},
	}
	if depth > 0 {
		props["steps"] = map[string]any{
			"type":  "array",
			"items": workflowNodeSchema(depth - 1),
		}
	}
	return map[string]any{
		"type":       "object",
		"properties": props,
		"required":   []any{"type"},
	}
}

type workflowToolWrapper struct {
	factory   *Factory
	schemaMap map[string]any
}

var (
	_ einotool.InvokableTool        = (*workflowToolWrapper)(nil)
	_ einotools.ReadOnlyTool        = (*workflowToolWrapper)(nil)
	_ einotools.ConcurrencySafeTool = (*workflowToolWrapper)(nil)
)

func (w *workflowToolWrapper) Info(_ context.Context) (*schema.ToolInfo, error) {
	return einomodel.ToolInfoFromMap(
		"RunWorkflow",
		"执行一个声明式只读分析工作流（sequential / parallel / loop / agent）。执行前会做静态校验：深度≤3、节点≤12、循环≤5、展开叶子执行≤12、step_id 唯一、{{step_id}} 只能引用已保证完成的上游结果。任何非法计划在启动第一个子代理前即报错。",
		w.schemaMap,
	)
}

func (w *workflowToolWrapper) ReadOnly() bool        { return true }
func (w *workflowToolWrapper) ConcurrencySafe() bool { return true }

func (w *workflowToolWrapper) InvokableRun(ctx context.Context, raw string, opts ...einotool.Option) (string, error) {
	var node WorkflowNode
	var envelope struct {
		Workflow json.RawMessage `json:"workflow"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err == nil && len(envelope.Workflow) > 0 {
		if err := json.Unmarshal(envelope.Workflow, &node); err != nil {
			return "Error: invalid workflow: " + err.Error(), nil
		}
	} else if err := json.Unmarshal([]byte(raw), &node); err != nil {
		return "Error: invalid workflow: " + err.Error(), nil
	}
	text, err := executeWorkflow(ctx, w.factory, &node, opts...)
	if err != nil {
		// Propagate interrupts and parent-context cancellations untouched; only
		// ordinary subagent/workflow failures become tool text for the parent.
		if _, isInt := compose.IsInterruptRerunError(err); isInt || ctx.Err() != nil {
			return "", err
		}
		return "Error: " + err.Error(), nil
	}
	return boundOutput(ctx, text), nil
}

// NewWorkflowTool exposes the declarative read-only workflow as "RunWorkflow",
// forwarding Eino tool.Options down into each leaf adk.NewAgentTool run.
func NewWorkflowTool(f *Factory) einotool.BaseTool {
	return &workflowToolWrapper{
		factory:   f,
		schemaMap: workflowNodeSchema(maxWorkflowDepth - 1),
	}
}

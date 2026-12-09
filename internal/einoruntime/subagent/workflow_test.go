package subagent

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	einotool "github.com/cloudwego/eino/components/tool"
)

func agentNode(id, role, task string) WorkflowNode {
	return WorkflowNode{Type: "agent", StepID: id, Role: role, Task: task}
}

func seqNode(children ...WorkflowNode) WorkflowNode {
	return WorkflowNode{Type: "sequential", Steps: children}
}

func parNode(children ...WorkflowNode) WorkflowNode {
	return WorkflowNode{Type: "parallel", Steps: children}
}

func loopNode(iter int, children ...WorkflowNode) WorkflowNode {
	return WorkflowNode{Type: "loop", MaxIterations: iter, Steps: children}
}

func TestValidateWorkflowRejectsInvalidPlans(t *testing.T) {
	leaf := func(id string) WorkflowNode { return agentNode(id, "recon", "do "+id) }
	eleven := make([]WorkflowNode, 0, 11)
	for i := 0; i < 11; i++ {
		eleven = append(eleven, leaf(string(rune('a'+i))))
	}
	twelve := append(append([]WorkflowNode{}, eleven...), leaf("l"))

	cases := []struct {
		name string
		root WorkflowNode
		want string
	}{
		{"depth 4", seqNode(seqNode(seqNode(leaf("a")))), "depth"},
		{"too many nodes", seqNode(twelve...), "nodes"},
		{"loop zero", loopNode(0, leaf("a")), "max_iterations"},
		{"loop six", loopNode(6, leaf("a")), "max_iterations"},
		{"expanded leaves", loopNode(5, leaf("a"), leaf("b"), leaf("c")), "leaf runs"},
		{"duplicate step id", seqNode(leaf("a"), leaf("a")), "duplicate step_id"},
		{"unknown ref", seqNode(agentNode("a", "recon", "{{nope}}")), "before it is guaranteed"},
		{"self ref", seqNode(agentNode("a", "recon", "{{a}}")), "before it is guaranteed"},
		{"forward ref", seqNode(agentNode("a", "recon", "{{b}}"), leaf("b")), "before it is guaranteed"},
		{"parallel sibling ref", parNode(agentNode("a", "recon", "{{b}}"), leaf("b")), "before it is guaranteed"},
		{"unknown role", seqNode(agentNode("a", "writer", "x")), "unknown read-only role"},
		{"unknown type", WorkflowNode{Type: "graph", Steps: []WorkflowNode{leaf("a")}}, "unknown workflow node type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWorkflow(&tc.root)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestValidateWorkflowAcceptsValidPlans(t *testing.T) {
	cases := map[string]WorkflowNode{
		"three levels": seqNode(seqNode(agentNode("a", "recon", "x"))),
		"twelve nodes": func() WorkflowNode {
			out := make([]WorkflowNode, 11)
			for i := range out {
				out[i] = agentNode(string(rune('a'+i)), "recon", "x")
			}
			return seqNode(out...)
		}(),
		"parallel join": seqNode(parNode(agentNode("a", "recon", "x"), agentNode("b", "traffic_analyst", "y")), agentNode("c", "recon", "{{a}} {{b}}")),
		"loop refs":     loopNode(3, agentNode("a", "recon", "x"), agentNode("b", "recon", "{{a}}")),
		"alias fields":  {Type: "agent", ID: "a", SubagentType: "recon", Prompt: "x"},
	}
	for name, root := range cases {
		t.Run(name, func(t *testing.T) {
			if err := ValidateWorkflow(&root); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestInvalidWorkflowInvokesNoSubagent(t *testing.T) {
	var calls atomic.Int32
	f := NewFactory(Config{
		Roles: map[string]RoleSpec{"recon": {Key: "recon", Name: "recon"}},
		Run: func(context.Context, RoleSpec, string) (string, error) {
			calls.Add(1)
			return "ok", nil
		},
	})
	tool, ok := NewWorkflowTool(f).(einotool.InvokableTool)
	if !ok {
		t.Fatal("RunWorkflow is not an InvokableTool")
	}
	out, err := tool.InvokableRun(context.Background(),
		`{"type":"sequential","steps":[{"type":"agent","step_id":"a","role":"recon","task":"{{missing}}"}]}`)
	if err != nil {
		t.Fatalf("InvokableRun returned a Go error, want tool text: %v", err)
	}
	if !strings.HasPrefix(out, "Error:") {
		t.Fatalf("out = %q, want Error: prefix", out)
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid workflow invoked %d subagents", calls.Load())
	}
}

func TestExecuteSequentialSubstitutesUpstream(t *testing.T) {
	var prompts []string
	f := NewFactory(Config{
		Roles: map[string]RoleSpec{"recon": {Key: "recon", Name: "recon"}},
		Run: func(_ context.Context, _ RoleSpec, task string) (string, error) {
			prompts = append(prompts, task)
			return "OUT(" + task + ")", nil
		},
	})
	root := seqNode(agentNode("a", "recon", "first"), agentNode("b", "recon", "second {{a}}"))
	text, err := ExecuteWorkflow(context.Background(), f, &root)
	if err != nil {
		t.Fatalf("ExecuteWorkflow: %v", err)
	}
	if len(prompts) != 2 || prompts[0] != "first" {
		t.Fatalf("prompts = %#v", prompts)
	}
	if !strings.Contains(prompts[1], "OUT(first)") {
		t.Fatalf("downstream prompt did not substitute upstream output: %q", prompts[1])
	}
	if !strings.Contains(text, "### a") || !strings.Contains(text, "### b") {
		t.Fatalf("result missing step sections: %q", text)
	}
}

func TestExecuteParallelJoinSeesAllBranches(t *testing.T) {
	var prompts []string
	var mu sync.Mutex
	f := NewFactory(Config{
		Roles: map[string]RoleSpec{"recon": {Key: "recon", Name: "recon"}},
		Run: func(_ context.Context, _ RoleSpec, task string) (string, error) {
			mu.Lock()
			prompts = append(prompts, task)
			mu.Unlock()
			return "OUT(" + task + ")", nil
		},
	})
	root := seqNode(
		parNode(agentNode("a", "recon", "alpha"), agentNode("b", "recon", "beta")),
		agentNode("c", "recon", "{{a}} + {{b}}"),
	)
	if _, err := ExecuteWorkflow(context.Background(), f, &root); err != nil {
		t.Fatalf("ExecuteWorkflow: %v", err)
	}
	var joined string
	for _, p := range prompts {
		if strings.Contains(p, "OUT(alpha)") {
			joined = p
		}
	}
	if joined == "" || !strings.Contains(joined, "OUT(beta)") {
		t.Fatalf("join prompt missing branch outputs: %#v", prompts)
	}
}

func TestExecuteRespectsConcurrencyLimit(t *testing.T) {
	var current, maxSeen atomic.Int32
	f := NewFactory(Config{
		Roles:         map[string]RoleSpec{"recon": {Key: "recon", Name: "recon"}},
		MaxConcurrent: 2,
		Run: func(context.Context, RoleSpec, string) (string, error) {
			n := current.Add(1)
			for {
				old := maxSeen.Load()
				if n <= old || maxSeen.CompareAndSwap(old, n) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			current.Add(-1)
			return "ok", nil
		},
	})
	root := parNode(agentNode("a", "recon", "1"), agentNode("b", "recon", "2"), agentNode("c", "recon", "3"), agentNode("d", "recon", "4"))
	if _, err := ExecuteWorkflow(context.Background(), f, &root); err != nil {
		t.Fatalf("ExecuteWorkflow: %v", err)
	}
	if got := maxSeen.Load(); got > 2 {
		t.Fatalf("max concurrency = %d, limit is 2", got)
	}
}

func TestExecuteLoopStopsOnPattern(t *testing.T) {
	var calls atomic.Int32
	f := NewFactory(Config{
		Roles: map[string]RoleSpec{"recon": {Key: "recon", Name: "recon"}},
		Run: func(context.Context, RoleSpec, string) (string, error) {
			if calls.Add(1) >= 2 {
				return "STOP now", nil
			}
			return "keep going", nil
		},
	})
	root := loopNode(5, agentNode("a", "recon", "iterate"))
	root.Steps[0].Task = "iterate"
	root.StopPattern = "STOP"
	if _, err := ExecuteWorkflow(context.Background(), f, &root); err != nil {
		t.Fatalf("ExecuteWorkflow: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2 (early stop)", got)
	}
}

func TestRunSubagentRejectsNestedDepth(t *testing.T) {
	f := NewFactory(Config{
		Roles: map[string]RoleSpec{"recon": {Key: "recon", Name: "recon"}},
		Run: func(context.Context, RoleSpec, string) (string, error) {
			t.Fatal("must not run at max depth")
			return "", nil
		},
	})
	ctx := withDepth(context.Background(), maxDepth)
	if _, err := f.RunSubagent(ctx, "recon", "x", ""); err == nil {
		t.Fatal("expected depth error")
	}
}

// Package toolrun owns long-running remote/recipe calls for one agent session.
package toolrun

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/config"
	einotools "github.com/Autumn-27/artex/internal/einoruntime/tools"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
)

// CommandResult captures the bounded text output and failure flag of a local recipe command.
type CommandResult struct {
	Text    string
	IsError bool
}

type execution struct {
	id, tool, status string
	output           string
	isErr            bool
	cancel           context.CancelFunc
	done             chan struct{}
}

type Manager struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	runs   map[string]*execution
	shell  *einotools.TaskManager
	opts   config.Runtime
	wg     sync.WaitGroup
	sem    chan struct{}
}

func New(ctx context.Context) *Manager {
	ctx, cancel := context.WithCancel(ctx)
	return &Manager{ctx: ctx, cancel: cancel, runs: map[string]*execution{}, opts: config.RuntimeOptions(), sem: make(chan struct{}, 5)}
}

func (m *Manager) BindTasks(tasks *einotools.TaskManager) {
	if tasks == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shell != nil {
		return
	}
	m.shell = tasks
	if m.opts.NoOutputSeconds > 0 {
		go m.watchShell(tasks)
	}
}

func (m *Manager) Close() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

func (m *Manager) Pending() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.runs {
		if r.status == "running" {
			n++
		}
	}
	if m.shell != nil {
		n += m.shell.Pending()
	}
	return n
}

func (m *Manager) watchShell(shell *einotools.TaskManager) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-ticker.C:
			for _, task := range shell.List() {
				if task.Status.Terminal() {
					continue
				}
				last := task.StartTime
				if st, err := os.Stat(task.OutputPath); err == nil && st.ModTime().After(last) {
					last = st.ModTime()
				}
				if now.Sub(last) > time.Duration(m.opts.NoOutputSeconds)*time.Second {
					shell.Kill(task.ID)
				}
			}
		}
	}
}

type wrapped struct {
	inner   einotool.InvokableTool
	name    string
	manager *Manager
	async   bool
}

var _ einotool.InvokableTool = (*wrapped)(nil)

func (m *Manager) Wrap(t einotool.BaseTool) einotool.BaseTool {
	inv, ok := t.(einotool.InvokableTool)
	if !ok {
		return t
	}
	name := einotools.ToolName(t)
	return &wrapped{
		inner:   inv,
		name:    name,
		manager: m,
		async:   strings.HasPrefix(name, "mcp__") || strings.HasPrefix(name, "recipe__"),
	}
}

func (t *wrapped) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return t.inner.Info(ctx)
}

func (t *wrapped) ShortDescription() string {
	if s, ok := t.inner.(interface{ ShortDescription() string }); ok {
		return s.ShortDescription()
	}
	return ""
}

func (t *wrapped) AllowedAgent(agent string) bool {
	if a, ok := t.inner.(interface{ AllowedAgent(string) bool }); ok {
		return a.AllowedAgent(agent)
	}
	return true
}

func (t *wrapped) ReadOnly() bool {
	if ro, ok := t.inner.(einotools.ReadOnlyTool); ok {
		return ro.ReadOnly()
	}
	return false
}

func (t *wrapped) ConcurrencySafe() bool {
	if cs, ok := t.inner.(einotools.ConcurrencySafeTool); ok {
		return cs.ConcurrencySafe()
	}
	return false
}

func (t *wrapped) InvokableRun(ctx context.Context, input string, opts ...einotool.Option) (string, error) {
	m := t.manager
	if rc := einotools.RunContextFrom(ctx); rc.Tasks != nil {
		m.BindTasks(rc.Tasks)
	}
	if !t.async {
		return t.inner.InvokableRun(ctx, input, opts...)
	}
	if err := ctx.Err(); err != nil {
		return "Error: " + err.Error(), nil
	}
	m.mu.Lock()
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		return "Error: tool session closed", nil
	}
	// Bound retained executions, including completed results. IDs remain readable
	// for the session, so completion never races eviction.
	if len(m.runs) >= 128 {
		m.mu.Unlock()
		return "Error: session execution limit reached (128)", nil
	}
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(m.opts.ToolTimeoutSeconds)*time.Second)
	stop := context.AfterFunc(m.ctx, cancel)
	r := &execution{id: uuid.NewString(), tool: t.name, status: "running", cancel: cancel, done: make(chan struct{})}
	m.runs[r.id] = r
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer cancel()
		defer stop()
		var (
			out string
			err error
		)
		select {
		case m.sem <- struct{}{}:
			out, err = t.inner.InvokableRun(runCtx, input, opts...)
			<-m.sem
		case <-runCtx.Done():
			err = runCtx.Err()
		}
		isErr := err != nil || strings.HasPrefix(out, "Error:")
		if err != nil {
			out = "Error: " + err.Error()
		}
		m.mu.Lock()
		r.status = "completed"
		if isErr {
			r.status = "failed"
		}
		if runCtx.Err() != nil {
			r.status = "cancelled"
			isErr = true
			out = strings.TrimSpace(out + "\n" + runCtx.Err().Error())
		}
		r.output = out
		r.isErr = isErr
		close(r.done)
		m.mu.Unlock()
	}()
	timer := time.NewTimer(time.Duration(m.opts.ToolWaitSeconds) * time.Second)
	defer timer.Stop()
	select {
	case <-r.done:
		return m.result(r), nil
	case <-ctx.Done():
		cancel()
		return "Error: " + ctx.Err().Error(), nil
	case <-timer.C:
		return m.result(r), nil
	}
}

func (m *Manager) result(r *execution) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.status != "running" {
		return r.output
	}
	b, _ := json.Marshal(map[string]any{
		"status":       r.status,
		"execution_id": r.id,
		"tool":         r.tool,
		"note":         "Use wait_tool_execution or cancel_tool_execution. Remote cancellation is best effort; do not repeat a side-effecting call.",
	})
	return string(b)
}

func (m *Manager) Tools() []einotool.BaseTool {
	var out []einotool.BaseTool
	for _, toolName := range []string{"get_tool_execution", "wait_tool_execution", "cancel_tool_execution"} {
		name := toolName
		ro := name != "cancel_tool_execution"
		out = append(out, einotools.NewFuncTool(
			name,
			"Inspect, wait (up to 60 seconds), or cancel a background MCP/recipe call in this session. Cancellation of remote work is best effort.",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"execution_id": map[string]any{"type": "string"},
					"wait_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 60},
				},
				"required": []string{"execution_id"},
			},
			ro,
			true,
			func(ctx context.Context, in string) (string, error) {
				var a struct {
					ID   string `json:"execution_id"`
					Wait int    `json:"wait_seconds"`
				}
				if err := json.Unmarshal([]byte(in), &a); err != nil {
					return "Error: " + err.Error(), nil
				}
				m.mu.Lock()
				r := m.runs[a.ID]
				m.mu.Unlock()
				if r == nil {
					return "Error: execution_id not found in this session", nil
				}
				if name == "cancel_tool_execution" {
					r.cancel()
					return "Cancellation requested; remote server work may still be running.", nil
				}
				if name == "wait_tool_execution" {
					if a.Wait <= 0 {
						a.Wait = 10
					}
					if a.Wait > 60 {
						a.Wait = 60
					}
					timer := time.NewTimer(time.Duration(a.Wait) * time.Second)
					defer timer.Stop()
					select {
					case <-r.done:
					case <-ctx.Done():
						return "Error: " + ctx.Err().Error(), nil
					case <-timer.C:
					}
				}
				return m.result(r), nil
			},
		))
	}
	return out
}

func (m *Manager) String() string { return fmt.Sprintf("%d pending tool executions", m.Pending()) }

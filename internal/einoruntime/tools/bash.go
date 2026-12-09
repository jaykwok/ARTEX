package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// TaskStatus describes the lifecycle of a background Bash task.
type TaskStatus string

const (
	TaskRunning   TaskStatus = "running"
	TaskCompleted TaskStatus = "completed"
	TaskFailed    TaskStatus = "failed"
	TaskKilled    TaskStatus = "killed"
)

func (s TaskStatus) Terminal() bool {
	return s == TaskCompleted || s == TaskFailed || s == TaskKilled
}

// BackgroundTask is one background Bash execution tracked by TaskManager.
type BackgroundTask struct {
	ID         string     `json:"id"`
	Command    string     `json:"command"`
	Status     TaskStatus `json:"status"`
	StartTime  time.Time  `json:"start_time"`
	EndTime    *time.Time `json:"end_time,omitempty"`
	ExitCode   int        `json:"exit_code"`
	OutputPath string     `json:"output_path"`
	Error      string     `json:"error,omitempty"`

	cancel context.CancelFunc
	done   chan struct{}
}

// TaskManager owns background Bash subprocesses for a single agent session and
// guarantees cleanup on Close().
type TaskManager struct {
	mu          sync.Mutex
	ctx         context.Context
	cancel      context.CancelFunc
	dir         string
	noOutputDur time.Duration
	tasks       map[string]*BackgroundTask
	wg          sync.WaitGroup
}

// NewTaskManager creates a session-scoped background task manager.
func NewTaskManager(parent context.Context, outputDir string, noOutputTimeout time.Duration) *TaskManager {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	m := &TaskManager{
		ctx:         ctx,
		cancel:      cancel,
		dir:         outputDir,
		noOutputDur: noOutputTimeout,
		tasks:       map[string]*BackgroundTask{},
	}
	if noOutputTimeout > 0 {
		m.wg.Add(1)
		go m.watchNoOutput()
	}
	return m
}

func (m *TaskManager) watchNoOutput() {
	defer m.wg.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-ticker.C:
			for _, t := range m.List() {
				if t.Status.Terminal() {
					continue
				}
				last := t.StartTime
				if st, err := os.Stat(t.OutputPath); err == nil && st.ModTime().After(last) {
					last = st.ModTime()
				}
				if now.Sub(last) > m.noOutputDur {
					m.Kill(t.ID)
				}
			}
		}
	}
}

// Pending returns the count of still-running background Bash tasks.
func (m *TaskManager) Pending() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, t := range m.tasks {
		if !t.Status.Terminal() {
			n++
		}
	}
	return n
}

// List returns snapshots of all tracked tasks ordered by StartTime.
func (m *TaskManager) List() []BackgroundTask {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	out := make([]BackgroundTask, 0, len(m.tasks))
	for _, t := range m.tasks {
		out = append(out, BackgroundTask{
			ID: t.ID, Command: t.Command, Status: t.Status,
			StartTime: t.StartTime, EndTime: t.EndTime, ExitCode: t.ExitCode,
			OutputPath: t.OutputPath, Error: t.Error,
		})
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].StartTime.Before(out[j].StartTime) })
	return out
}

// Kill cancels and terminates a running background task.
func (m *TaskManager) Kill(id string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	t := m.tasks[id]
	if t == nil || t.Status.Terminal() {
		m.mu.Unlock()
		return false
	}
	t.Status = TaskKilled
	now := time.Now()
	t.EndTime = &now
	cancel := t.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return true
}

// Close terminates all running background tasks and waits briefly for exit.
func (m *TaskManager) Close() {
	if m == nil {
		return
	}
	m.cancel()
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

func (m *TaskManager) start(cfg Config, command string, timeout time.Duration) (*BackgroundTask, error) {
	outDir := m.dir
	if outDir == "" {
		outDir = cfg.OutputDir
	}
	if outDir == "" {
		outDir = os.TempDir()
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return nil, err
	}
	id := "bg-" + uuid.NewString()[:8]
	outPath := filepath.Join(outDir, id+".log")
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}

	taskCtx, cancel := context.WithCancel(m.ctx)
	if timeout > 0 {
		taskCtx, cancel = context.WithTimeout(m.ctx, timeout)
	}
	bin, args := shellCommand(command)
	cmd := exec.CommandContext(taskCtx, bin, args...)
	cmd.Dir = cfg.WorkingDir
	cmd.Env = mergeEnv(os.Environ(), cfg.BashEnv)
	cmd.Stdout = f
	cmd.Stderr = f
	PrepareCommand(cmd)

	if err := cmd.Start(); err != nil {
		_ = f.Close()
		cancel()
		return nil, err
	}
	release, _ := ContainCommand(cmd)
	// CommandContext kills only the direct process; also terminate the whole
	// process group when the task is cancelled or times out.
	stopKill := context.AfterFunc(taskCtx, func() { KillCommand(cmd) })

	bt := &BackgroundTask{
		ID:         id,
		Command:    command,
		Status:     TaskRunning,
		StartTime:  time.Now(),
		OutputPath: outPath,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	m.mu.Lock()
	m.tasks[id] = bt
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(bt.done)
		defer cancel()
		defer func() { _ = f.Close() }()
		if release != nil {
			defer release()
		}
		waitErr := cmd.Wait()
		stopKill()
		now := time.Now()
		m.mu.Lock()
		defer m.mu.Unlock()
		if bt.Status != TaskKilled {
			if waitErr != nil {
				bt.Status = TaskFailed
				bt.Error = waitErr.Error()
				var ee *exec.ExitError
				if errors.As(waitErr, &ee) {
					bt.ExitCode = ee.ExitCode()
				} else {
					bt.ExitCode = -1
				}
			} else {
				bt.Status = TaskCompleted
				bt.ExitCode = 0
			}
		}
		bt.EndTime = &now
	}()
	return bt, nil
}

// NewBashTool constructs the native Eino Bash tool.
func NewBashTool(cfg Config) *FuncTool {
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":           map[string]any{"type": "string", "description": "Shell command to execute."},
			"timeout_ms":        map[string]any{"type": "integer", "description": "Optional timeout in milliseconds (default 120000, max 600000)."},
			"run_in_background": map[string]any{"type": "boolean", "description": "Run command asynchronously and return a task id."},
		},
		"required": []any{"command"},
	}
	return NewFuncTool("Bash", "Execute a shell command in the agent working directory. Supports timeout_ms and run_in_background.", schemaMap, false, false,
		func(ctx context.Context, raw string) (string, error) {
			var in struct {
				Command         string `json:"command"`
				TimeoutMS       int    `json:"timeout_ms"`
				RunInBackground bool   `json:"run_in_background"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", fmt.Errorf("invalid Bash arguments: %w", err)
			}
			if strings.TrimSpace(in.Command) == "" {
				return "Error: command is required", nil
			}
			timeout := 120 * time.Second
			if in.TimeoutMS > 0 {
				timeout = time.Duration(in.TimeoutMS) * time.Millisecond
				if timeout > 600*time.Second {
					timeout = 600 * time.Second
				}
			}
			c := cfg
			rc := RunContextFrom(ctx)
			if c.WorkingDir == "" {
				c.WorkingDir = rc.WorkingDir
			}
			if c.OutputDir == "" {
				c.OutputDir = rc.OutputDir
			}
			if c.MaxOutputChars <= 0 {
				c.MaxOutputChars = rc.MaxOutputChars
			}
			if len(c.BashEnv) == 0 {
				c.BashEnv = rc.Env
			}
			if c.Tasks == nil {
				c.Tasks = rc.Tasks
			}
			if in.RunInBackground {
				if c.Tasks == nil {
					return "Error: background tasks are not enabled in this session", nil
				}
				bt, err := c.Tasks.start(c, in.Command, timeout)
				if err != nil {
					return fmt.Sprintf("Error: starting background command: %v", err), nil
				}
				return fmt.Sprintf("Started background task %s (output: %s). Use TaskOutput or TaskStop to inspect or cancel.", bt.ID, bt.OutputPath), nil
			}
			out, _ := RunBash(ctx, c, in.Command, timeout)
			return out, nil
		})
}

// RunBash executes one shell command in c's working directory and environment,
// returning bounded output and an authoritative isErr flag derived from the
// actual process exit/timeout/cancel outcome rather than stdout prefix guessing.
func RunBash(ctx context.Context, cfg Config, command string, timeout time.Duration) (string, bool) {
	rc := RunContextFrom(ctx)
	c := cfg
	if c.WorkingDir == "" {
		c.WorkingDir = rc.WorkingDir
	}
	if c.OutputDir == "" {
		c.OutputDir = rc.OutputDir
	}
	if c.MaxOutputChars <= 0 {
		c.MaxOutputChars = rc.MaxOutputChars
	}
	if len(c.BashEnv) == 0 {
		c.BashEnv = rc.Env
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	bin, args := shellCommand(command)
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Dir = c.WorkingDir
	cmd.Env = mergeEnv(os.Environ(), c.BashEnv)
	buf := &limitedBuffer{limit: 4 << 20}
	cmd.Stdout = buf
	cmd.Stderr = buf
	PrepareCommand(cmd)

	if err := cmd.Start(); err != nil {
		return fmt.Sprintf("Error: executing command: %v", err), true
	}
	release, _ := ContainCommand(cmd)
	if release != nil {
		defer release()
	}
	stopKill := context.AfterFunc(runCtx, func() {
		KillCommand(cmd)
	})
	err := cmd.Wait()
	stopKill()

	out := buf.String()
	isErr := err != nil
	if err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			out += fmt.Sprintf("\n[command timed out after %s]", timeout)
		} else if ctx.Err() != nil {
			out += "\n[command cancelled]"
		} else {
			out += fmt.Sprintf("\n[exit error: %v]", err)
		}
	}
	if strings.TrimSpace(out) == "" {
		out = "(no output)"
	}
	return CaptureOutput(c.OutputDir, c.WorkingDir, c.MaxOutputChars, out), isErr
}

// NewTaskOutputTool retrieves status and output for a background Bash task.
func NewTaskOutputTool(m *TaskManager, cfg Config) *FuncTool {
	schemaMap := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task_id":    map[string]any{"type": "string", "description": "Background task ID."},
			"wait":       map[string]any{"type": "boolean", "description": "Wait for completion up to timeout_ms."},
			"timeout_ms": map[string]any{"type": "integer", "description": "Max wait duration in ms (default 30000)."},
		},
		"required": []any{"task_id"},
	}
	return NewFuncTool("TaskOutput", "Read status and output from a background Bash task.", schemaMap, true, true,
		func(ctx context.Context, raw string) (string, error) {
			var in struct {
				TaskID    string `json:"task_id"`
				Wait      bool   `json:"wait"`
				TimeoutMS int    `json:"timeout_ms"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			m.mu.Lock()
			t := m.tasks[in.TaskID]
			m.mu.Unlock()
			if t == nil {
				return fmt.Sprintf("Error: unknown task_id %q", in.TaskID), nil
			}
			if in.Wait {
				waitDur := 30 * time.Second
				if in.TimeoutMS > 0 {
					waitDur = time.Duration(in.TimeoutMS) * time.Millisecond
				}
				timer := time.NewTimer(waitDur)
				select {
				case <-t.done:
					timer.Stop()
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return "", ctx.Err()
				}
			}
			m.mu.Lock()
			status, exitCode, outPath, errMsg := t.Status, t.ExitCode, t.OutputPath, t.Error
			m.mu.Unlock()
			data := readFileBounded(outPath, 4<<20)
			header := fmt.Sprintf("task_id=%s status=%s exit_code=%d", in.TaskID, status, exitCode)
			if errMsg != "" {
				header += " error=" + errMsg
			}
			body := CaptureOutput(cfg.OutputDir, cfg.WorkingDir, cfg.MaxOutputChars, string(data))
			return header + "\n" + body, nil
		})
}

// NewTaskStopTool cancels a running background Bash task.
func NewTaskStopTool(m *TaskManager) *FuncTool {
	schemaMap := map[string]any{
		"type":       "object",
		"properties": map[string]any{"task_id": map[string]any{"type": "string", "description": "Background task ID to stop."}},
		"required":   []any{"task_id"},
	}
	return NewFuncTool("TaskStop", "Stop a running background Bash task.", schemaMap, false, false,
		func(_ context.Context, raw string) (string, error) {
			var in struct {
				TaskID string `json:"task_id"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			if m.Kill(in.TaskID) {
				return fmt.Sprintf("Stopped task %s", in.TaskID), nil
			}
			return fmt.Sprintf("Task %s is not running or does not exist", in.TaskID), nil
		})
}

// NewTaskListTool lists background Bash tasks in the current session.
func NewTaskListTool(m *TaskManager) *FuncTool {
	return NewFuncTool("TaskList", "List background Bash tasks and their status.", map[string]any{"type": "object", "properties": map[string]any{}}, true, true,
		func(_ context.Context, _ string) (string, error) {
			b, _ := json.Marshal(m.List())
			return string(b), nil
		})
}

func mergeEnv(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(extra))
	idx := make(map[string]int, len(base))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			idx[strings.ToUpper(k)] = len(out)
		}
		out = append(out, kv)
	}
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok {
			uk := strings.ToUpper(k)
			if pos, exists := idx[uk]; exists {
				out[pos] = kv
				continue
			}
			idx[uk] = len(out)
		}
		out = append(out, kv)
	}
	return out
}

// limitedBuffer caps captured stdout/stderr bytes in memory so runaway commands
// cannot OOM the server process.
type limitedBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	limit   int
	dropped int64
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		b.dropped += int64(len(p))
		return len(p), nil
	}
	if len(p) <= rem {
		_, _ = b.buf.Write(p)
		return len(p), nil
	}
	_, _ = b.buf.Write(p[:rem])
	b.dropped += int64(len(p) - rem)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dropped <= 0 {
		return b.buf.String()
	}
	return fmt.Sprintf("%s\n[output truncated in memory: omitted %d bytes above %d-byte limit]", b.buf.String(), b.dropped, b.limit)
}

// readFileBounded reads up to maxBytes from path (preserving head + tail when
// the file is larger) so TaskOutput cannot OOM on multi-hundred-MB logs.
func readFileBounded(path string, maxBytes int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || maxBytes <= 0 || st.Size() <= maxBytes {
		b, _ := io.ReadAll(io.LimitReader(f, maxBytes+1))
		return b
	}
	half := maxBytes / 2
	head := make([]byte, half)
	nh, _ := io.ReadFull(f, head)
	head = head[:nh]

	tail := make([]byte, half)
	if _, err := f.Seek(-half, io.SeekEnd); err == nil {
		nt, _ := io.ReadFull(f, tail)
		tail = tail[:nt]
	} else {
		tail = nil
	}
	omitted := st.Size() - int64(len(head)) - int64(len(tail))
	var out bytes.Buffer
	out.Grow(len(head) + len(tail) + 96)
	out.Write(head)
	fmt.Fprintf(&out, "\n... [omitted %d bytes from %s] ...\n", omitted, path)
	out.Write(tail)
	return out.Bytes()
}

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/google/uuid"
)

// ShellManager owns interactive PTY sessions for a single agent run.
type ShellManager struct {
	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	sessions map[string]*ptySession
}

// NewShellManager creates a session-scoped PTY manager.
func NewShellManager(parent context.Context) *ShellManager {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &ShellManager{
		ctx:      ctx,
		cancel:   cancel,
		sessions: map[string]*ptySession{},
	}
}

// Close kills and cleans up every active PTY session.
func (m *ShellManager) Close() {
	if m == nil {
		return
	}
	m.cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, s := range m.sessions {
		_ = s.close()
		delete(m.sessions, id)
	}
}

// ShellSessionTools returns the 5 interactive PTY shell tools (shell_open,
// shell_send, shell_read, shell_list, shell_close) matching ARTEX's guard and
// prompt contracts.
func ShellSessionTools(cfg Config) []einotool.BaseTool {
	fallbackMgr := cfg.Shells
	resolveMgr := func(ctx context.Context) *ShellManager {
		if rc := RunContextFrom(ctx); rc.Shells != nil {
			return rc.Shells
		}
		if fallbackMgr == nil {
			fallbackMgr = NewShellManager(context.Background())
		}
		return fallbackMgr
	}
	resolveCfg := func(ctx context.Context) Config {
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
		return c
	}
	return []einotool.BaseTool{
		NewFuncTool("shell_open", "Open an interactive PTY shell session for REPLs, ssh, msfconsole, mysql/psql, or reverse shells.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "Interactive command to launch (e.g. 'python3', 'ssh user@host', 'bash')."},
				"cols":    map[string]any{"type": "integer", "description": "Terminal columns (default 120)."},
				"rows":    map[string]any{"type": "integer", "description": "Terminal rows (default 40)."},
				"wait_ms": map[string]any{"type": "integer", "description": "Initial wait in ms before capturing screen (default 800)."},
			},
			"required": []any{"command"},
		}, false, false, func(ctx context.Context, raw string) (string, error) {
			var in struct {
				Command string `json:"command"`
				Cols    int    `json:"cols"`
				Rows    int    `json:"rows"`
				WaitMS  int    `json:"wait_ms"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			mgr := resolveMgr(ctx)
			c := resolveCfg(ctx)
			id := "sh-" + uuid.NewString()[:8]
			sess, err := startPTYSession(mgr.ctx, id, in.Command, c.WorkingDir, c.BashEnv, in.Cols, in.Rows)
			if err != nil {
				return fmt.Sprintf("Error: opening shell: %v", err), nil
			}
			mgr.mu.Lock()
			mgr.sessions[id] = sess
			mgr.mu.Unlock()
			waitMS := in.WaitMS
			if waitMS <= 0 {
				waitMS = 800
			}
			waitBrief(ctx, waitMS)
			screen, closed, _ := sess.snapshot()
			return fmt.Sprintf("session_id=%s closed=%v\n%s", id, closed, CaptureOutput(c.OutputDir, c.WorkingDir, c.MaxOutputChars, strings.TrimRight(screen, "\n "))), nil
		}),

		NewFuncTool("shell_send", "Send text/keystrokes to an open interactive PTY shell session and read the updated screen.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session_id": map[string]any{"type": "string"},
				"text":       map[string]any{"type": "string", "description": "Input text to send."},
				"enter":      map[string]any{"type": "boolean", "description": "Append newline after text (default true)."},
				"wait_ms":    map[string]any{"type": "integer", "description": "Wait duration before snapshot (default 800)."},
			},
			"required": []any{"session_id", "text"},
		}, false, false, func(ctx context.Context, raw string) (string, error) {
			var in struct {
				SessionID string `json:"session_id"`
				Text      string `json:"text"`
				Enter     *bool  `json:"enter"`
				WaitMS    int    `json:"wait_ms"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			mgr := resolveMgr(ctx)
			c := resolveCfg(ctx)
			mgr.mu.Lock()
			sess := mgr.sessions[in.SessionID]
			mgr.mu.Unlock()
			if sess == nil {
				return fmt.Sprintf("Error: unknown shell session %q", in.SessionID), nil
			}
			payload := in.Text
			if in.Enter == nil || *in.Enter {
				payload += "\n"
			}
			if err := sess.write(payload); err != nil {
				return fmt.Sprintf("Error: sending to %s: %v", in.SessionID, err), nil
			}
			waitMS := in.WaitMS
			if waitMS <= 0 {
				waitMS = 800
			}
			waitBrief(ctx, waitMS)
			screen, closed, _ := sess.snapshot()
			return fmt.Sprintf("session_id=%s closed=%v\n%s", in.SessionID, closed, CaptureOutput(c.OutputDir, c.WorkingDir, c.MaxOutputChars, strings.TrimRight(screen, "\n "))), nil
		}),

		NewFuncTool("shell_read", "Read the current terminal screen of an interactive PTY shell session.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session_id": map[string]any{"type": "string"},
				"wait_ms":    map[string]any{"type": "integer", "description": "Optional wait in ms before reading."},
			},
			"required": []any{"session_id"},
		}, true, true, func(ctx context.Context, raw string) (string, error) {
			var in struct {
				SessionID string `json:"session_id"`
				WaitMS    int    `json:"wait_ms"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			mgr := resolveMgr(ctx)
			c := resolveCfg(ctx)
			mgr.mu.Lock()
			sess := mgr.sessions[in.SessionID]
			mgr.mu.Unlock()
			if sess == nil {
				return fmt.Sprintf("Error: unknown shell session %q", in.SessionID), nil
			}
			if in.WaitMS > 0 {
				waitBrief(ctx, in.WaitMS)
			}
			screen, closed, _ := sess.snapshot()
			return fmt.Sprintf("session_id=%s closed=%v\n%s", in.SessionID, closed, CaptureOutput(c.OutputDir, c.WorkingDir, c.MaxOutputChars, strings.TrimRight(screen, "\n "))), nil
		}),

		NewFuncTool("shell_list", "List active interactive PTY shell sessions.", map[string]any{"type": "object", "properties": map[string]any{}}, true, true,
			func(ctx context.Context, _ string) (string, error) {
				mgr := resolveMgr(ctx)
				mgr.mu.Lock()
				type row struct {
					SessionID string `json:"session_id"`
					Command   string `json:"command"`
					Closed    bool   `json:"closed"`
				}
				var list []row
				for id, s := range mgr.sessions {
					_, closed, _ := s.snapshot()
					list = append(list, row{SessionID: id, Command: s.command, Closed: closed})
				}
				mgr.mu.Unlock()
				b, _ := json.Marshal(list)
				return string(b), nil
			}),

		NewFuncTool("shell_close", "Close and terminate an interactive PTY shell session.", map[string]any{
			"type":       "object",
			"properties": map[string]any{"session_id": map[string]any{"type": "string"}},
			"required":   []any{"session_id"},
		}, false, false, func(ctx context.Context, raw string) (string, error) {
			var in struct {
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				return "", err
			}
			mgr := resolveMgr(ctx)
			mgr.mu.Lock()
			sess := mgr.sessions[in.SessionID]
			delete(mgr.sessions, in.SessionID)
			mgr.mu.Unlock()
			if sess == nil {
				return fmt.Sprintf("Shell session %q not found", in.SessionID), nil
			}
			_ = sess.close()
			return fmt.Sprintf("Closed shell session %s", in.SessionID), nil
		}),
	}
}

func waitBrief(ctx context.Context, ms int) {
	if ms > 15000 {
		ms = 15000
	}
	t := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

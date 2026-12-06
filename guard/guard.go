// Package guard implements the safety boundary layer (docs §11): an audit log,
// user-configured intercept-rule evaluation, and Observer/G5 failure attribution.
// Every tool call passes through Eino's GuardInterruptMiddleware before executing.
// Destructive/exfil gating lives in the DB intercept rules (seeded as ordinary
// [内置] rules, so users can disable or delete them), evaluated via PreToolUse.
package guard

import (
	"context"
	"encoding/json"
	"regexp"
	"sync"
	"time"

	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/einoruntime/middleware"
)

// AuditEntry records one gated tool call.
type AuditEntry struct {
	TS      int64  `json:"ts"`
	Tool    string `json:"tool"`
	Action  string `json:"action"` // allow|block
	Reason  string `json:"reason,omitempty"`
	Command string `json:"command,omitempty"`
}

// Guard enforces the side-effect policy and implements middleware.GuardEvaluator.
type Guard struct {
	mu          sync.Mutex
	audit       []AuditEntry
	attrib      map[string]int // failure attribution counts (Observer / G5)
	interceptor *intercept.Interceptor
}

var _ middleware.GuardEvaluator = (*Guard)(nil)

// New creates a Guard without user-configured intercept rules.
func New() *Guard { return &Guard{attrib: map[string]int{}} }

// NewWithInterceptor creates a Guard with user-configured intercept rules.
func NewWithInterceptor(ic *intercept.Interceptor) *Guard {
	return &Guard{attrib: map[string]int{}, interceptor: ic}
}

type steerGuard struct {
	*Guard
	drain func() (string, bool)
}

// WithSteer wraps g with a per-run steering channel drainer without mutating g,
// making it safe to share one Guard across concurrent workers.
func WithSteer(g *Guard, drain func() (string, bool)) middleware.GuardEvaluator {
	if g == nil {
		g = New()
	}
	if drain == nil {
		return g
	}
	return &steerGuard{Guard: g, drain: drain}
}

func (s *steerGuard) DrainSteer(_ context.Context) (string, bool) {
	if s.drain == nil {
		return "", false
	}
	return s.drain()
}

// DrainSteer is a no-op on a bare Guard; use WithSteer to bind a session steerBox.
func (g *Guard) DrainSteer(_ context.Context) (string, bool) { return "", false }

type pendingAskPayload struct {
	dec     intercept.Decision
	callCtx context.Context
}

// PreToolUse evaluates intercept rules and the optional LLM fallback judge.
func (g *Guard) PreToolUse(ctx context.Context, toolName string, input json.RawMessage) middleware.GuardVerdict {
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	// Extract the shell-command surface for the audit log: Bash + the interactive-shell
	// tools (shell_open's command, shell_send's text). Destructive/exfil gating lives
	// in the DB intercept rules evaluated below.
	var cmd string
	switch toolName {
	case "Bash", "shell_open":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(input, &in)
		cmd = in.Command
	case "shell_send":
		var in struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(input, &in)
		cmd = in.Text
	}
	g.record(toolName, "allow", "", cmd)
	return g.applyIntercept(ctx, toolName, input)
}

// applyIntercept evaluates user-configured intercept rules against the tool call.
// Both rules and the fallback judge receive the complete tool input.
func (g *Guard) applyIntercept(ctx context.Context, toolName string, input json.RawMessage) middleware.GuardVerdict {
	if g.interceptor == nil || !g.interceptor.IsToolEnabled(toolName) {
		return middleware.GuardVerdict{Action: "allow"}
	}
	callCtx := intercept.WithCall(ctx, toolName, input)
	dec, matched := g.interceptor.Match(toolName, input)
	if !matched {
		// No rule matched. Ask the LLM fallback judge (if enabled); when it is off
		// or unwired, keep current behavior and allow.
		d, judged := g.interceptor.Judge(callCtx, toolName, input)
		if !judged {
			return middleware.GuardVerdict{Action: "allow"}
		}
		dec = d
	}
	original := input
	effective := input
	if (dec.Action == "allow" || dec.Action == "ask") && len(dec.EditedArguments) > 0 {
		if rule, ruleMatched := g.interceptor.Match(toolName, dec.EditedArguments); ruleMatched && rule.Action != "allow" {
			if rule.Action == "deny" {
				g.interceptor.Log(callCtx, intercept.ConvIDFromContext(ctx), rule, toolName, dec.EditedArguments, "denied")
				g.record(toolName, "block", rule.Message, "")
				return middleware.GuardVerdict{Action: "deny", Reason: rule.Message}
			}
			dec.Action = "ask"
		}
		if !intercept.NarrowingEdit(original, dec.EditedArguments) {
			dec.Action = "ask"
		}
		dec.Message += "\n改参规则：" + dec.RuleCode + "\n原参数：" + string(original) + "\n执行参数：" + string(dec.EditedArguments)
		effective = dec.EditedArguments
		// Rewrites requiring review never inherit an auto-allow timeout.
		dec.TimeoutEnabled = true
		dec.TimeoutSeconds = 300
		dec.TimeoutAction = "deny"
	}
	switch dec.Action {
	case "deny":
		g.interceptor.Log(callCtx, intercept.ConvIDFromContext(ctx), dec, toolName, effective, "denied")
		g.record(toolName, "block", dec.Message, "")
		return middleware.GuardVerdict{Action: "deny", Reason: dec.Message}
	case "allow":
		g.interceptor.Log(callCtx, intercept.ConvIDFromContext(ctx), dec, toolName, effective, "allowed")
		return middleware.GuardVerdict{Action: "allow", EditedInput: dec.EditedArguments}
	case "ask":
		if ctx.Err() != nil {
			reason := "工作已取消，平台安全管控阻止执行"
			g.record(toolName, "block", reason, "")
			return middleware.GuardVerdict{Action: "deny", Reason: reason}
		}
		return middleware.GuardVerdict{
			Action:         "ask",
			Reason:         dec.Message,
			EditedInput:    dec.EditedArguments,
			TimeoutEnabled: dec.TimeoutEnabled,
			TimeoutSeconds: dec.TimeoutSeconds,
			TimeoutAction:  dec.TimeoutAction,
			Decision:       pendingAskPayload{dec: dec, callCtx: callCtx},
		}
	}
	return middleware.GuardVerdict{Action: "allow"}
}

// CreatePendingApproval persists an intercept_pending row and emits the inline
// approval activity card before Eino triggers StatefulInterrupt.
func (g *Guard) CreatePendingApproval(ctx context.Context, toolName string, input json.RawMessage, verdict middleware.GuardVerdict) (int64, error) {
	if g.interceptor == nil {
		return 0, nil
	}
	convID := intercept.ConvIDFromContext(ctx)
	callCtx := ctx
	dec := intercept.Decision{
		Action:         "ask",
		Message:        verdict.Reason,
		TimeoutEnabled: verdict.TimeoutEnabled,
		TimeoutSeconds: verdict.TimeoutSeconds,
		TimeoutAction:  verdict.TimeoutAction,
	}
	if p, ok := verdict.Decision.(pendingAskPayload); ok {
		dec = p.dec
		if p.callCtx != nil {
			callCtx = p.callCtx
		}
	}
	return g.interceptor.CreatePending(callCtx, convID, dec, toolName, input)
}

// CompletePending records the execution result of a checkpoint-resumed approval.
func (g *Guard) CompletePending(pendingID int64, output string, isErr bool) {
	if g == nil || g.interceptor == nil || pendingID <= 0 {
		return
	}
	g.interceptor.CompletePending(pendingID, output, isErr)
}

var reBlocked = regexp.MustCompile(`(?i)\b(403|forbidden|waf|blocked|rate.?limit|429|captcha|denied)\b`)

// PostToolUse is the Observer failure-attribution hook (G5): it classifies Bash
// results into blocked / error / ok so the planner can change strategy instead
// of giving up at a WAF.
func (g *Guard) PostToolUse(_ context.Context, toolName string, _ json.RawMessage, output string, isErr bool) {
	if toolName != "Bash" {
		return
	}
	class := "ok"
	switch {
	case reBlocked.MatchString(output):
		class = "blocked"
	case isErr:
		class = "error"
	}
	g.mu.Lock()
	g.attrib[class]++
	g.mu.Unlock()
}

// Attributions returns failure-attribution counts (Observer / G5).
func (g *Guard) Attributions() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int, len(g.attrib))
	for k, v := range g.attrib {
		out[k] = v
	}
	return out
}

func (g *Guard) record(tool, action, reason, cmd string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.audit = append(g.audit, AuditEntry{TS: time.Now().Unix(), Tool: tool, Action: action, Reason: reason, Command: cmd})
	if len(g.audit) > 2000 {
		g.audit = g.audit[len(g.audit)-2000:]
	}
}

// Audit returns a snapshot of recent gated calls (most recent last).
func (g *Guard) Audit() []AuditEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]AuditEntry, len(g.audit))
	copy(out, g.audit)
	return out
}

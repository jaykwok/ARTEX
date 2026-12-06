package llmpool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// Compile-time check that *Pool implements Eino's ToolCallingChatModel.
var _ model.ToolCallingChatModel = (*Pool)(nil)

// Member is one LLM profile in the chain, already built into a ChatModel (wrapped
// with the recorder by the caller, so a failed attempt is still recorded under
// its own profile name).
type Member struct {
	ID       int64  // llm_profiles.id
	Name     string // profile name, for logs / UI
	Model    string
	Format   string // "anthropic" | "openai" | "openai-responses"
	Priority int    // the profile's configured priority (display only)
	Active   bool   // is_default (display only)
	// Rank is the ordering key the caller assigned: higher goes first, and members
	// sharing a Rank take turns leading (load-spreading across duplicate keys).
	// The caller encodes "active profile heads the chain" as a Rank above every
	// user-settable priority, so this type needs no policy of its own.
	Rank int
	// WindowTokens is the profile's context window in tokens. A member whose
	// window can't hold the request is skipped rather than made to fail on it.
	WindowTokens int
	Prov         model.ToolCallingChatModel
}

// RankActive is the Rank the caller gives the chain head (the active profile, or
// an explicitly bound one) so it always outranks any configured priority.
const RankActive = int(^uint(0)>>1) - 1

// ErrExhausted is returned when every member of the chain failed.
var ErrExhausted = errors.New("LLM 轮询：所有配置均不可用")

// Pool is an Eino model.ToolCallingChatModel that fails over across an ordered
// chain of members. Safe for concurrent use.
type Pool struct {
	members []*Member // in chain order (active first, then priority DESC)
	health  *Registry
	rr      *atomic.Uint64 // shared across WithTools clones so rotation persists
	tools   []*schema.ToolInfo
}

// New builds a Pool over members (already in chain order). Returns nil when the
// chain is empty. A single-member chain is still a valid Pool — it just behaves
// like the bare ChatModel.
func New(members []*Member, health *Registry) *Pool {
	if len(members) == 0 {
		return nil
	}
	if health == nil {
		health = NewRegistry(nil, nil)
	}
	return &Pool{members: members, health: health, rr: &atomic.Uint64{}}
}

// Members returns the chain in order (read-only).
func (p *Pool) Members() []*Member { return p.members }

// Head returns the first member of the chain.
func (p *Pool) Head() *Member { return p.members[0] }

// WithTools returns a Pool clone whose members have tools bound while sharing
// the same health registry and round-robin counter.
func (p *Pool) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	nextMembers := make([]*Member, len(p.members))
	for i, m := range p.members {
		bound, err := m.Prov.WithTools(tools)
		if err != nil {
			return nil, err
		}
		cp := *m
		cp.Prov = bound
		nextMembers[i] = &cp
	}
	toolsCopy := make([]*schema.ToolInfo, len(tools))
	copy(toolsCopy, tools)
	return &Pool{
		members: nextMembers,
		health:  p.health,
		rr:      p.rr,
		tools:   toolsCopy,
	}, nil
}

// Stream implements model.ToolCallingChatModel with safe-window failover.
//
// The one hard rule: a member may only be abandoned BEFORE it has yielded any
// chunk. Once text or a tool_call has reached the caller, re-sending the same
// request to another model would duplicate output and corrupt the conversation
// history — so a mid-stream failure is surfaced as-is.
func (p *Pool) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	order := p.order(input, opts)
	var lastErr error
	for i, m := range order {
		innerSR, err := m.Prov.Stream(ctx, input, opts...)
		if err != nil {
			if !shouldFailover(ctx, err) {
				p.health.Pass(m.ID)
				return nil, err
			}
			lastErr = err
			p.tripMember(m, i, order, err)
			continue
		}

		// Peek the very first chunk in the safe window (nothing reached caller yet).
		first, rErr := innerSR.Recv()
		if errors.Is(rErr, io.EOF) {
			innerSR.Close()
			p.health.Pass(m.ID)
			return schema.StreamReaderFromArray([]*schema.Message{}), nil
		}
		if rErr != nil {
			innerSR.Close()
			if !shouldFailover(ctx, rErr) {
				p.health.Pass(m.ID)
				return nil, rErr
			}
			lastErr = rErr
			p.tripMember(m, i, order, rErr)
			continue
		}

		// Past the safe window: commit to this member and forward lazily.
		memberID := m.ID
		sr, sw := schema.Pipe[*schema.Message](0)
		go func() {
			defer innerSR.Close()
			defer sw.Close()
			if sw.Send(first, nil) {
				return
			}
			for {
				chunk, err := innerSR.Recv()
				if errors.Is(err, io.EOF) {
					p.health.Pass(memberID)
					return
				}
				if err != nil {
					sw.Send(nil, err)
					return
				}
				if sw.Send(chunk, nil) {
					return
				}
			}
		}()
		return sr, nil
	}
	if lastErr == nil {
		lastErr = ErrExhausted
	}
	log.Printf("[llmpool] 轮询链已耗尽(%d 个配置全部失败)，最后错误：%s", len(order), trimErr(lastErr))
	return nil, fmt.Errorf("%w：%v", ErrExhausted, lastErr)
}

// Generate implements model.ToolCallingChatModel with failover for atomic calls.
func (p *Pool) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	order := p.order(input, opts)
	var lastErr error
	for i, m := range order {
		msg, err := m.Prov.Generate(ctx, input, opts...)
		if err == nil {
			p.health.Pass(m.ID)
			return msg, nil
		}
		if !shouldFailover(ctx, err) {
			p.health.Pass(m.ID)
			return nil, err
		}
		lastErr = err
		p.tripMember(m, i, order, err)
	}
	if lastErr == nil {
		lastErr = ErrExhausted
	}
	log.Printf("[llmpool] 轮询链已耗尽(%d 个配置全部失败)，最后错误：%s", len(order), trimErr(lastErr))
	return nil, fmt.Errorf("%w：%v", ErrExhausted, lastErr)
}

func (p *Pool) tripMember(m *Member, idx int, order []*Member, err error) {
	hard := isHardFailure(err)
	if p.health.Trip(m.ID, trimErr(err), hard) {
		log.Printf("[llmpool] 配置 %q(%s) 已熔断：%s", m.Name, m.Model, trimErr(err))
	}
	if idx+1 < len(order) {
		n := order[idx+1]
		log.Printf("[llmpool] LLM 故障转移：%q(%s) → %q(%s)，原因：%s",
			m.Name, m.Model, n.Name, n.Model, trimErr(err))
	}
}

// order picks the members to try, in order: skip those in a cooling-off window
// and those whose context window can't hold this request, then rotate within each
// equal-priority group so same-priority profiles share the load.
func (p *Pool) order(input []*schema.Message, opts []model.Option) []*Member {
	common := model.GetCommonOptions(&model.Options{Tools: p.tools}, opts...)
	tools := common.Tools
	if len(tools) == 0 {
		tools = p.tools
	}
	est := estimateTokens(input, tools)
	var open []*Member
	for _, m := range p.members {
		if p.health.IsOpen(m.ID) {
			continue
		}
		if m.WindowTokens > 0 && est > m.WindowTokens {
			continue // would 400 on length — not a useful failover target
		}
		open = append(open, m)
	}
	if len(open) == 0 {
		return p.members[:1] // last resort: probe the head rather than stall
	}
	return rotateGroups(open, p.rr.Add(1)-1)
}

// rotateGroups rotates each run of equal-ranked members by n, so profiles sharing
// a priority take turns going first (free load-spreading across duplicate keys).
// The chain head has its own Rank and always stays at the front.
func rotateGroups(in []*Member, n uint64) []*Member {
	out := make([]*Member, 0, len(in))
	for i := 0; i < len(in); {
		j := i + 1
		for j < len(in) && in[j].Rank == in[i].Rank {
			j++
		}
		g := in[i:j]
		if len(g) > 1 {
			off := int(n % uint64(len(g)))
			for k := range g {
				out = append(out, g[(k+off)%len(g)])
			}
		} else {
			out = append(out, g...)
		}
		i = j
	}
	return out
}

// statusRe pulls the HTTP status out of error text formatted as "...status <code>...".
var statusRe = regexp.MustCompile(`status (\d{3})`)

// statusOf returns the HTTP status carried by err, or 0 if it isn't one.
func statusOf(err error) int {
	m := statusRe.FindStringSubmatch(err.Error())
	if m == nil {
		return 0
	}
	code, _ := strconv.Atoi(m[1])
	return code
}

// shouldFailover reports whether err justifies trying the next profile.
func shouldFailover(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch code := statusOf(err); {
	case code == 0:
		return true // no status → transport-level failure (reset / DNS / timeout)
	case code == 400:
		return false // bad or over-long request: identical everywhere
	case code == 401, code == 402, code == 403, code == 404, code == 408, code == 429:
		return true
	case code >= 500:
		return true
	}
	return false
}

// isHardFailure reports whether the failure is deterministic rather than transient.
func isHardFailure(err error) bool {
	switch statusOf(err) {
	case 401, 402, 403, 404:
		return true
	}
	return false
}

// trimErr shortens an error for logs/UI — provider bodies can be long.
func trimErr(err error) string {
	s := strings.TrimSpace(strings.ReplaceAll(err.Error(), "\n", " "))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// estimateTokens roughly sizes a request (~3.5 chars/token) so members whose
// context window clearly can't hold it are skipped.
func estimateTokens(input []*schema.Message, tools []*schema.ToolInfo) int {
	n := 0
	for _, m := range input {
		if m == nil {
			continue
		}
		n += len(m.Content) + len(m.ReasoningContent) + len(m.ToolName)
		for _, tc := range m.ToolCalls {
			n += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
	}
	for _, t := range tools {
		if t == nil {
			continue
		}
		n += len(t.Name) + len(t.Desc)
		if t.ParamsOneOf != nil {
			if js, err := t.ParamsOneOf.ToJSONSchema(); err == nil && js != nil {
				if b, mErr := json.Marshal(js); mErr == nil {
					n += len(b)
				}
			}
		}
	}
	return n * 2 / 7 // ≈ len/3.5
}

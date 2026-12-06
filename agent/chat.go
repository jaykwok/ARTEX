package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/einoruntime/checkpoint"
	"github.com/Autumn-27/artex/internal/einoruntime/runner"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
)

// ChatAgent is the generic, task-independent conversational runner behind the chat
// page. Any agent (built-in OR custom, by key) can be chatted with, multi-turn
// history persisted in SQLite eino_sessions.
type ChatAgent struct {
	prov           model.ToolCallingChatModel
	model          string
	workDir        string
	sessions       *checkpoint.SessionStore
	cpStore        adk.CheckPointStore
	window         int
	proxyAddr      string
	proxyCACert    string
	webSearch      WebSearchOpts
	guard          *guard.Guard
	nonStreamingFn func() bool
	maxTokensFn    func() int
}

func NewChatAgent(prov model.ToolCallingChatModel, modelName, workDir string, sessions *checkpoint.SessionStore, window int) *ChatAgent {
	return &ChatAgent{prov: prov, model: modelName, workDir: workDir, sessions: sessions, window: window}
}

func (c *ChatAgent) SetCheckPointStore(s adk.CheckPointStore) { c.cpStore = s }
func (c *ChatAgent) SetNonStreaming(fn func() bool)           { c.nonStreamingFn = fn }
func (c *ChatAgent) nonStreaming() bool                       { return c.nonStreamingFn != nil && c.nonStreamingFn() }
func (c *ChatAgent) SetMaxTokens(fn func() int)               { c.maxTokensFn = fn }
func (c *ChatAgent) SetProxy(addr, caCert string)             { c.proxyAddr, c.proxyCACert = addr, caCert }
func (c *ChatAgent) SetWebSearch(o WebSearchOpts)             { c.webSearch = o }
func (c *ChatAgent) SetGuard(g *guard.Guard)                  { c.guard = g }

func (c *ChatAgent) maxTokens() int {
	if c.maxTokensFn == nil {
		return 0
	}
	return c.maxTokensFn()
}

func chatWorkDirSpec(workDir string) string {
	return "\n\n**文件输出规约**：需要写文件时，一律写到工作目录 " + workDir + "（这是默认 CWD，相对路径即落在这里，也可用该绝对路径）——不要写 /tmp 或其他绝对路径。"
}

func chatSystem(agentKey, dataDir, workDir string) string {
	return renderSystem(agentKey, DefaultAssistantPrompt, chatVars{DataDir: dataDir, Now: nowStr()}) + chatWorkDirSpec(workDir)
}

type chatVars struct{ DataDir, Now string }

func convOwner(sessionID string) db.EinoOwner {
	if strings.HasPrefix(sessionID, "conv-") {
		if id, err := strconv.ParseInt(strings.TrimPrefix(sessionID, "conv-"), 10, 64); err == nil && id > 0 {
			return db.EinoOwner{ConversationID: id}
		}
	}
	return db.EinoOwner{}
}

// Chat runs ONE turn of a conversation with the agent identified by agentKey,
// resuming prior history keyed by sessionID.
func (c *ChatAgent) Chat(ctx context.Context, agentKey, sessionID, message string, maxTurns int, maxDuration time.Duration, webSearch bool, emit func(db.Activity)) (string, error) {
	return c.run(ctx, agentKey, sessionID, message, maxTurns, maxDuration, webSearch, "", nil, emit)
}

// Resume continues an approval-interrupted chat turn from its persisted Eino checkpoint.
func (c *ChatAgent) Resume(ctx context.Context, agentKey, sessionID, checkpointID string, resumeParams *adk.ResumeParams, maxTurns int, maxDuration time.Duration, webSearch bool, emit func(db.Activity)) (string, error) {
	return c.run(ctx, agentKey, sessionID, "", maxTurns, maxDuration, webSearch, checkpointID, resumeParams, emit)
}

func (c *ChatAgent) run(ctx context.Context, agentKey, sessionID, message string, maxTurns int, maxDuration time.Duration, webSearch bool, checkpointID string, resumeParams *adk.ResumeParams, emit func(db.Activity)) (string, error) {
	ws := c.webSearch
	if !webSearch {
		ws.Enabled = false
	}

	sessionWorkDir := filepath.Join(c.workDir, "sessions", sessionID)
	_ = os.MkdirAll(sessionWorkDir, 0o755)
	ctx = intercept.WithReviewWorkingDirectory(ctx, sessionWorkDir)

	outDir := filepath.Join(sessionWorkDir, "cmd-output")
	base, rc, closeBuiltin := buildBuiltinTools(ctx, sessionWorkDir, outDir, c.proxyAddr, c.proxyCACert, ws)
	defer closeBuiltin()

	ctx = WithRunInfo(ctx, RunInfo{SessionID: sessionID})
	tools, def, cleanup := AugmentTools(ctx, agentKey, base)
	defer cleanup()

	system, boundary := deferredSystem(chatSystem(agentKey, c.workDir, sessionWorkDir), def)
	owner := convOwner(sessionID)
	cpID := checkpointID
	if cpID == "" {
		cpID = "chat:" + sessionID
	}

	opts := runner.Options{
		Name:            agentKey,
		Description:     "Conversational agent",
		Model:           c.prov,
		SystemPrompt:    system,
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.DeferredTools,
		SkillCatalog:    def.SkillCatalog,
		SkillGatedTools: def.SkillGatedTools,
		ServerTools:     def.ServerTools,
		OnSkillInvoke:   def.OnSkillInvoke,
		OnSkillAttempt:  def.OnSkillAttempt,
		Compaction:      compactionConfig(c.window, c.prov),
		Settlement:      wrapupSettlement(agentKey, nil, maxTurns, maxDuration),
		CheckPointStore: c.cpStore,
		CheckPointID:    cpID,
		CheckPointMeta: &checkpoint.Meta{
			Owner:      owner,
			RunnerKind: "chat",
			RunnerRef:  agentKey + ":" + sessionID,
		},
		SessionStore: c.sessions,
		SessionID:    sessionID,
		SessionOwner: owner,
		RunContext:   &rc,
		NonStreaming: c.nonStreaming(),
		MaxTokens:    c.maxTokens(),
		ResumeParams: resumeParams,
	}
	if c.guard != nil {
		opts.Guard = c.guard
	}
	ctx = attachSideCapture(ctx, &opts)
	text, _, err := captureRun(ctx, opts, message, func(r db.Activity) {
		if emit != nil {
			r.Worker = agentKey
			emit(r)
		}
	})
	return text, err
}

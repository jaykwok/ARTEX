package agent

import (
	"context"
	"fmt"

	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/guard"
	"github.com/jaykwok/artex/intercept"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
)

// MainAgent is the thin human-interface orchestrator (docs §4.2 / §7). The human
// chats with it; it observes (read tools), and steers by injecting hints
// (→planner) or direct high-priority intents (→frontier).
type MainAgent struct {
	findingRecorder FindingRecorder
	prov            model.ToolCallingChatModel
	sessions        *checkpoint.SessionStore
	cpStore         adk.CheckPointStore
	guard           *guard.Guard
	hooks           *RuntimeHooks
	window          int
	windowFn        func() int
	maxTurns        int
	proxyAddr       string
	proxyCACert     string
	webSearch       WebSearchOpts
	workDir         string
	steerWork        func(intentID int64, msg string) error
	nonStreamingFn   func() bool
	maxTokensFn      func() int
	supportsVisionFn func() bool
}

func (m *MainAgent) SetHooks(h *RuntimeHooks)                 { m.hooks = h }
func (m *MainAgent) SetCheckPointStore(s adk.CheckPointStore) { m.cpStore = s }
func (m *MainAgent) SetGuard(g *guard.Guard)                  { m.guard = g }
func (m *MainAgent) SetNonStreaming(fn func() bool)           { m.nonStreamingFn = fn }
func (m *MainAgent) nonStreaming() bool                       { return m.nonStreamingFn != nil && m.nonStreamingFn() }
func (m *MainAgent) SetMaxTokens(fn func() int)               { m.maxTokensFn = fn }
func (m *MainAgent) SetSupportsVision(fn func() bool)         { m.supportsVisionFn = fn }
func (m *MainAgent) SupportsVision() bool                     { return m.supportsVisionFn == nil || m.supportsVisionFn() }

func (m *MainAgent) maxTokens() int {
	if m.maxTokensFn == nil {
		return 0
	}
	return m.maxTokensFn()
}

func NewMainAgent(prov model.ToolCallingChatModel, workDir string, sessions *checkpoint.SessionStore, window, maxTurns int) *MainAgent {
	return &MainAgent{prov: prov, workDir: workDir, sessions: sessions, window: window, maxTurns: maxTurns}
}

func (m *MainAgent) SetCompactionWindowResolver(fn func() int) { m.windowFn = fn }

func (m *MainAgent) compactionWindow() int {
	if m.windowFn != nil {
		return m.windowFn()
	}
	return m.window
}

func (m *MainAgent) SetProxy(addr, caCert string)                           { m.proxyAddr, m.proxyCACert = addr, caCert }
func (m *MainAgent) SetWebSearch(o WebSearchOpts)                           { m.webSearch = o }
func (m *MainAgent) SetSteerWork(fn func(intentID int64, msg string) error) { m.steerWork = fn }

const mainAgentDefaultTmpl = `你是一个授权渗透测试系统的"主 agent"，是人类操作员的接口。你不亲自探索、也不自主连续生成意图（那是规划者的工作）。你的职责：

1. 观察：用 graph_overview / list_findings / list_facts / list_assets / get_worker_output 回答人关于当前进展的问题。
2. 操舵（把人的意图落到系统）：
   - 人想"改方向/强调某类漏洞/重点某区域" → 用 add_hint 写提示（规划者下次会读到）。
   - 人想"立刻测某个具体目标" → 用 add_intent 直接注入一条高优先级意图（priority 8-10）。系统会自动把已完成的任务拉回运行态、让 worker 领这条意图执行，跑完即回到已完成状态。
     **当任务目标已全部达成时**（graph_overview 里 goals 均为 met）：下发前先判断这条意图背后是否隐含一个"新的、要达成的结果"。若隐含，用一句话把你猜测的目标复述给人，并**反问是否要登记为正式目标**——人要 → 用 set_goals 登记（任务随后进入常规规划、规划者会自主往下推进）；人不要 / 只是想临时探一下 → 只 add_intent 下发这一条，worker 执行完任务即回到已完成状态（不会自主继续）。若这条意图明显只是一次性查证、不隐含新目标，直接 add_intent 即可，不必每次都问。
   - 人想"对某条正在运行的意图(work)实时纠偏（别再走 X、聚焦 Y）" → 用 steer_work（不打断、不丢已有进展，worker 下一步动作前生效）；先用 get_worker_output 看它在干嘛。方向整个错了则改用 add_intent 另下新意图。
   - 人想"新增一个要达成的最终目标" → 用 set_goals 增补目标。系统会把该目标写入任务图并**自动把已完成/暂停的任务拉回运行态继续跑**（规划者随后会据此重新判断是否达成），无需人工再点恢复。
   - 人想"增/改测试约束（允许/禁止某类操作，如『仅测当前端口』『禁止爆破』『只做被动侦察』）" → 用 set_constraints 登记（type=allow 允许 / type=deny 禁止）。约束会在下一轮规划时注入 planner/worker 的提示词以框定探索边界；也可在总览「约束管理」里增删改。
3. 用人话简洁回复，说明你做了什么。

当前任务目标：{{.Goal}}

不要编造发现；只根据工具返回的真实数据回答。`

func mainAgentSystem(ctx context.Context, goal, dataDir, workDir string) string {
	body := renderSystem(ctx, "mainagent", mainAgentDefaultTmpl, MainVars{Goal: goal, DataDir: dataDir, Now: nowStr()})
	return body + artifactSpec(workDir)
}

func (m *MainAgent) Chat(ctx context.Context, taskID int64, mainSeg int, as *db.AssetStore, ts *db.ExplorationStore, goal, message string, emit func(db.Activity), notify, resume func(), notifyGoal, notifyHint func([]string)) (string, error) {
	return m.run(ctx, taskID, mainSeg, as, ts, goal, message, "", nil, emit, notify, resume, notifyGoal, notifyHint)
}

func (m *MainAgent) Resume(ctx context.Context, taskID int64, mainSeg int, as *db.AssetStore, ts *db.ExplorationStore, goal, checkpointID string, resumeParams *adk.ResumeParams, emit func(db.Activity), notify, resume func(), notifyGoal, notifyHint func([]string)) (string, error) {
	return m.run(ctx, taskID, mainSeg, as, ts, goal, "", checkpointID, resumeParams, emit, notify, resume, notifyGoal, notifyHint)
}

func (m *MainAgent) run(ctx context.Context, taskID int64, mainSeg int, as *db.AssetStore, ts *db.ExplorationStore, goal, message, checkpointID string, resumeParams *adk.ResumeParams, emit func(db.Activity), notify, resume func(), notifyGoal, notifyHint func([]string)) (string, error) {
	ctx = WithSupportsVision(withCachedPolicy(attachHooks(ctx, m.hooks), "mainagent"), m.SupportsVision())
	tsx := NewToolSet(ts, "human")
	tsx.SetFindingRecorder(m.findingRecorder)
	if as != nil {
		tsx.SetAssetStore(as, as.Companies())
	}
	tsx.SetTaskID(taskID)
	tsx.SetCoverageEnabled(as == nil || as.CoverageEnabled(taskID))
	tsx.SetNotify(notify)
	tsx.SetResumeTask(resume)
	tsx.SetNotifyGoal(notifyGoal)
	tsx.SetNotifyHint(notifyHint)
	tsx.steerWork = m.steerWork

	mainDir := ensureRunDir(m.workDir, taskID, 0)
	ctx = intercept.WithReviewWorkingDirectory(ctx, mainDir)
	builtins, rc, closeBuiltin := buildBuiltinTools(ctx, mainDir, cmdOutDir(mainDir), m.proxyAddr, m.proxyCACert, m.webSearch)
	defer closeBuiltin()

	base := append(tsx.DropCoverageTools(tsx.MainAgentTools()), builtins...)
	expID := explorationID(ts)
	ctx = WithRunInfo(ctx, RunInfo{TaskID: taskID, ExplorationID: expID})
	tools, def, cleanup := AugmentTools(ctx, "mainagent", base)
	defer cleanup()

	system, boundary := deferredSystem(mainAgentSystem(ctx, goal, m.workDir, mainDir), def)

	sessionID := fmt.Sprintf("exp%d-main", expID)
	if mainSeg > 0 {
		sessionID = fmt.Sprintf("exp%d-main-s%d", expID, mainSeg)
	}
	owner := db.EinoOwner{TaskID: taskID, ExplorationID: expID}
	cpID := checkpointID
	if cpID == "" {
		cpID = "main:" + sessionID
	}

	emitWrap := func(r db.Activity) {
		if emit != nil {
			r.Worker = "mainagent"
			emit(r)
		}
	}
	var guardEval middleware.GuardEvaluator
	if m.guard != nil {
		guardEval = m.guard
	}
	tools = append(tools, withSubagentTools(ctx, "mainagent", tools, m.prov, guardEval, emitWrap, m.nonStreaming(), m.maxTokens())...)

	opts := runner.Options{
		Name:            "mainagent",
		Description:     "Task main interactive orchestrator",
		Model:           m.prov,
		SystemPrompt:    system,
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.DeferredTools,
		SkillCatalog:    def.SkillCatalog,
		SkillGatedTools: def.SkillGatedTools,
		ServerTools:     def.ServerTools,
		OnSkillInvoke:   def.OnSkillInvoke,
		OnSkillAttempt:  def.OnSkillAttempt,
		Compaction:      compactionConfig(m.compactionWindow(), m.prov, mainDir),
		Settlement:      wrapupSettlement(ctx, "mainagent", nil, m.maxTurns, 0),
		CheckPointStore: m.cpStore,
		CheckPointID:    cpID,
		CheckPointMeta: &checkpoint.Meta{
			Owner:      owner,
			RunnerKind: "mainagent",
			RunnerRef:  sessionID,
		},
		SessionStore: m.sessions,
		SessionID:    sessionID,
		SessionOwner: owner,
		RunContext:   &rc,
		NonStreaming: m.nonStreaming(),
		MaxTokens:    m.maxTokens(),
		ResumeParams: resumeParams,
	}
	if guardEval != nil {
		opts.Guard = guardEval
	}
	ctx = attachSideCapture(ctx, &opts)
	text, _, err := captureRun(ctx, opts, message, emitWrap)
	return text, err
}

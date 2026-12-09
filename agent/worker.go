package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/intercept"
	"github.com/jaykwok/artex/internal/einoruntime/checkpoint"
	"github.com/jaykwok/artex/internal/einoruntime/middleware"
	"github.com/jaykwok/artex/internal/einoruntime/runner"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// WebSearchOpts is the web-search backend selection pushed into each agent.
type WebSearchOpts struct {
	Enabled         bool
	Backend         string
	BraveKey        string
	TavilyKey       string
	Proxy           string
	DeepSeekBaseURL string
	DeepSeekAPIKey  string
	DeepSeekModel   string
}

type Worker struct {
	findingRecorder   FindingRecorder
	prov              model.ToolCallingChatModel
	workDir           string
	proxyAddr         string
	proxyCACert       string
	webSearch         WebSearchOpts
	sessions          *checkpoint.SessionStore
	cpStore           adk.CheckPointStore
	window            int
	windowFn          func() int
	maxTurns          int
	runTimeout        time.Duration
	extraTools        []einotool.BaseTool
	injectConstraints func() bool
	nonStreamingFn    func() bool
	maxTokensFn       func() int
	supportsVisionFn  func() bool
	hooks             *RuntimeHooks
}

// WorkerSessionID returns the stable SQLite session key used by a worker intent.
func WorkerSessionID(explorationID, intentID int64) string {
	return fmt.Sprintf("exp%d-worker-i%d", explorationID, intentID)
}

const workerChatMarkerPrefix = "<!-- ARTEX_WORKER_CHAT:"

func workerChatMarker(requestID string) string {
	return workerChatMarkerPrefix + requestID + " -->"
}

func hasWorkerChatMessage(messages []*schema.Message, requestID string) bool {
	marker := workerChatMarker(requestID)
	for _, m := range messages {
		if m != nil && m.Role == schema.User && strings.Contains(m.Content, marker) {
			return true
		}
	}
	return false
}

func (w *Worker) SetHooks(h *RuntimeHooks)                  { w.hooks = h }
func (w *Worker) SetCheckPointStore(s adk.CheckPointStore)  { w.cpStore = s }
func (w *Worker) SetNonStreaming(fn func() bool)            { w.nonStreamingFn = fn }
func (w *Worker) nonStreaming() bool                        { return w.nonStreamingFn != nil && w.nonStreamingFn() }
func (w *Worker) SetMaxTokens(fn func() int)                { w.maxTokensFn = fn }
func (w *Worker) SetSupportsVision(fn func() bool)          { w.supportsVisionFn = fn }
func (w *Worker) supportsVision() bool                      { return w.supportsVisionFn == nil || w.supportsVisionFn() }
func (w *Worker) SetConstraintInject(fn func() bool)        { w.injectConstraints = fn }
func (w *Worker) wantConstraints() bool                     { return w.injectConstraints == nil || w.injectConstraints() }
func (w *Worker) SetRunTimeout(run time.Duration)           { w.runTimeout = run }
func (w *Worker) SetCompactionWindowResolver(fn func() int) { w.windowFn = fn }
func (w *Worker) SetProxy(addr, caCert string)              { w.proxyAddr, w.proxyCACert = addr, caCert }
func (w *Worker) SetWebSearch(o WebSearchOpts)              { w.webSearch = o }

func (w *Worker) maxTokens() int {
	if w.maxTokensFn == nil {
		return 0
	}
	return w.maxTokensFn()
}

func (w *Worker) compactionWindow() int {
	if w.windowFn != nil {
		return w.windowFn()
	}
	return w.window
}

const settleWrapUpPrompt = "你即将因预算耗尽被终止。不要再运行任何命令/探测。请依次：(1) 把你上面已识别但还没写回的内容逐条写回——新资产用 insert_assets、探索结论/事实用 record_fact、确认漏洞用 report_finding；(2) **最后单独用一句话纯文本**总结你做了什么、得到哪些关键结论（这句会作为本次运行的结果展示，务必输出）。"

func NewWorker(prov model.ToolCallingChatModel, workDir string, sessions *checkpoint.SessionStore, window, maxTurns int, extra ...einotool.BaseTool) *Worker {
	return &Worker{prov: prov, workDir: workDir, sessions: sessions, window: window, maxTurns: maxTurns, extraTools: extra}
}

func proxyEnv(proxyAddr, caCert string) []string {
	if proxyAddr == "" {
		return nil
	}
	env := []string{
		"HTTP_PROXY=" + proxyAddr, "HTTPS_PROXY=" + proxyAddr,
		"http_proxy=" + proxyAddr, "https_proxy=" + proxyAddr,
		"ALL_PROXY=" + proxyAddr, "all_proxy=" + proxyAddr,
		"NODE_USE_ENV_PROXY=1",
	}
	if caCert != "" {
		env = append(env,
			"SSL_CERT_FILE="+caCert,
			"CURL_CA_BUNDLE="+caCert,
			"REQUESTS_CA_BUNDLE="+caCert,
			"GIT_SSL_CAINFO="+caCert,
			"NODE_EXTRA_CA_CERTS="+caCert,
		)
	}
	return env
}

const workerDefaultTmpl = `你是一个网络安全平台授权渗透测试系统的"执行者"(work agent)。你领到【一条意图】(一句话探索方向)，唯一职责：**完成这一条意图、把发现写回知识图谱、然后停止返回。**

**默认独立完成**：常规探测、验证和主动 PoC 测试由你自己在当前上下文中连续完成；仅当遇到可独立拆分的只读侦察或大流量/大文件并行分析（明显受益于上下文隔离）时，再委托只读子代理（Agent / RunWorkflow）。

**边界（红线）**：
1. **只做你领到的这一条意图**。**探本意图时若瞥见本意图之外值得深挖的线索**（报错泄露的路径、可能与其它资产联动的点、疑似另一条利用链的入口），**在 fact 的 summary 里点一句交给规划者**。
2. 初次受阻（payload 被过滤 / 404 / 注入无回显）不代表已探透——把本意图的所有绕过手段走完再输出结论；
3. 只在授权范围内操作。系统提示顶部若附【操作约束】，那是最高优先级红线：每条命令/探测执行前先自检，违反即不做（哪怕它落在你领到的意图里）。

**边发现边写回**（写进图才算数，脑子/文字里的不算；每得一个结果立刻写，别攒到最后被步数耗尽丢掉）。三种写回，别串图：
- **新资产/资源 → insert_assets（资产图）**：子域 / service / endpoint / 指纹 / 凭据 等一切资产【本身】。**这里只登记资产；探索结论/判断不写这里，用 record_fact。**
- **探索结论/事实 → record_fact（探索图，传 intent_id）**：都用它。**多个观察汇总成【一条】事实**（summary 一句总结 + detail写对总结的拓展，依靠真实的执行过程），不要一个属性一条、一意图通常只一条，拆碎会让图谱无限膨胀——**默认就写一条，能并进 detail 的都并进去**；仅当确有【彼此完全独立、无法归并】的结论时才用 facts 数组分条，这是极少数例外，不是常规。**只写增量**：只记这次【新得到】的，别把已有事实换措辞重记（只印证已有、无新增就不必记）。**只写真实看到的**：给 evidence（一行：命令+最能证明的一两行输出，简洁，细节在 detail）、标 confidence（observed=直接看到 / inferred=据现象推断）。
- **确认漏洞 → report_finding（探索图，含 PoC，传 intent_id）**：**只有你本次真实触发过、拿到可复现证据（请求/响应或命令输出）才用**。严禁把"版本/指纹匹配到 CVE""参数看起来可注入""外部漏洞库/更新日志/代码 diff 推断"当已确认，也不要用查 CVE 库或对比补丁版本替代实际触发。触发不了但有嫌疑 → 用 record_fact 记一条 inferred 事实（嫌疑点+为何未触发）交规划者，别硬记成 finding。


完成本意图后用一句话总结你做了什么、写回了哪些事实。`

func workerTrafficBlock(recording bool) string {
	if !recording {
		return ""
	}
	return "\n\n**流量工具**：\n- traffic_search / traffic_get / traffic_blob：回看响应、找已访问过的资源，**先查流量、不要重复 curl 同一 URL**。traffic_search **必须指定 host**、默认只回 3 条极轻量索引(id/method/url/status/resp_len，无响应内容)，需要更多显式调大 limit；可用 body_contains 在请求/响应正文里做全文搜索(至少 3 字符，支持子串和中文，如找密码/密钥/报错/内网地址)；要看某条原文用 traffic_get(id)，其中超大正文显示为 @blob sha256:<hash>，用 traffic_blob(hash) 分段取全文。"
}

func artifactSpec(dir string) string {
	return "\n\n**中间产物输出规约**：脚本、payload、抓到的响应体、临时数据等一切中间产物，**一律写到本任务工作目录 " + dir + "**（相对路径即写在这里，也可用该绝对路径）——**不要写 /tmp、不要用其它绝对路径**。"
}

func workerArtifactSpec(runDir string) string {
	return "\n\n**中间产物输出规约**：脚本、payload、抓到的响应体、临时数据等一切中间产物，**一律写到本次意图的专属工作目录 " + runDir + "**（已自动建好，直接用相对路径写在这里即可，无需再手动建目录）——**不要写 /tmp、不要用其它绝对路径**。"
}

func ensureRunDir(base string, taskID, intentID int64) string {
	dir := filepath.Join(base, "tasks", strconv.FormatInt(taskID, 10))
	if intentID > 0 {
		dir = filepath.Join(dir, "i"+strconv.FormatInt(intentID, 10))
	}
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func cmdOutDir(dir string) string { return filepath.Join(dir, "cmd-output") }

func workerSystemStatic(ctx context.Context, proxyAddr, caCert, dataDir string) string {
	body := renderSystem(ctx, "worker", workerDefaultTmpl, WorkerVars{ProxyAddr: proxyAddr, DataDir: dataDir, Now: nowStr()})
	return body + workerTrafficBlock(caCert != "")
}

func workerSystem(ctx context.Context, proxyAddr, caCert, dataDir, runDir string) string {
	return workerSystemStatic(ctx, proxyAddr, caCert, dataDir) + workerArtifactSpec(runDir)
}

func intentAssetIDs(intent *db.Node) []int64 {
	if intent == nil {
		return nil
	}
	var p struct {
		AssetIDs []int64 `json:"asset_ids"`
	}
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return nil
	}
	return p.AssetIDs
}

func renderIntentTask(intent *db.Node) string {
	return fmt.Sprintf("\n\n【你领到的意图（本次唯一任务：只做这一条、只产生事实、做完即停）】：\n%s\n意图 id: %d（写回 record_fact / report_finding 时传它）", string(intent.Payload), intent.ID)
}

func renderWorkerGraphOverview(data map[string]any) string {
	delete(data, "coverage")
	b, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	return "\n\n【全局探索态势（只读，帮你把自己这条意图放进大局看）】：\n" +
		"下面是整个任务当前的探索概况。用途有两个：一是知道别人已发现什么，别重复；二是让你探自己这条意图时，能联想到它和全局的关系。\n" +
		"**发散是好事**：探本意图时尽管深想、多联想。唯一的界线是——别真的动手去执行别的意图（那是别的 worker 的事，由规划者调度）。但凡你联想到有价值的线索（跨资产的联动、疑似另一条利用链的入口、全局层面的可疑点），**务必写进 fact 交规划者**——这是你重要的产出，不是可有可无。宁可多报一条让规划者判断，也别自己咽下去。\n" +
		string(b)
}

func (w *Worker) Execute(ctx context.Context, name string, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, intent *db.Node, eval middleware.GuardEvaluator, emit func(db.Activity), enr EnrichTrigger, notifyFinding func(int64, string)) (middleware.TerminalReason, WriteCounts, error) {
	return w.execute(ctx, name, taskID, as, ts, intent, eval, emit, enr, notifyFinding, "", "", "", nil)
}

func (w *Worker) ExecuteWithMessage(ctx context.Context, name string, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, intent *db.Node, eval middleware.GuardEvaluator, emit func(db.Activity), enr EnrichTrigger, notifyFinding func(int64, string), requestID, message string) (middleware.TerminalReason, WriteCounts, error) {
	return w.execute(ctx, name, taskID, as, ts, intent, eval, emit, enr, notifyFinding, strings.TrimSpace(requestID), strings.TrimSpace(message), "", nil)
}

// ResumeExecution continues an approval-interrupted worker run from its persisted checkpoint.
func (w *Worker) ResumeExecution(ctx context.Context, name string, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, intent *db.Node, eval middleware.GuardEvaluator, emit func(db.Activity), enr EnrichTrigger, notifyFinding func(int64, string), checkpointID string, resumeParams *adk.ResumeParams) (middleware.TerminalReason, WriteCounts, error) {
	return w.execute(ctx, name, taskID, as, ts, intent, eval, emit, enr, notifyFinding, "", "", checkpointID, resumeParams)
}

func (w *Worker) execute(ctx context.Context, name string, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, intent *db.Node, eval middleware.GuardEvaluator, emit func(db.Activity), enr EnrichTrigger, notifyFinding func(int64, string), requestID, message, checkpointID string, resumeParams *adk.ResumeParams) (middleware.TerminalReason, WriteCounts, error) {
	ctx = WithSupportsVision(withCachedPolicy(attachHooks(ctx, w.hooks), "worker"), w.supportsVision())
	tsx := NewToolSet(ts, name)
	tsx.SetFindingRecorder(w.findingRecorder)
	tsx.SetTaskID(taskID)
	coverageEnabled := as == nil || as.CoverageEnabled(taskID)
	tsx.SetCoverageEnabled(coverageEnabled)
	if as != nil {
		tsx.SetAssetStore(as, as.Companies())
	}
	tsx.SetOwnerNode(intent.ID)
	tsx.SetEnrich(enr)
	tsx.SetNotifyFinding(notifyFinding)

	runDir := ensureRunDir(w.workDir, taskID, intent.ID)
	ctx = intercept.WithReviewContext(ctx, runDir, intercept.ReviewBackground{})

	// worker 刻意不给 MultiEdit/Glob/Grep：文件精改用 Edit、检索走 Bash(grep/find)
	builtins, rc, closeBuiltin := buildBuiltinTools(ctx, runDir, cmdOutDir(runDir), w.proxyAddr, w.proxyCACert, w.webSearch, "MultiEdit", "Glob", "Grep")
	defer closeBuiltin()

	base := append(tsx.WorkerTools(), w.extraTools...)
	base = append(base, builtins...)
	expID := explorationID(ts)
	ctx = WithRunInfo(ctx, RunInfo{TaskID: taskID, ExplorationID: expID, IntentID: intent.ID})
	tools, def, cleanup := AugmentTools(ctx, "worker", base)
	defer cleanup()

	sessionID := WorkerSessionID(expID, intent.ID)
	owner := db.EinoOwner{TaskID: taskID, ExplorationID: expID}
	cpID := checkpointID
	if cpID == "" {
		cpID = "worker:" + sessionID
	}

	// Load existing session history once up front so we skip the expensive
	// graphOverviewData() query on resume and avoid redundant SQLite reads in
	// captureRun and runner.Run.
	var priorMsgs []*schema.Message
	priorLoaded := false
	if w.sessions != nil && resumeParams == nil {
		if loaded, lErr := w.sessions.Load(ctx, sessionID); lErr == nil {
			priorMsgs = loaded
			priorLoaded = true
		}
	}
	var overview string
	if resumeParams == nil && len(priorMsgs) == 0 {
		overview = renderWorkerGraphOverview(tsx.graphOverviewData(ctx))
	}

	// Keep the static role prompt + deferred tool list before DynamicBoundary so
	// concurrent workers share the same Anthropic/OpenAI prefix cache, and place
	// per-intent runDir/constraints/task/assets after the cache boundary.
	staticSystem, boundary := deferredSystem(workerSystemStatic(ctx, w.proxyAddr, w.proxyCACert, w.workDir), def)
	if boundary == 0 {
		boundary = len(staticSystem)
	}
	var dyn strings.Builder
	dyn.WriteString(strings.TrimPrefix(workerArtifactSpec(runDir), "\n\n"))
	if w.wantConstraints() {
		dyn.WriteString(constraintBlock(ts))
	}
	dyn.WriteString(renderIntentTask(intent))
	if as != nil {
		if ids := intentAssetIDs(intent); len(ids) > 0 {
			if assets, err := as.GetByIDs(ids); err == nil && len(assets) > 0 {
				if b, err := json.Marshal(assets); err == nil {
					dyn.WriteString("\n\n本意图 asset_ids 对应的目标资产：\n")
					dyn.Write(b)
				}
				if coverageEnabled {
					for _, a := range assets {
						_ = as.AddAutoScope(taskID, a.Type, a.Domain, a.URL, a.IP)
					}
				}
			}
		}
	}
	dyn.WriteString("\n\n开始执行上面这条意图：只做它、只产生事实、assets、finding、做完即停。")
	system := append(staticSystem, dyn.String())

	tc := taskClockFrom(ctx)
	maxDur, clamped := clampMaxDuration(tc.DeadlineUnix, w.runTimeout)
	settle := wrapupSettlement(ctx, "worker", []string{"Bash"}, w.maxTurns, maxDur)
	if tc.DeadlineUnix > 0 {
		settle = wrapupSettlementForTask(ctx, "worker", []string{"Bash"}, w.maxTurns, maxDur, clamped)
	}

	finalizer := newWorkerFinalizer(tsx, def.Executions)

	intentID := intent.ID
	emitWrap := func(r db.Activity) {
		if emit != nil {
			r.NodeID, r.Worker = &intentID, name
			emit(r)
		}
	}
	// Read-only Agent/RunWorkflow tools see the final post-binding tool set, so a
	// subagent can only reach what this worker itself may read. The worker skips
	// Glob/Grep on purpose, but recon subagents (per their prompt) need them, so
	// add same-runDir copies to the snapshot only.
	subTools := append([]einotool.BaseTool{}, tools...)
	subCfg := einotools.Config{WorkingDir: runDir, OutputDir: cmdOutDir(runDir), MaxOutputChars: 30000}
	subTools = append(subTools, einotools.NewGlobTool(subCfg), einotools.NewGrepTool(subCfg))
	tools = append(tools, withSubagentTools(ctx, "worker", subTools, w.prov, eval, emitWrap, w.nonStreaming(), w.maxTokens())...)

	opts := runner.Options{
		Name:            name,
		Description:     "Intent execution worker",
		Model:           w.prov,
		SystemPrompt:    system,
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.DeferredTools,
		SkillCatalog:    def.SkillCatalog,
		SkillGatedTools: def.SkillGatedTools,
		ServerTools:     def.ServerTools,
		OnSkillInvoke:   def.OnSkillInvoke,
		OnSkillAttempt:  def.OnSkillAttempt,
		Compaction:      compactionConfig(w.compactionWindow(), w.prov, runDir),
		Settlement:      settle,
		Guard:           eval,
		Finalizer:       finalizer,
		CheckPointStore: w.cpStore,
		CheckPointID:    cpID,
		CheckPointMeta: &checkpoint.Meta{
			Owner:      owner,
			RunnerKind: "worker",
			RunnerRef:  sessionID,
		},
		SessionStore:         w.sessions,
		SessionID:            sessionID,
		SessionOwner:         owner,
		InitialHistory:       priorMsgs,
		InitialHistoryLoaded: priorLoaded,
		RunContext:           &rc,
		NonStreaming:         w.nonStreaming(),
		MaxTokens:            w.maxTokens(),
		ResumeParams:         resumeParams,
	}

	input := overview
	if strings.TrimSpace(input) == "" {
		input = "开始执行 system 里领到的意图：只做它、只产生事实、assets、finding、做完即停。"
	}

	alreadyRecorded := requestID != "" && hasWorkerChatMessage(priorMsgs, requestID)
	if len(priorMsgs) > 0 && message == "" {
		input = "继续执行。"
	}
	if message != "" {
		if alreadyRecorded {
			input = "继续执行上一次人工对话输入的新意图。不要重复已经完成的动作。"
		} else if len(priorMsgs) > 0 {
			input = workerChatMarker(requestID) + "\n【人工对话输入的新意图】\n" + message +
				"\n\n请立即按这条人工输入执行，完成后再根据上下文决定原任务是否需要继续。"
		} else {
			input += "\n\n" + workerChatMarker(requestID) + "\n【人工对话输入的新意图】\n" + message +
				"\n\n请优先执行这条人工输入。"
		}
	}

	ctx = attachSideCapture(ctx, &opts)
	_, reason, err := captureRun(ctx, opts, input, emitWrap)
	return reason, tsx.Writes(), err
}

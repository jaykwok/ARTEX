<div align="center">

# ARTEX

**AI 自主渗透测试系统**

Go 单体后端（CloudWeGo Eino ADK） · React 19 / Vite SPA · 内嵌 SQLite · StealthCDP

基于原版 ARTEX `v0.3.15`（`e6ec569`）的自维护分支

[核心能力](#核心能力) · [界面预览](#界面预览) · [快速开始](#快速开始) · [配置与部署](#配置与部署) · [更新升级](#更新升级) · [本地开发](#本地开发与测试) · [系统架构](#系统架构) · [许可与免责](#开源协议与免责声明)

</div>

> [!NOTE]
> **自维护版本说明**：本仓库 [`jaykwok/ARTEX`](https://github.com/jaykwok/ARTEX) 自 **`v1.0.1`** 起以独立版本号与标签持续维护（完整变更见 [CHANGELOG.md](CHANGELOG.md)）。当前版本内嵌纯 Go SQLite，按全新数据目录运行，不提供旧版 PostgreSQL 数据或配置的迁移兼容。
>
> <details>
> <summary>查看原始版本（v0.3.15 / <code>e6ec569</code>）溯源与恢复方式</summary>
>
> - **原始项目**：`Autumn-27/ARTEX`（原仓库已删除）；原始版本 **`v0.3.15`** 对应提交 `e6ec56999175509551a1e43a3ee3b053d0941bd9`（2026-10-07），哈希与本仓库 `e6ec569` 完全一致。
> - **检出源码**：`git clone https://github.com/jaykwok/ARTEX.git && cd ARTEX && git checkout e6ec569`
> - **直接下载源码包**：[e6ec569.zip](https://github.com/jaykwok/ARTEX/archive/e6ec569.zip) · [e6ec569.tar.gz](https://github.com/jaykwok/ARTEX/archive/e6ec569.tar.gz)
> - **预编译包**：[Releases](https://github.com/jaykwok/ARTEX/releases) 中保留了标题为 `v0.3.15` 的 `e6ec569` 预编译包。注意原始版本依赖 PostgreSQL，如需运行请使用独立配置与数据目录。
>
> </details>

---

## 核心能力

| 能力模块 | 说明 |
| --- | --- |
| **双图事件驱动探索** | 基于 **CloudWeGo Eino ADK** 构建 `goals` / `planner` / `worker` / `mainagent` / `retester` 多 Agent 协同；资产图（全局真值库）与探索图（任务推进血缘链）通过锚点互联，支持资产覆盖度统计与力导向覆盖图。 |
| **原生多模态直接读图** | 主模型默认开启直接读图（`supports_vision`），全面兼容 Anthropic、OpenAI Responses 与 OpenAI Chat Completions；本地截图（`Read`）、MCP 返回图片（自动落盘 `cmd-output/mcp-images/`）与对话上传附件均经统一压缩直达主模型，并自动裁剪历史原图与脱敏日志；纯文本模型可按需绑定独立「视觉兜底」。 |
| **StealthCDP 与 MCP `2026-07-28`** | 内置低痕迹浏览器工具链 **StealthCDP**（无 WebDriver、零 `Runtime.enable`、穿透开/闭 Shadow DOM 与 OOPIF、Set-of-Marks 标注截图直连多模态读图）；MCP 客户端支持 Streamable HTTP / stdio 自动协商 `2026-07-28` 并回退 `2025-*` / SSE `2024-11-05`。 |
| **实时流式、审批与追踪** | 全站同源 Cookie SSE 实时推送推理/正文分片与活动流；内置工具审批门（全局审批记录、任务拦截审批与对话审批卡片均支持展开详情）；支持全链路 Span 追踪（`GET /api/traces`）与 MITM 流量录制留痕。 |
| **手动漏洞复测（`retester`）** | 漏洞列表（平铺 / 按任务 / 资产视图）、漏洞详情与任务「复测」页签均支持一键发起独立复测会话，无需重启原扫描任务；结论为「已修复」时自动同步漏洞处置状态，原始证据与报告完整保留。 |
| **外部数据源与扩展生态** | 支持 **ScopeSentry** 按项目/任务一键同步资产并归并公司范围；支持声明式 YAML 工具配方（见 [tools/README.md](tools/README.md)）及 Chrome/Edge DevTools 请求导入扩展（见 [plugins/artex-browser-extension/README.md](plugins/artex-browser-extension/README.md)）。 |
| **开箱即用单二进制** | 前端（Vite + React 19）通过 `go:embed` 内嵌进单个无 CGO 二进制，内置纯 Go SQLite，零外部数据库依赖；桌面启动默认自动打开 Web UI，支持页面一键在线更新与自动回滚。 |

---

## 界面预览

| 仪表盘（总览 / Token 消耗 / 活动流） | 任务 · 执行过程（会话 / 工具调用） |
| :---: | :---: |
| ![仪表盘](screenshots/dashboard.png) | ![执行过程](screenshots/sessions.png) |

| 探索链路 | 资产覆盖图（力导向布局 · 已测高亮 · 节点折叠） |
| :---: | :---: |
| ![探索链路](screenshots/graph.png) | ![资产覆盖图](screenshots/assets_test.png) |

<details>
<summary>展开查看其余界面截图（9 张：任务 / 发现 / 资产 / 流量 / 对话 / Agent / LLM / 拦截 / 日志）</summary>

| 任务列表 | 发现 |
| :---: | :---: |
| ![任务](screenshots/tasks.png) | ![发现](screenshots/findings.png) |

| 资产 | 流量录制 |
| :---: | :---: |
| ![资产](screenshots/assets.png) | ![流量](screenshots/traffic.png) |

| 人在环路对话 | Agent 管理 |
| :---: | :---: |
| ![对话](screenshots/chat.png) | ![Agent](screenshots/agents.png) |

| LLM 配置 | 拦截审批 |
| :---: | :---: |
| ![LLM](screenshots/llm.png) | ![拦截](screenshots/intercept.png) |

| 后端日志 |
| :---: |
| ![日志](screenshots/logs.png) |

</details>

---

## 快速开始

> SQLite 已内嵌在程序中，**无需单独安装数据库服务**；启动后打开 **http://localhost:8787**，首次进入 `/setup` 设置管理员密码，并在「系统 → LLM 配置」填入 API Key（或通过环境变量提供）。

### 方式一：一键安装脚本（推荐）

```bash
git clone https://github.com/jaykwok/ARTEX.git
cd ARTEX
./install.sh
```

脚本会检测环境并引导选择运行方式：
- **① 全部 Docker**：自动生成 `.env` → 构建并启动 ARTEX 容器。
- **② 本地编译运行**：本地构建前端与内嵌单二进制 → 使用 `data/artex.sqlite` 直接启动。

### 方式二：Docker Compose

```bash
git clone https://github.com/jaykwok/ARTEX.git
cd ARTEX
cp .env.example .env          # 可选：填写 LLM API Key
docker compose up -d --build  # 构建并启动容器 → http://localhost:8787
```

容器镜像预装 Node.js 26、系统 Chromium（含 root 沙箱与 MITM 代理证书包装）、**StealthCDP** 以及常用网络/侦察工具（`ripgrep` / `curl` / `nmap` / `whois` 等）；`./data` 与 `./skills` 通过绑定挂载持久化。

### 方式三：下载预编译单二进制（Releases）

前往 [Releases](https://github.com/jaykwok/ARTEX/releases) 下载对应平台的 zip（内含 `artex`、`start.sh` / `start.bat`、`skills/`、`tools/`、`plugins/`、`config.example.json`）：

```bash
./start.sh                    # Windows 双击或运行 start.bat → http://localhost:8787
# 后台常驻：nohup ./start.sh >artex.log 2>&1 &
```

> [!TIP]
> 建议始终通过 `start.sh` / `start.bat` 启动而非直接执行 `./artex`：守护脚本负责优雅转发停止信号并在[页面一键更新](#页面一键更新推荐)后自动换装拉起新版本。

<details>
<summary>方式四 / 五：从源码编译单二进制 & 构建跨平台 Release 压缩包</summary>

**从源码编译单二进制**（需 Go ≥ 1.27.5、Node.js ≥ 26.15.0）：

```bash
cd web && npm ci && npm run build:static && cd ..
mkdir -p server/webui/dist && cp -R web/out/. server/webui/dist/
CGO_ENABLED=0 go build -tags embedui -o artex ./cmd/artex
./start.sh
```

**构建跨平台 Release 压缩包**（默认产出 Linux amd64/arm64、macOS amd64/arm64、Windows amd64 五平台 zip）：

```bash
./build.sh --release
# 自定义目标平台，或在确认环境兼容时显式启用 UPX（默认关闭以确保兼容性）：
ARTEX_TARGETS=linux/amd64,windows/amd64 ./build.sh --release
./build.sh --target linux/amd64 --upx
```

</details>

---

## 配置与部署

### 常用参数与环境变量

| 类别 | 配置项 | 说明 |
| --- | --- | --- |
| **启动参数** | `-addr :8787` / `-proxy 127.0.0.1:8788` / `-data ./data` / `-open=false` | `start.sh` / `start.bat` 会原样透传参数。`-proxy ''` 关闭流量录制代理；`-open=false`（或 `ARTEX_NO_OPEN=1`）禁止桌面启动自动拉起浏览器；忘记密码可执行 `./reset-password.sh`（底层调用 `-reset-password`）。 |
| **数据库** | `ARTEX_DB_PATH` 或 `config.json` 的 `database.path` | 默认在数据目录自动创建 `data/artex.sqlite`。备份前请先停止 ARTEX，再完整复制整个 `data/`（含 `-wal` / `-shm`、流量、证据与归档）；归档还原未完成前系统会锁定该任务防止误删。 |
| **LLM 配置** | `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` | 亦可在 UI「系统 → LLM 配置」中管理多套模型配置。可选环境变量：`ARTEX_LLM_PROVIDER`、`ARTEX_LLM_MODEL`、`ARTEX_LLM_BASE_URL`、`ARTEX_LLM_PROXY`。 |
| **并发与配方** | UI「系统设置」 / `config.json` `runtime` 段 | 单任务并发 Worker 数默认 3（UI 可调）；工具等待/总超时、MCP 并发与熔断、YAML 配方目录均可在 [config.example.json](config.example.json) 定制。 |

### 远程 MCP 接入

在「系统 → MCP」中除内置 `stdio`（默认预置 `browser` / StealthCDP，按需启用）外，还支持接入远程 MCP：
- **`http`（Streamable HTTP）**：自动优先协商 MCP `2026-07-28`（`server/discover`），不兼容时无缝回退 `2025-11-25` / `2025-06-18`。
- **`sse`（旧版 SSE `2024-11-05`）**：填写事件流入口（通常为 `/sse`），按需在请求头填入 `Authorization=Bearer <token>`，客户端自动沿服务端下发的 `/message?sessionId=...` 发送 JSON-RPC 请求。

### 资产同步（ScopeSentry）

在「**资产同步**」页配置 ScopeSentry 地址与 API Key 后，可按**项目**或**任务**维度筛选资产类型（域名 / 子域 / IP / 端口 / 站点 / 端点等），一键导入并按公司范围归并至 ARTEX 资产图。

### 反向代理部署（HTTPS / Nginx）

前端静态资源、API 与实时 SSE 流全部由同一个后端端口（默认 `:8787`）同源提供，SSE 复用会话 Cookie 鉴权（不把 JWT 写入 URL）。公网仅需暴露 `443`，**务必关闭反代缓冲**，否则浏览器能连上 SSE 却收不到实时事件：

```nginx
server {
    listen 443 ssl;
    server_name your.domain.com;
    # ssl_certificate / ssl_certificate_key ...

    location / {
        proxy_pass http://127.0.0.1:8787;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;

        # SSE 关键项：关缓冲、长超时、HTTP/1.1
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 3600s;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
    }
}
```

---

## 更新升级

> 更新前建议先停止正在运行的任务，并备份 `data/` 与 `skills/`。

### 页面一键更新（推荐）

在「**系统配置 → 版本与更新**」（`/system/settings`）卡片中可直接检查并安装 [jaykwok/ARTEX Releases](https://github.com/jaykwok/ARTEX/releases) 的最新正式版：

- **安全换装与回滚**：自动下载对应平台压缩包 → 校验 `SHA256SUMS` → `-h` 冒烟测试 → 暂存 `artex.new` 并由 `start.sh` / `start.bat` 接管重启。校验失败不覆盖原程序；新版连续 3 次启动失败自动回滚至 `artex.old`（也可在页面手动回滚，注意数据库 schema 不会回退）。
- **网络与令牌**：公开仓库默认无需令牌即可检查更新；如使用私有 fork 或遇到 GitHub API 限流，可为后端进程导出只读环境变量 `ARTEX_UPDATE_GITHUB_TOKEN`（权限 `Contents: read`，不发往浏览器）。需代理访问 GitHub 时直接在系统配置页设置全局代理即可。
- **适用边界**：开发构建（版本号为 `dev` 或带 git 后缀）自动禁用页面更新；Docker 下在线更新只替换二进制、不更新镜像内的 `stealthcdp` / `chromium` / `nmap` 工具链，容器用户推荐重建镜像升级。

### 其他升级方式

| 部署方式 | 升级命令 |
| --- | --- |
| **一键脚本** | `cd ARTEX && ./update.sh`（可选 `git pull`，支持 ① Docker 重建镜像 / ② 本地重编单二进制） |
| **Docker Compose** | `git pull && docker compose build artex && docker compose up -d artex` |
| **预编译包** | 从 [Releases](https://github.com/jaykwok/ARTEX/releases) 下载新版 zip，停服后覆盖 `artex` 与 `skills/`（保留 `config.json` 与 `data/`）再启动 `./start.sh` |
| **源码编译** | `git pull` 后按上方[源码编译](#快速开始)步骤重编并重启 `./start.sh` |

---

## 本地开发与测试

```bash
./dev.sh                         # 一键拉起后端(:8787) + 流量代理(:8788) + 前端 Vite(:5173)
```

| 场景 | 命令 |
| --- | --- |
| 仅跑 Go 后端 | `go run ./cmd/artex`（不带 `-tags embedui` 时不内嵌前端） |
| 仅跑前端开发服 | `cd web && npm run dev`（`/api` 原生反代到 `:8787`，支持 SSE 与热更新） |
| 无后端 Mock 预览 | `cd web && VITE_MOCK=1 npm run dev` |
| 后端全量单测 / 静态检查 | `go test ./...` / `CGO_ENABLED=0 go vet ./...` |
| 前端门禁 | `cd web && npm run typecheck && npm run lint && npm test` |

---

## 系统架构

ARTEX 采用 Go 单体后端、内嵌 Vite + React SPA 与纯 Go SQLite，Agent 内核运行在 **CloudWeGo Eino ADK** 之上，SQLite 统一持久化资产图、探索图、会话历史与人工审批中断检查点（`eino_sessions` / `eino_checkpoints`）。

### 总体分层

```mermaid
flowchart TB
  subgraph FE["前端 React 19 / Vite SPA（go:embed 内嵌单二进制）"]
    UI["仪表盘 · 任务 · 资产 · 覆盖图 · 流量 · 对话 · 系统配置"]
  end
  subgraph SRV["server（Go net/http）"]
    API["REST /api/* · JWT Cookie 鉴权 · 同源 SSE"]
    ENG["engine 调度循环"]
    MGR["Manager · 任务/引擎/store 生命周期"]
  end
  subgraph AG["agent（CloudWeGo Eino ADK）"]
    GO["goals · 目标分解与范围提取"]
    PL["planner · 规划者（唯一意图生成者）"]
    WK["worker · 执行者 ×N"]
    MA["mainagent · 人在环路"]
    RT["retester · 独立漏洞复测"]
  end
  subgraph DB["SQLite（纯 Go · WAL）"]
    AGRAPH["资产图 · assets / companies / task_scope"]
    EGRAPH["探索图 · exploration_nodes / anchors / activity"]
    SESS["会话与检查点 · eino_sessions / eino_checkpoints"]
  end
  subgraph SUB["支撑子系统"]
    PROXY["流量记录代理 · MITM + CA 留痕"]
    GUARD["guard / intercept · 工具审批门"]
    ENR["enrich · DNS / HTTP 异步补全"]
    EXT["MCP(2026-07-28) · StealthCDP · skills · recipes · trace"]
  end

  UI -->|HTTP / SSE| API
  API --> MGR --> ENG
  ENG --> PL
  ENG --> WK
  API --> MA
  API --> GO
  API --> RT
  PL --> DB
  WK --> DB
  MA --> DB
  GO --> DB
  RT --> DB
  WK -->|"Bash / HTTP / 浏览器全程留痕"| PROXY
  WK --> GUARD
  WK --> ENR
  PL -.-> EXT
  WK -.-> EXT
  MA -.-> EXT
  RT -.-> EXT
```

| 层 | 职责 |
| --- | --- |
| **前端** | Vite + React 19 + React Router SPA，`go:embed` 内嵌单二进制；实时流式展示任务、资产、探索链路、覆盖图与人在环路对话 |
| **server** | `net/http` 路由、JWT Cookie 鉴权与同源 SSE（含瞬态 token 分片广播与连接撤销）；`Manager` 托管任务、引擎与存储生命周期 |
| **engine** | 每任务一个 `plannerLoop` + N 个 worker goroutine；负责意图领取、超时收尾、暂停与优雅 drain |
| **agent** | `goals` / `planner` / `worker` / `mainagent` / `retester`，通过 `ToolSet` 将双图暴露为 Eino 工具（含多模态直读与动态早退） |
| **db** | 纯 Go SQLite（WAL、`synchronous=NORMAL`、外键、版本化 schema），保存双图、业务数据、会话历史与审批检查点 |
| **支撑** | 记录型 MITM 代理、审批门、DNS/HTTP 异步补全、MCP `2026-07-28` / StealthCDP、Skills / YAML 配方、Span 追踪与报告导出 |

### 双图架构：探索图 + 资产图

系统将「**目标是什么**」与「**测到了什么程度**」拆成两张通过锚点相连的图：

- **资产图（Asset Graph，全局共享）**：跨任务共享的资产真值库，节点涵盖 `root_domain / subdomain / ip / service / app / endpoint` 并归属公司；父子层级与去重 key 由程序权威计算。
- **探索图（Exploration Graph，每任务独立）**：记录任务推进血缘，节点为 `goal / intent / fact / finding / hint`，通过 `spawns / derived_from / yields / proves` 边串联。
- **锚点关联**：`exploration_anchors(node_id, asset_id)` 将探索节点锚定至具体资产，双向支撑探索聚焦与**资产测试覆盖度 / 覆盖图**。

```mermaid
flowchart LR
  subgraph EG["探索图（每任务独立 · 推进链）"]
    direction TB
    G["goal 目标"]
    I1["intent 意图 A"]
    F1["fact 事实"]
    I2["intent 意图 B"]
    FD["finding 漏洞"]
    G -->|spawns| I1
    I1 -->|yields| F1
    F1 -->|derived_from| I2
    I2 -->|proves| FD
  end
  subgraph AG["资产图（全局共享 · 真值库）"]
    direction TB
    RD["root_domain"]
    SD["subdomain"]
    SV["service"]
    EP["endpoint"]
    RD --> SD --> SV --> EP
  end
  I1 -. anchor .-> SD
  F1 -. anchor .-> SV
  I2 -. anchor .-> EP
  FD -. anchor .-> EP
```

> 分工：**planner** 读态势、判目标，仅在出现未覆盖方向时派**意图**进 frontier；**worker** 领取单条意图、用工具执行并把新资产/事实/漏洞写回两图后即停。

### 引擎闭环、过程复用与攻击链推进

引擎采用**事件驱动闭环**：图变更经防抖唤醒 `planner`，`planner` 派发意图，`worker` 领取执行并写回，直至所有目标通过 `prove_goal` 核验完成。

```mermaid
sequenceDiagram
  autonumber
  participant EV as 图变更 debounce
  participant P as planner
  participant FR as frontier 意图队列
  participant W as worker
  participant PX as 记录代理
  participant DB as 双图 + activity

  EV-->>P: 唤醒
  P->>DB: 读态势（graph_overview 预取 + coverage/scope）
  P->>FR: 派 0..N 个意图（带 asset_ids）
  Note over P,FR: 无新方向时派 0 个即结束
  W->>FR: claimNext 领一条意图
  W->>DB: 取意图关联资产作为初始上下文
  W->>PX: 真实工具执行（Bash / HTTP / StealthCDP）
  PX-->>W: 响应（全程留痕 + CA 验证）
  W->>DB: 写回 fact / asset / finding + 每步 activity
  DB-->>EV: 图变更
  EV-->>P: 再次唤醒（闭环）
```

<details>
<summary>展开查看：Worker 跨过程信息复用 & Planner 跨唤醒共享 Todolist 设计</summary>

#### Worker 间的过程级信息交换

探索过程中有价值的观察（报错、响应片段、隐藏参数）未必都已写成正式 fact。Worker 可按执行过程粒度横向查阅其他同任务 Worker 的记录（自动排除自身意图）：
- `search_all_worker_traces(q)`：关键字检索其他 work 的命中步骤（含 `intent_id`）；
- `list_worker_traces` / `get_worker_trace(intent_id, step_ids=[…])`：按步骤拉取完整细节。

```mermaid
flowchart LR
  WA["worker A（意图 #12）"] -->|"每步 activity"| ACT[("探索图 · activity 过程库")]
  WB["worker B（意图 #34）"] -->|"每步 activity"| ACT
  WC["worker C（意图 #56）"] ==>|"1) search_all_worker_traces(q)"| ACT
  ACT ==>|"2) 命中 A/B 的步骤（排除自己）"| WC
  WC ==>|"3) get_worker_trace(id, step_ids)"| ACT
  ACT ==>|"4) 返回完整过程内容"| WC
```

#### Planner 跨唤醒共享 Todolist

`planner` 每次唤醒为无状态新会话；通过按任务持久化的共享待办（Eino `plantask`），多步串行利用链（发现注入 → 获取凭据 → 横向 → 提权）只需记录一次，每轮仅对前置 fact 已满足的下一步派发意图，避免并发乱序与重复派发。

```mermaid
flowchart TB
  subgraph TODO["共享 todolist（按任务保留 · 跨唤醒常驻）"]
    direction LR
    T1["1 注入点 [已完成]"]
    T2["2 取凭据 [进行中]"]
    T3["3 横向 [待前置]"]
    T4["4 提权 [待前置]"]
    T1 -.前置满足.-> T2 -.-> T3 -.-> T4
  end
  R1["第 1 轮唤醒 · 派意图①"] --> T1
  R2["第 2 轮（①产出 fact）· 派意图②"] --> T2
  R3["第 3 轮（②产出 fact）· 派意图③"] --> T3
```

</details>

---

## 开源协议与免责声明

### 开源协议

本项目采用 **GNU Affero General Public License v3.0（AGPL-3.0）** 授权，完整条款见仓库根目录的 [LICENSE](LICENSE) 文件。任何人都可以自由使用、修改和分发本项目，但**衍生作品必须同样以 AGPL-3.0 开源**；若修改本项目并通过网络（如在线服务）向用户提供，也必须向这些用户公开对应的完整源码。

> [!CAUTION]
> **ARTEX 仅供个人学习、代码研究与本地技术验证使用，不得用于对任何线上系统或网站发起实际测试。**

### 允许使用范围

- 仅可用于**阅读、学习与研究本项目源码**，以及在**本地隔离环境**中进行技术原理验证；
- 适用于个人学习、学术研究、代码审阅等非攻击性用途。

### 禁止事项

- **严禁使用本工具对任何网站、线上服务或联网系统发起扫描、探测、利用或攻击**（无论是否获得授权、是否为自有资产）；
- 严禁将本工具用于任何实际的渗透测试、攻防对抗或生产环境；
- 严禁将本工具用于非法入侵、数据窃取、勒索、拒绝服务或任何破坏性、犯罪性活动；
- 严禁利用本工具从事违反所在国家/地区法律法规的行为。

### 合规责任

使用者须自行遵守所在国家/地区关于网络安全、数据保护与计算机犯罪的全部法律法规（在中国大陆包括但不限于《网络安全法》《数据安全法》《个人信息保护法》及相关司法解释）。**因使用本工具产生的一切法律责任与后果，均由使用者自行承担。**

### 免责声明

本项目按“现状（AS IS）”提供，不附带任何明示或默示的担保。作者及贡献者不对使用本工具（无论使用方式是否得当）所导致的任何直接或间接损失、数据丢失、系统损坏或法律纠纷承担责任。**下载、安装或使用本项目，即表示你已阅读、理解并同意上述全部条款。**

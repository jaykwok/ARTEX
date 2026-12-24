---
name: stealthcdp
description: Low-trace Chrome/Chromium/Edge automation over CDP (zero WebDriver, zero Runtime.enable) via StealthCDP's intent-split browser MCP or three-tier zero-token CLI daemon. Use for dynamic SPA exploration, interactive auth/forms, Set-of-Marks visual screenshots, shadow DOM/iframe inspection, multi-tab concurrency, and capturing browser network/console state.
mcps: browser
---

# Browser Automation with StealthCDP

ARTEX ships **StealthCDP** (`0.7.0`, requires Node.js `>=26.15.0`) as its built-in low-trace browser automation layer (no WebDriver, no `Runtime.enable`, pierces open/closed Shadow DOM and OOPIFs, supports native multi-tab concurrency). Drive it via the **intent-split `browser` MCP** (recommended when enabled) or via the **three-tier zero-token `stealthcdp` CLI** over `Bash`.

## 1. Intent-Split `browser` MCP (when `browser` MCP is enabled)

Load tools via `tool_search` when needed. ARTEX's seeded `browser` MCP runs the default `agent` toolset (**10 core tools**) plus the standard extension bundle (`--extensions downloads,evaluate,network,console,admin`, **16 tools total**; read-only `--read-only` / `toolset: "inspect"` exposes strictly the 6 observation tools). Legacy `0.2.x` names `browser_observe` and `browser_devtools` were removed.

### Observation Tools (6 core)

1. **`mcp__browser__browser_tabs`** — lists tabs (`tabId`, `sessionId`, `tag`, `protected`, `owned`, `url`, `title`, `frames`, `dialog`), `activeTabId`, and `inputBlocked` without launching Chrome (`filter`, `tag`, `verbose`).
   - If `inputBlocked: true`, close the browser (`browser_admin({ command: { action: "close_browser" } })`) and open a fresh session instead of refreshing refs.
2. **`mcp__browser__browser_snapshot`** — returns compact accessibility + layout refs (`[e12]`, `[frame=f2]`, `[s1]` snapshot IDs).
   - Defaults to `mode: "interactive"`; use `mode: "diff"` or `since: "sN"` on subsequent turns (inherits omitted filter options from the baseline and suppresses offscreen/in-viewport scroll churn unless `includeViewportChurn: true`).
   - Scoping & filtering: `root` (ref or `"activeDialog"`), `rootCss` (unique CSS subtree without widening to full page or clobbering the diff baseline), `roles` / `excludeRoles`, `excludeDisabled`, `excludeReadonly`, `frameId` (`f1`/`f2`) or logical `frame: { name?, url? }`. Values >500 chars emit `valueTruncated` / `valueLength` while diff still detects tail edits.
3. **`mcp__browser__browser_find`** — queries open/closed Shadow DOM and frames by flat selector fields (`css` including `>>>`, `xpath`, `role`, `name`, `exact`, `text`) with optional `visible`, `enabled`, `frameId` / `frame`, `allFrames`, `limit`.
4. **`mcp__browser__browser_read`** — batch-reads live state (`value` with password masking + `valueTruncated`/`valueLength` over 1,000 chars, `checked`, `selected*`, `disabled`, `readonly`, `visible`, `href`, `text`) for 1–20 refs.
5. **`mcp__browser__browser_wait`** — waits for a document-pinned `condition` (`target` / `ref` default `state: "visible"`, pass `state: "attached"` for hidden nodes; `url`, `textGone`, `loadState`, `frameId` / `frame`) or `ms`.
6. **`mcp__browser__browser_screenshot`** — captures viewport, `fullPage: true`, element (`ref` or dynamic `target` + `frameId`/`frame`, capturing beyond viewport), or Set-of-Marks (`marks: "interactive" | "all"`, PNG-only, does not overwrite the `diff` baseline).
   - **Defaults (`0.5.2+`)**: MCP defaults to `preset: "preview"` (`format: "jpeg"`, `quality: 80`, `maxWidth: 1280`; `marks` stays `png` at `1280` px). Pass `preset: "original"` for lossless full-resolution PNG. Use `saveAs` + `returnImage: false` to archive disk-only (up to 32 MB vs 4.5 MB inline cap).
   - **Direct vision**: inline PNG/JPEG screenshots are persisted to `cmd-output/mcp-images/` and fed **directly** to multimodal models (avoid explicit `format: "webp"` when relying on direct vision).

### Core Write Tools (4 core)

7. **`mcp__browser__browser_navigate`** — `action`: `open` | `goto` | `back` | `forward` | `reload` | `tab_meta`.
   - `open` supports `background: true`, `tag`, `protected`, and controlled auto-recovery (`browserRecovered: true`) if a StealthCDP-launched Chrome exited; `goto` supports `reloadIfSameDocument: true`; `tab_meta` sets `tag` / `protected`.
   - Supports unified `snapshot: true | { mode?, root?, excludeDisabled?, excludeReadonly?, limit?, frameId?, frame? }` and declarative `expect` (legacy `snapshotMode`/`snapshotRoot`/`snapshotOptions` were removed in `0.4.0`).
8. **`mcp__browser__browser_act`** — **requires `steps: [...]`** (1–20 sequential fail-fast actions, statically pre-validated before step 0).
   - Step actions: `click`, `click_at`, `hover`, `drag`, `fill`, `type`, `press_key`, `select`, `check`, `scroll`, `upload`, `wait` (`dialog` moved to `browser_dialog`).
   - `click` / `fill` / `select` / `check` accept either `ref` or dynamic `target: { role | css | text | xpath }` (+ `frameId` / `frame`). `fill` / `type` also accept `textFile` when `--upload-dir` is configured (`type` with `replace: true` or `textFile` requires `ref`).
   - `wait` steps take `target: { ... }` (not flat selector fields) and support `state` (default `"visible"`), `newDocument: true`, or `ref`+`value` / `matchStepIndex` + `stableMs`.
   - Supports declarative `expect` (`target`, `ref`, `url`, `textGone`, `modal`, `modalGone`, `newTab`, `download`, or `anyOf` with 2–5 branches — put `frameId`/`frame` at top level of `expect` or branch, not inside `modal`) and unified `snapshot: true | { mode?, root?, ... }`.
   - **Receipts & retry safety**: once any mutating/navigation command reaches CDP transport, failures report `dispatch: "sent"` and `retryable: false` — inspect page state before retrying submits. Check `observedChange` (`"none"`/`"focus-only"`/`"dom"` do not prove business completion), `noMoveReason`, `stoppedEarly`, `pendingSteps`, `remainingSteps`, and `failedPhase`.
9. **`mcp__browser__browser_dialog`** — accepts or dismisses native JS dialogs (`alert`/`confirm`/`prompt`) on the interrupt lane (unblocks dialog-stuck tabs immediately), with optional unified `snapshot`.
10. **`mcp__browser__browser_close_tab`** — closes an **explicit** `tabId` (rejects `"active"`). Refuses `protected` tabs unless `force: true`; supports lock-checked `expectedTag`, `expectedSessionId`, and `onlyOwned` guards.

### Extension Tools

11. **`mcp__browser__browser_downloads`** — `list` / `wait` / `get` downloads (`filter`, `path`, `sizeBytes`, `sha256`, `failedPhase: "wait_start" | "in_progress"`). Launched writable browsers default to `~/Downloads/stealthcdp` (`--download-dir` / `--no-download-dir`).
12. **`mcp__browser__browser_evaluate`** — runs async JS in `world: "isolated"` by default (`world: "main"` only when reading page `window` globals). Supports `frameId` / `frame`, `arg`, `saveAs` (up to 12 MiB inline / 100 MiB streamed `Blob`/`ArrayBuffer`, with `minBytes`/`expectedBytes`), and optional follow-up `snapshot`. Errors classify `failedPhase: "preflight" | "exec" | "save"`.
13. **`mcp__browser__browser_capture`**, **`mcp__browser__browser_network`**, **`mcp__browser__browser_console`** (plus opt-in **`browser_response_body`** with `--allow-network-body`) — start/stop/clear `network` / `console` capture channels and read captured XHR/fetch traffic (`durationMs`, `resourceTypes`, `onlyErrors`) or console/page errors (`levels`, `limit`).
14. **`mcp__browser__browser_admin`** — discriminated-union `command`: `close_browser`, `input_policy_*`, `environment_*`, and `storage_*` (`storage_clear_site_data` works without `--state-dir` using explicit `domains`/`origins` or `allKnown: true`; encrypted `save`/`restore` require `--state-dir` + `--state-key-env`).
15. Optional host-gated extensions when configured: **`browser_run_script`** (`--script-dir` + `--extensions run_script`) and **`browser_handoff`** (human-in-the-loop verification).

### Multi-Tab Concurrency & Frame Rules (`0.4.0–0.7.0`)

- Distinct tabs run in parallel by default (`maxConcurrentTabs=4`, same-tab FIFO, connection-wide input lock). Pass explicit `tabId` (`t1`, `t2`) for concurrent tabs; omitted/`"active"` binds once at scheduling time and fails if that tab closes while queued.
- `frameId` strictly matches real CDP IDs or short aliases (`f1`, `f2`); to target by iframe name or URL glob, use `frame: { name?, url? }` (never pass iframe name in `frameId`).

### Recommended MCP workflow

1. Open with initial interactive snapshot:
   `browser_navigate(action="open", url="https://target.example", snapshot={"mode": "interactive"})`.
2. Batch form fill + submit + expectation + diff snapshot in one turn:
   `browser_act(steps=[{"action": "fill", "ref": "e3", "text": "user"}, {"action": "click", "ref": "e5"}], snapshot={"mode": "diff"})`.
3. Inspect incremental changes via `browser_snapshot(mode="diff")` (or `root: "activeDialog"` / `rootCss: "#modal"`), batch-read values via `browser_read`, or capture visual state via `browser_screenshot(marks="interactive")` / `browser_screenshot()` (default compact JPEG preview).
4. Close individual tabs with `browser_close_tab(tabId="t1")` or shut down the browser with `browser_admin(command={"action": "close_browser"})` when finished.

## 2. Three-Tier Zero-Token `stealthcdp` CLI (via `Bash`)

When driving the browser from shell without MCP schema overhead, use the persistent local daemon (`--json` for structured output; `--snap` / `--diff` / `--snapshot` across navigation, interaction, and script commands). Default daemon extensions automatically include `downloads,evaluate,network,console,admin`.

```bash
# Start headless daemon (add --proxy http://127.0.0.1:8788 when routing via ARTEX proxy)
stealthcdp daemon start --headless --preset agent

# Tier 1: High-frequency shortcuts (open with tag & SPA wait shorthand, scoped snap, dynamic locators)
stealthcdp open https://target.example --tag recon --wait-text "Sign in" --snap
stealthcdp snap --root-css "main" --roles button,textbox --limit 200 --offset 0
stealthcdp find --role button --name "Submit" --frame-name checkout   # always use --name (positional name removed)
stealthcdp read e3 e5
stealthcdp fill e3 "admin" --submit --diff

# Tier 2: Full browser_act JSON request (replaces removed `stealthcdp batch`)
stealthcdp act --stdin --diff <<'EOF'
{"steps":[{"action":"fill","ref":"e3","text":"user"},{"action":"click","ref":"e5"}],"expect":{"anyOf":[{"modal":true},{"newTab":true}]}}
EOF

# Tier 3: Generic MCP tools & single-connection multi-tool chaining
stealthcdp tools
stealthcdp describe browser_act
stealthcdp chain --stdin <<'EOF'
[{"tool":"browser_navigate","args":{"action":"open","url":"https://target.example"}},{"tool":"browser_snapshot","args":{"mode":"interactive"}}]
EOF

# Screenshots: compact preview vs full-res local file vs server-side save-as (auto returnImage=false)
stealthcdp shot preview.jpg --preview
stealthcdp shot marks.png --marks interactive --include-frames
stealthcdp shot --save-as archive.png

# Script evaluation with safe flat/file arguments (PowerShell-safe: --arg-kv / --arg-text / --arg-file / --arg-stdin)
stealthcdp eval "return { title: document.title, arg };" --arg-kv id=42 --snap

# Network & console capture
stealthcdp net read --errors
stealthcdp console read --errors

# Explicit tab cleanup (bare `close` is rejected) & daemon shutdown
stealthcdp close --tag recon --json
stealthcdp close browser
stealthcdp daemon stop
```

Key CLI rules:
- Use `stealthcdp act` (full `browser_act` JSON) or `stealthcdp chain` (1–20 MCP tool calls) — `stealthcdp batch` was removed.
- `stealthcdp close` requires an explicit target: `close <tabId>`, `close --tag <tag> [--force]`, `close browser`, or `close --all`.
- Passing explicit server flags to `stealthcdp daemon start` while a daemon is already running rejects instead of reusing; stop first or isolate instances via `STEALTHCDP_DAEMON_MODE=existing` + `STEALTHCDP_CLI_STATE=<path>`.

> **Tip**: Any PNG/JPEG screenshot saved on disk (via CLI or MCP `cmd-output/mcp-images/`) can be inspected directly by calling `Read(file_path="...")`.

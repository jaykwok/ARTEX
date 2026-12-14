---
name: stealthcdp
description: Low-trace Chrome/Chromium/Edge automation over CDP (zero WebDriver, zero Runtime.enable) via StealthCDP's 6-tool browser MCP or zero-token CLI daemon. Use for dynamic SPA exploration, interactive auth/forms, Set-of-Marks visual screenshots, shadow DOM/iframe inspection, and capturing browser network/console state.
mcps: browser
---

# Browser Automation with StealthCDP

ARTEX ships **StealthCDP** (`0.2.5`) as its built-in low-trace browser automation layer (no WebDriver, no `Runtime.enable`, supports open/closed Shadow DOM and OOPIFs). You can drive it via the **6-tool `browser` MCP** (recommended when enabled) or via the **zero-token `stealthcdp` CLI** over `Bash`.

## 1. 6-Tool `browser` MCP (when `browser` MCP is enabled)

Load tools via `tool_search` when needed:

1. **`mcp__browser__browser_navigate`** — `action`: `open` | `goto` | `back` | `forward` | `reload` | `tabs` | `close_tab` | `close_browser`.
   - Pass `snapshot: true` (with `snapshotMode: "interactive" | "diff" | "viewport" | "full"`) to navigate and capture page refs in a single turn.
   - `tabs` surfaces connection-level `inputBlocked: true` if managed input was permanently blocked; if `true`, call `close_browser` and open a fresh session instead of refreshing refs.
2. **`mcp__browser__browser_observe`** — `action`: `snapshot` | `find` | `wait` | `screenshot`.
   - `snapshot`: returns compact accessibility + layout refs (`[e12]`, `[frame=f2]`); prefer `mode: "interactive"` on the initial page, then `mode: "diff"` on subsequent turns (matches the interactive baseline and preserves scroll summary, `activeDialog`, pagination metadata, and `reordered: true`). When an unscoped first page overflows `limit`, trailing `dialog`/`alertdialog` and `contentinfo` footer nodes are pinned without breaking `nextOffset`; pass `root: "<ref>"` when `activeDialog` points to a modal.
   - `find` / `wait`: pass **flat selector fields only** (`css` including `>>>` shadow-piercing combinator, `xpath`, `text`, `role`, `name`, `exact` — nested `selector` objects are rejected in `0.2.0`). `wait` also supports `ref`, `state`, `textGone` (piercing closed Shadow DOM), `url`, `loadState`, and `ms`.
   - `screenshot`: supports viewport, element `ref`, `fullPage: true`, and **Set-of-Marks** (`marks: "interactive" | "all"`, canonical response key `marks`; marked screenshots do not overwrite the `diff` snapshot baseline).
   - **Direct vision**: screenshots returned by `browser_observe` are persisted to `cmd-output/mcp-images/` and fed **directly** to multimodal models (no separate vision tool needed).
3. **`mcp__browser__browser_act`** — **requires `steps: [...]`** (1–20 sequential fail-fast actions; even a single action MUST be wrapped in a 1-element `steps` array — flat single-step fields and `dragSteps` were removed in `0.2.0`).
   - Supported step `action` values: `click`, `click_at`, `hover`, `drag`, `fill`, `type`, `press_key`, `select`, `check`, `scroll`, `upload`, `dialog`, `wait` (use flat selector fields inside `wait` steps). A single-step `dialog` bypasses the operation queue to answer pending JS dialogs.
   - All `steps` are statically pre-validated before step 0 runs (invalid step/wait parameters fail fast with `completedSteps: 0`, `failedStepIndex`, `failedStepAction`, `retryable: false`, and zero input events dispatched).
   - Returns the unified envelope `{ completedSteps, totalSteps, stepResults, ... }` (plus `stoppedEarly: true`, `stopReason`, `pendingSteps` for dialog-blocked in-flight steps, `remainingSteps` for unstarted steps, aggregated `newTabs`/`downloads`, and `failedStepIndex` / `failedPhase: "wait"` / `retryable: false` on unsafe post-dispatch failures).
   - Check receipts carefully:
     - `click` emits `observedChange` (`navigation` | `dialog` | `tab` | `download` | `state` | `dom` | `resource` | `focus-only` | `none`, observing the document and the clicked element's containing `ShadowRoot`) — `"none"` or `"focus-only"` only mean input arrived or focus moved, and `"dom"` can reflect unrelated frame updates (verify page outcome before retrying submits).
     - Unmoved `scroll` (`moved: false`) emits `noMoveReason` (`not-scrollable` | `at-boundary` | `obscured-or-wrong-target` | `blocked-or-intercepted`).
     - `fill`/`type` with `submit: true` returning `retryable: false` (`textWritten: true`, `submitted: false | "unknown"`) means text was already entered — inspect page state before acting again. Note `type` with `replace: true` (CLI `--replace`) requires an explicit `ref`.
   - Prefer batching form fill + submit inside `steps` with `snapshot: true, snapshotMode: "diff"` (and optional `snapshotRoot`) to save turns.
4. **`mcp__browser__browser_evaluate`** — runs async JS function bodies in `world: "isolated"` by default (zero page global pollution). Pass `world: "main"` explicitly only when inspecting page `window` globals; combining `world: "main"` with `ref` binds `el` directly via `Runtime.callFunctionOn` without writing to `globalThis` (note: timeout in that path is host-side only — check page state before retrying side-effecting scripts).
5. **`mcp__browser__browser_devtools`** — `action`: `network` | `console` | `input_policy` | `environment` | `downloads` | `storage_state`.
   - Inspect live XHR/fetch traffic, JS console errors, downloads (CLI-launched non-read-only browsers default to `~/Downloads/stealthcdp` with sanitized original filenames; override with `--download-dir` or disable with `--no-download-dir`), or storage state (`subAction: "clear_site_data"` works even without `--state-dir`; `save`/`restore` require `--state-dir`).
6. **`mcp__browser__browser_handoff`** — only available when handoff is enabled; delegates manual login/verification to a human operator without exposing credentials.

### Recommended MCP workflow

1. Navigate with initial interactive snapshot: `browser_navigate(action="open", url="https://target.example", snapshot=true, snapshotMode="interactive")`.
2. Interact via `steps: [...]` and capture incremental diffs:
   `browser_act(steps=[{"action": "fill", "ref": "e3", "text": "user"}, {"action": "click", "ref": "e5"}], snapshot=true, snapshotMode="diff")`.
3. Use `browser_observe(action="snapshot", mode="diff")` (or scope to `root: activeDialog.ref` for modals) for compact text inspection, or `browser_observe(action="screenshot", marks="interactive")` whenever visual layout, captcha/UI state, or canvas/image evidence matters.
4. Always close the browser (`browser_navigate(action="close_browser")`) when finished.

## 2. Zero-Token `stealthcdp` CLI (via `Bash`)

When operating directly from the shell (without MCP schema overhead), use the local daemon + CLI subcommands (append `--json` for structured output; `--snap` and `--diff` work across navigation and interaction subcommands including `hover` and `dialog`):

```bash
# Start headless daemon (agent preset; add --proxy http://127.0.0.1:8788 when routing via ARTEX proxy)
stealthcdp daemon start --headless --preset agent

# Navigate & inspect initial interactive snapshot (paginated / diff), wait, and act
stealthcdp open https://target.example --snap
stealthcdp snap --limit 200 --offset 200
stealthcdp wait --text "Sign in" --frame f2
stealthcdp fill e3 "admin" --submit --diff

# Batch steps from stdin (JSON array or strict {"steps":[...]} object, up to 1 MiB)
stealthcdp batch --stdin --diff <<'EOF'
[{"action":"fill","ref":"e3","text":"user"},{"action":"click","ref":"e5"}]
EOF

# Capture visual screenshot (then inspect directly with the Read tool!)
stealthcdp shot --marks interactive
stealthcdp eval "return document.title"

# Inspect browser network & console errors
stealthcdp net read --errors
stealthcdp console read --errors

# Stop daemon and clean up browser processes
stealthcdp daemon stop
```

Supported CLI subcommands: `daemon` (`start|stop|status`), `open`, `goto`, `back`, `forward`, `reload`, `tabs`, `close`, `snap` (`--limit`, `--offset`, `--frame`, `--root`, `--diff`), `find` (`--frame`, `--all-frames`, `--limit`), `wait` (`--ms`, `--frame`, `--css`, `--xpath`, `--role`, `--name`, `--exact`, `--ref`, `--text`, `--text-gone`, `--url`, `--load-state`, `--state`), `shot`, `click`, `fill`, `type`, `press`, `select`, `check`, `hover`, `drag`, `scroll`, `dialog` (strictly `accept` or `dismiss`), `batch` (`'<jsonSteps>'` or `--stdin`), `eval`, `net`, `console`.

> **Tip**: Any PNG/JPEG screenshot saved on disk (via CLI or scripts) can be inspected directly by calling `Read(file_path="...")`.

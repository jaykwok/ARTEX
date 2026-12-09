---
name: stealthcdp
description: Low-trace Chrome/Chromium/Edge automation over CDP (zero WebDriver, zero Runtime.enable) via StealthCDP's 6-tool browser MCP or zero-token CLI daemon. Use for dynamic SPA exploration, interactive auth/forms, Set-of-Marks visual screenshots, shadow DOM/iframe inspection, and capturing browser network/console state.
mcps: browser
---

# Browser Automation with StealthCDP

ARTEX ships **StealthCDP** as its built-in low-trace browser automation layer (no WebDriver, no `Runtime.enable`, supports open/closed Shadow DOM and OOPIFs). You can drive it via the **6-tool `browser` MCP** (recommended when enabled) or via the **zero-token `stealthcdp` CLI** over `Bash`.

## 1. 6-Tool `browser` MCP (when `browser` MCP is enabled)

Load tools via `tool_search` when needed:

1. **`mcp__browser__browser_navigate`** — `action`: `open` | `goto` | `back` | `forward` | `reload` | `tabs` | `close_tab` | `close_browser`.
   - Pass `snapshot: true` (with `snapshotMode: "interactive" | "diff" | "viewport" | "full"`) to navigate and capture page refs in a single turn.
2. **`mcp__browser__browser_observe`** — `action`: `snapshot` | `find` | `wait` | `screenshot`.
   - `snapshot`: returns compact accessibility + layout refs (`[e12]`, `[frame=f2]`); use `mode: "diff"` after interactions to inspect only changes.
   - `find`: supports CSS (including `>>>` shadow-piercing combinator), XPath, text, and ARIA `role`.
   - `screenshot`: supports viewport, element `ref`, `fullPage: true`, and **Set-of-Marks** (`marks: "interactive" | "all"`).
   - **Direct vision**: screenshots returned by `browser_observe` are persisted to `cmd-output/mcp-images/` and fed **directly** to multimodal models (no separate vision tool needed).
3. **`mcp__browser__browser_act`** — single action (`click`, `click_at`, `hover`, `drag`, `fill`, `type`, `press_key`, `select`, `check`, `scroll`, `upload`, `dialog`) or fail-fast `steps: [...]` batch.
   - Prefer batching form fill + submit (`submit: true` or `steps`) to save turns.
4. **`mcp__browser__browser_evaluate`** — runs async JS in `world: "isolated"` by default (zero page global pollution). Pass `world: "main"` explicitly only when inspecting page `window` globals.
5. **`mcp__browser__browser_devtools`** — `action`: `network` | `console` | `input_policy` | `environment` | `downloads` | `storage_state`.
   - Inspect live XHR/fetch traffic, JS console errors, downloads, or encrypted storage state.
6. **`mcp__browser__browser_handoff`** — only available when handoff is enabled; delegates manual login/verification to a human operator without exposing credentials.

### Recommended MCP workflow

1. Navigate with inline snapshot: `browser_navigate(action="open", url="https://target.example", snapshot=true, snapshotMode="interactive")`.
2. Fill/click using `[eN]` refs via `browser_act` (batch `steps` when filling forms).
3. Use `browser_observe(action="snapshot", mode="diff")` for fast text inspection, or `browser_observe(action="screenshot", marks="interactive")` whenever visual layout, captcha/UI state, or canvas/image evidence matters.
4. Always close the browser (`browser_navigate(action="close_browser")`) when finished.

## 2. Zero-Token `stealthcdp` CLI (via `Bash`)

When operating directly from the shell (without MCP schema overhead), use the local daemon + CLI subcommands (append `--json` for structured output):

```bash
# Start headless daemon (agent preset; add --proxy http://127.0.0.1:8788 when routing via ARTEX proxy)
stealthcdp daemon start --headless --preset agent

# Navigate & inspect interactive snapshot
stealthcdp open https://target.example --snap
stealthcdp snap --diff

# Interact using refs
stealthcdp fill e3 "admin" --submit --snap
stealthcdp batch '[{"action":"fill","ref":"e3","text":"user"},{"action":"click","ref":"e5"}]' --snap

# Capture visual screenshot (then inspect directly with the Read tool!)
stealthcdp shot --marks interactive
stealthcdp eval "return document.title"

# Inspect browser network & console errors
stealthcdp net read --errors
stealthcdp console read --errors

# Stop daemon and clean up browser processes
stealthcdp daemon stop
```

Supported CLI subcommands: `daemon` (`start|stop|status`), `open`, `goto`, `back`, `forward`, `reload`, `tabs`, `close`, `snap`, `find`, `wait`, `shot`, `click`, `fill`, `type`, `press`, `select`, `check`, `hover`, `drag`, `scroll`, `dialog`, `batch`, `eval`, `net`, `console`.

> **Tip**: Any PNG/JPEG screenshot saved on disk (via CLI or scripts) can be inspected directly by calling `Read(file_path="...")`.

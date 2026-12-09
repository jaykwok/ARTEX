package agent

import (
	"sort"
	"strings"
)

// renderDeferredToolsBlock renders the <available-deferred-tools> prompt block
// listing globally available deferred MCP/recipe tool names (non-skill-gated).
func renderDeferredToolsBlock(names []string) string {
	if len(names) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(names))
	clean := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n != "" && !seen[n] {
			seen[n] = true
			clean = append(clean, n)
		}
	}
	if len(clean) == 0 {
		return ""
	}
	sort.Strings(clean)
	var b strings.Builder
	b.WriteString("<available-deferred-tools>\n")
	b.WriteString("Prefer core built-in tools when sufficient. If you need one of the deferred tools below, call tool_search first to load its full schema before invoking it:\n")
	for _, n := range clean {
		b.WriteString("- ")
		b.WriteString(n)
		b.WriteByte('\n')
	}
	b.WriteString("</available-deferred-tools>")
	return b.String()
}

// deferredSystem builds an agent's system-prompt segments and cache boundary from
// its DeferredInfo. When globally-available MCP/recipe tools are present, their
// names render into a <available-deferred-tools> block placed as the LAST
// system-prompt segment, with DynamicBoundary set so the whole session-fixed
// system prompt — including the block — is cached.
func deferredSystem(sysText string, def DeferredInfo) (system []string, boundary int) {
	sysText += def.FindingGuidance
	block := renderDeferredToolsBlock(def.GlobalNames)
	if block == "" {
		return []string{sysText}, 0
	}
	for _, name := range def.GlobalNames {
		if short := def.ShortDescriptions[name]; short != "" {
			block += "\n" + name + ": " + strings.ReplaceAll(short, "\n", " ")
		}
	}
	system = []string{sysText, block}
	boundary = len(system) // b >= len → whole system prompt cached
	return system, boundary
}

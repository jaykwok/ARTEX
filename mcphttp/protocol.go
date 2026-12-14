package mcphttp

import (
	"encoding/json"
	"strings"
)

const (
	// protocolVersionModern is the MCP 2.0 stateless per-request metadata spec.
	protocolVersionModern = "2026-07-28"
	// protocolVersionLegacy2025Nov and protocolVersion are the stateful
	// initialize-handshake versions used as automatic fallbacks for older servers.
	protocolVersionLegacy2025Nov = "2025-11-25"
	protocolVersion              = "2025-06-18"
	legacySSEProtocolVersion     = "2024-11-05"

	mcpClientName    = "artex"
	mcpClientVersion = "1.1.1"
)

func modernMeta() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    protocolVersionModern,
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": mcpClientName, "version": mcpClientVersion},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
}

// withModernMeta clones params (or creates a new object) and attaches MCP
// 2026-07-28 per-request _meta metadata without mutating caller maps.
func withModernMeta(params any) any {
	out := map[string]any{}
	if m, ok := params.(map[string]any); ok {
		for k, v := range m {
			out[k] = v
		}
	}
	meta := modernMeta()
	if existing, ok := out["_meta"].(map[string]any); ok {
		merged := map[string]any{}
		for k, v := range existing {
			merged[k] = v
		}
		for k, v := range meta {
			merged[k] = v
		}
		out["_meta"] = merged
	} else {
		out["_meta"] = meta
	}
	return out
}

// isValidDiscoverResult verifies that a server/discover result looks like a real
// MCP 2026-07-28 discovery object rather than a naive legacy server returning
// null/{} for an unknown method.
func isValidDiscoverResult(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) == 0 {
		return false
	}
	for _, key := range []string{
		"protocolVersion",
		"protocolVersions",
		"supportedVersions",
		"supportedProtocolVersions",
		"capabilities",
		"serverInfo",
		"instructions",
		"_meta",
	} {
		if _, ok := obj[key]; ok {
			return true
		}
	}
	return false
}

// parseNegotiatedProtocol reads result.protocolVersion from an initialize reply,
// falling back to requested when omitted.
func parseNegotiatedProtocol(raw json.RawMessage, requested string) string {
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(raw, &res) == nil && strings.TrimSpace(res.ProtocolVersion) != "" {
		return strings.TrimSpace(res.ProtocolVersion)
	}
	return requested
}

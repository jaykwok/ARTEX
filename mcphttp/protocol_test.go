package mcphttp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

func TestHTTPClientModern2026Protocol(t *testing.T) {
	var seenDiscover, seenList, seenCall bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("MCP-Protocol-Version"); got != protocolVersionModern {
			http.Error(w, "unexpected version header: "+got, http.StatusBadRequest)
			return
		}
		var req struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		meta, _ := req.Params["_meta"].(map[string]any)
		if meta == nil || meta["io.modelcontextprotocol/protocolVersion"] != protocolVersionModern {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32022, "message": "missing 2026-07-28 _meta"},
			})
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			t.Errorf("modern 2026-07-28 client should not call initialize")
			http.Error(w, "initialize rejected on modern endpoint", http.StatusBadRequest)
			return
		case "server/discover":
			seenDiscover = true
			result = map[string]any{
				"supportedVersions": []string{protocolVersionModern},
				"capabilities":      map[string]any{"tools": map[string]any{}},
				"_meta": map[string]any{
					"io.modelcontextprotocol/serverInfo": map[string]any{"name": "stealthcdp", "version": "0.7.0"},
				},
			}
		case "tools/list":
			seenList = true
			result = map[string]any{
				"tools": []map[string]any{{
					"name":        "browser_snapshot",
					"description": "snapshot page",
					"inputSchema": map[string]any{"type": "object"},
				}},
			}
		case "tools/call":
			seenCall = true
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "observed-ok"}},
			}
		default:
			http.Error(w, "unknown method "+req.Method, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, "browser", srv.URL, nil, false)
	if err != nil {
		t.Fatalf("New(modern): %v", err)
	}
	defer c.Close()

	if !c.isModern() || c.currentProtocol() != protocolVersionModern {
		t.Fatalf("expected modern 2026-07-28 negotiation, got modern=%v protocol=%q", c.isModern(), c.currentProtocol())
	}
	tools, err := c.Tools(ctx)
	if err != nil || len(tools) != 1 {
		t.Fatalf("Tools: len=%d err=%v", len(tools), err)
	}
	res, err := tools[0].InvokableRun(ctx, &schema.ToolArgument{Text: `{}`})
	if err != nil || einotools.ToolResultText(res) != "observed-ok" {
		t.Fatalf("call failed: res=%q err=%v", einotools.ToolResultText(res), err)
	}
	if !seenDiscover || !seenList || !seenCall {
		t.Fatalf("missing modern calls: discover=%v list=%v call=%v", seenDiscover, seenList, seenCall)
	}
}

func TestHTTPClientFallsBackToLegacy2025WithoutTrippingBreaker(t *testing.T) {
	var initialized bool
	var lastVersionHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastVersionHeader = r.Header.Get("MCP-Protocol-Version")
		var req struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "server/discover":
			// Strict legacy server rejects 2026-07-28 with HTTP 400.
			http.Error(w, "Initialize an MCP session first", http.StatusBadRequest)
			return
		case "initialize":
			if req.Params["protocolVersion"] != protocolVersion {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32022, "message": "only 2025-06-18 supported"},
				})
				return
			}
			initialized = true
			w.Header().Set("Mcp-Session-Id", "sess-legacy-1")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			if !initialized {
				http.Error(w, "not initialized", http.StatusBadRequest)
				return
			}
			if _, hasMeta := req.Params["_meta"]; hasMeta {
				http.Error(w, "legacy server rejects modern _meta", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "legacy-ok"}}},
			})
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, "legacy-srv", srv.URL, nil, false)
	if err != nil {
		t.Fatalf("New(legacy fallback): %v", err)
	}
	defer c.Close()

	if c.isModern() || c.currentProtocol() != protocolVersion {
		t.Fatalf("expected legacy 2025-06-18 fallback, got modern=%v protocol=%q", c.isModern(), c.currentProtocol())
	}
	out, err := c.Call(ctx, "ping", map[string]any{"k": "v"})
	if err != nil || out != "legacy-ok" {
		t.Fatalf("legacy Call() = (%q, %v)", out, err)
	}
	if lastVersionHeader != protocolVersion {
		t.Fatalf("expected negotiated MCP-Protocol-Version %q, got %q", protocolVersion, lastVersionHeader)
	}
}

// TestHelperMCPStdioModern2026Server speaks strict MCP 2026-07-28 over stdio.
func TestHelperMCPStdioModern2026Server(t *testing.T) {
	if os.Getenv("ARTEX_TEST_MCP_STDIO_2026") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		var req struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal([]byte(line), &req) != nil || req.ID == 0 {
			continue
		}
		meta, _ := req.Params["_meta"].(map[string]any)
		if meta == nil || meta["io.modelcontextprotocol/protocolVersion"] != protocolVersionModern {
			b, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32022, "message": "require 2026-07-28 _meta"},
			})
			fmt.Fprintln(os.Stdout, string(b))
			continue
		}
		var result any
		switch req.Method {
		case "server/discover":
			result = map[string]any{
				"supportedVersions": []string{protocolVersionModern},
				"_meta": map[string]any{
					"io.modelcontextprotocol/serverInfo": map[string]any{"name": "stealthcdp", "version": "0.7.0"},
				},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{{
					"name":        "echo26",
					"description": "modern echo",
					"inputSchema": map[string]any{"type": "object"},
				}},
			}
		case "tools/call":
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "modern-stdio-ok"}},
			}
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		fmt.Fprintln(os.Stdout, string(b))
	}
	os.Exit(0)
}

func TestStdioClientModern2026HandshakeListAndCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cl, err := NewStdio(ctx, "browser", os.Args[0], map[string]string{"ARTEX_TEST_MCP_STDIO_2026": "1"},
		"-test.run=^TestHelperMCPStdioModern2026Server$")
	if err != nil {
		t.Fatalf("NewStdio(2026): %v", err)
	}
	defer cl.Close()

	if !cl.modern || cl.protocol != protocolVersionModern {
		t.Fatalf("expected modern stdio 2026-07-28, got modern=%v protocol=%q", cl.modern, cl.protocol)
	}
	ts, err := cl.Tools(ctx)
	if err != nil || len(ts) != 1 {
		t.Fatalf("Tools: len=%d err=%v", len(ts), err)
	}
	res, err := ts[0].InvokableRun(ctx, &schema.ToolArgument{Text: `{}`})
	if err != nil || einotools.ToolResultText(res) != "modern-stdio-ok" {
		t.Fatalf("call out=%q err=%v", einotools.ToolResultText(res), err)
	}
}

package mcphttp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
)

// TestHelperMCPStdioServer acts as a minimal stdio MCP JSON-RPC 2.0 server when
// ARTEX_TEST_MCP_STDIO=1 is set in the subprocess environment.
func TestHelperMCPStdioServer(t *testing.T) {
	if os.Getenv("ARTEX_TEST_MCP_STDIO") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal([]byte(line), &req) != nil {
			continue
		}
		if req.ID == 0 {
			continue // notification
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{{
					"name":        "ping",
					"description": "echo message",
					"inputSchema": map[string]any{
						"type":       "object",
						"properties": map[string]any{"msg": map[string]any{"type": "string"}},
					},
				}},
			}
		case "tools/call":
			var p struct {
				Arguments struct {
					Msg string `json:"msg"`
				} `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "pong:" + p.Arguments.Msg}},
			}
		}
		resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		fmt.Fprintln(os.Stdout, string(resp))
	}
	os.Exit(0)
}

func TestStdioClientHandshakeListAndCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cl, err := NewStdio(ctx, "demo", os.Args[0], map[string]string{"ARTEX_TEST_MCP_STDIO": "1"}, "-test.run=^TestHelperMCPStdioServer$")
	if err != nil {
		t.Fatalf("NewStdio: %v", err)
	}
	defer cl.Close()

	ts, err := cl.Tools(ctx)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if len(ts) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(ts))
	}
	info, err := ts[0].Info(ctx)
	if err != nil || info.Name != "mcp__demo__ping" {
		t.Fatalf("info=%+v err=%v", info, err)
	}
	out, err := ts[0].InvokableRun(ctx, &schema.ToolArgument{Text: `{"msg":"hello"}`})
	if err != nil || einotools.ToolResultText(out) != "pong:hello" {
		t.Fatalf("call out=%q err=%v", einotools.ToolResultText(out), err)
	}
}

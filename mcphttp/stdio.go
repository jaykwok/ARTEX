package mcphttp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"

	einotools "github.com/jaykwok/artex/internal/einoruntime/tools"
	"github.com/jaykwok/artex/internal/tooloutput"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// StdioClient speaks MCP JSON-RPC 2.0 over newline-delimited stdin/stdout to a
// local subprocess.
type StdioClient struct {
	server string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	cancel context.CancelFunc

	mu       sync.Mutex
	nextID   int
	pending  map[int]chan *rpcResponse
	done     chan struct{}
	readErr  error
	modern   bool
	protocol string
}

// NewStdio starts a local MCP server subprocess and completes the MCP
// initialize handshake.
func NewStdio(ctx context.Context, server, command string, env map[string]string, args ...string) (*StdioClient, error) {
	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, command, args...)
	if len(env) > 0 {
		e := append([]string{}, os.Environ()...)
		for k, v := range env {
			e = append(e, k+"="+v)
		}
		cmd.Env = e
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("mcp stdio %s start: %w", server, err)
	}

	c := &StdioClient{
		server:  server,
		cmd:     cmd,
		stdin:   stdin,
		cancel:  cancel,
		pending: map[int]chan *rpcResponse{},
		done:    make(chan struct{}),
	}
	go c.readLoop(stdout)

	if err := c.initialize(ctx); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *StdioClient) readLoop(r io.Reader) {
	defer close(c.done)
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimSpace(line)
		if line != "" && strings.HasPrefix(line, "{") {
			var resp rpcResponse
			if json.Unmarshal([]byte(line), &resp) == nil && resp.ID > 0 {
				c.mu.Lock()
				ch := c.pending[resp.ID]
				delete(c.pending, resp.ID)
				c.mu.Unlock()
				if ch != nil {
					ch <- &resp
				}
			}
		}
		if err != nil {
			c.mu.Lock()
			if err != io.EOF {
				c.readErr = err
			}
			for id, ch := range c.pending {
				delete(c.pending, id)
				close(ch)
			}
			c.mu.Unlock()
			return
		}
	}
}

func (c *StdioClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	modern := c.modern
	c.mu.Unlock()
	if modern {
		params = withModernMeta(params)
	}
	return c.callRaw(ctx, method, params)
}

func (c *StdioClient) callRaw(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan *rpcResponse, 1)
	c.pending[id] = ch
	reqBytes, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err == nil {
		reqBytes = append(reqBytes, '\n')
		_, err = c.stdin.Write(reqBytes)
	}
	if err != nil {
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}
	c.mu.Unlock()

	select {
	case resp, ok := <-ch:
		if !ok || resp == nil {
			c.mu.Lock()
			re := c.readErr
			c.mu.Unlock()
			if re != nil {
				return nil, fmt.Errorf("mcp stdio %s closed: %w", c.server, re)
			}
			return nil, fmt.Errorf("mcp stdio %s closed", c.server)
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *StdioClient) notify(method string, params any) {
	b, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.stdin.Write(append(b, '\n'))
}

func (c *StdioClient) initialize(ctx context.Context) error {
	// Probe MCP 2026-07-28 first (stateless server/discover + per-request _meta).
	if raw, err := c.callRaw(ctx, "server/discover", withModernMeta(nil)); err == nil && isValidDiscoverResult(raw) {
		c.mu.Lock()
		c.modern = true
		c.protocol = protocolVersionModern
		c.mu.Unlock()
		return nil
	}

	// Fallback to stateful 2025-11-25 → 2025-06-18 initialize handshake.
	var initErr error
	for _, ver := range []string{protocolVersionLegacy2025Nov, protocolVersion} {
		raw, err := c.callRaw(ctx, "initialize", map[string]any{
			"protocolVersion": ver,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": mcpClientName, "version": mcpClientVersion},
		})
		if err == nil {
			c.mu.Lock()
			c.modern = false
			c.protocol = parseNegotiatedProtocol(raw, ver)
			c.mu.Unlock()
			c.notify("notifications/initialized", map[string]any{})
			return nil
		}
		initErr = err
	}
	return fmt.Errorf("mcp stdio %s initialize: %w", c.server, initErr)
}

// Close shuts down the MCP subprocess.
func (c *StdioClient) Close() error {
	if c == nil {
		return nil
	}
	_ = c.stdin.Close()
	c.cancel()
	<-c.done
	if c.cmd != nil {
		_ = c.cmd.Wait()
	}
	return nil
}

// Tools lists tools from the stdio MCP server as native Eino EnhancedInvokableTools.
func (c *StdioClient) Tools(ctx context.Context) ([]einotool.EnhancedInvokableTool, error) {
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make([]einotool.EnhancedInvokableTool, 0, len(parsed.Tools))
	for _, t := range parsed.Tools {
		toolName := t.Name
		fullName := ToolName(c.server, toolName)
		desc := t.Description
		sc := t.InputSchema
		if sc == nil {
			sc = map[string]any{"type": "object"}
		}
		out = append(out, einotools.NewEnhancedFuncTool(
			fullName,
			desc,
			sc,
			false,
			false,
			func(ctx context.Context, argsJSON string) (*schema.ToolResult, error) {
				var args any = map[string]any{}
				if strings.TrimSpace(argsJSON) != "" {
					if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
						return einotools.ToolResultFromText("Error: " + err.Error()), nil
					}
				}
				resRaw, err := c.call(ctx, "tools/call", map[string]any{
					"name":      toolName,
					"arguments": args,
				})
				if err != nil {
					return einotools.ToolResultFromText(tooloutput.Capture(ctx, "Error: "+err.Error())), nil
				}
				return parseMCPToolResult(ctx, fullName, resRaw), nil
			},
		))
	}
	return out, nil
}

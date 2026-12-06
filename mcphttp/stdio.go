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

	einomodel "github.com/Autumn-27/artex/internal/einoruntime/model"
	"github.com/Autumn-27/artex/internal/tooloutput"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// StdioClient speaks MCP JSON-RPC 2.0 over newline-delimited stdin/stdout to a
// local subprocess, replacing norma/mcp.NewStdioClient.
type StdioClient struct {
	server string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	cancel context.CancelFunc

	mu      sync.Mutex
	nextID  int
	pending map[int]chan *rpcResponse
	done    chan struct{}
	readErr error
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
	_, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "artex", "version": "1.0"},
	})
	if err != nil {
		return fmt.Errorf("mcp stdio %s initialize: %w", c.server, err)
	}
	c.notify("notifications/initialized", map[string]any{})
	return nil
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

// Tools lists tools from the stdio MCP server as native Eino InvokableTools.
func (c *StdioClient) Tools(ctx context.Context) ([]einotool.InvokableTool, error) {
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
	out := make([]einotool.InvokableTool, 0, len(parsed.Tools))
	for _, t := range parsed.Tools {
		toolName := t.Name
		fullName := ToolName(c.server, toolName)
		desc := t.Description
		sc := t.InputSchema
		out = append(out, &einoMCPTool{
			fullName: fullName,
			desc:     desc,
			schema:   sc,
			invoke: func(ctx context.Context, argsJSON string) (string, error) {
				var args any = map[string]any{}
				if strings.TrimSpace(argsJSON) != "" {
					if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
						return "Error: " + err.Error(), nil
					}
				}
				resRaw, err := c.call(ctx, "tools/call", map[string]any{
					"name":      toolName,
					"arguments": args,
				})
				if err != nil {
					return tooloutput.Capture(ctx, "Error: "+err.Error()), nil
				}
				return tooloutput.Capture(ctx, flattenMCPCallResult(resRaw)), nil
			},
		})
	}
	return out, nil
}

type einoMCPTool struct {
	fullName string
	desc     string
	schema   map[string]any
	invoke   func(ctx context.Context, argsJSON string) (string, error)
}

func (t *einoMCPTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return einomodel.ToolInfoFromMap(t.fullName, t.desc, t.schema)
}

func (t *einoMCPTool) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...einotool.Option) (string, error) {
	return t.invoke(ctx, argumentsInJSON)
}

func flattenMCPCallResult(raw json.RawMessage) string {
	var parsed struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return string(raw)
	}
	var parts []string
	for _, c := range parsed.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	out := strings.Join(parts, "\n")
	if out == "" {
		out = "(no output)"
	}
	if parsed.IsError && !strings.HasPrefix(out, "Error:") {
		return "Error: " + out
	}
	return out
}

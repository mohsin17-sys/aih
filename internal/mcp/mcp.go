// Package mcp implements a minimal Model Context Protocol (MCP) client over
// stdio: initialize handshake, tools/list discovery, tools/call execution.
// Every discovered tool is exposed to the agent loop as a ToolHandler named
// mcp_<server>_<tool>, and every server process is torn down on shutdown.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"aiharness/config"
	"aiharness/internal/agent"
)

const protocolVersion = "2024-11-05"

// Registry holds every connected MCP server.
type Registry struct {
	cfg     map[string]config.MCPServerCfg
	mu      sync.Mutex
	clients []*Client
	tools   map[string]*agent.ToolHandler
}

func NewRegistry(servers map[string]config.MCPServerCfg) *Registry {
	return &Registry{cfg: servers, tools: map[string]*agent.ToolHandler{}}
}

// ConnectAll starts every enabled server, handshakes, and discovers tools.
// Individual server failures are collected and returned together — the
// agent still runs with its built-in tools and whatever servers did start.
func (r *Registry) ConnectAll() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools = map[string]*agent.ToolHandler{}
	var problems []string
	for name, cfg := range r.cfg {
		if !cfg.Enabled || cfg.Command == "" {
			continue
		}
		c, err := connect(name, cfg)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		r.clients = append(r.clients, c)
		for _, t := range c.tools {
			r.tools[t.Name] = t
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("mcp servers failed to start: %s", strings.Join(problems, "; "))
	}
	return nil
}

// Tools returns the handlers discovered from all connected servers.
func (r *Registry) Tools() map[string]*agent.ToolHandler {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]*agent.ToolHandler, len(r.tools))
	for k, v := range r.tools {
		out[k] = v
	}
	return out
}

// Count returns how many MCP tools were discovered.
func (r *Registry) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.tools)
}

// CloseAll terminates every server process this registry spawned.
// Idempotent; called from Agent.Shutdown on every exit path.
func (r *Registry) CloseAll() {
	r.mu.Lock()
	clients := r.clients
	r.clients = nil
	r.mu.Unlock()
	for _, c := range clients {
		c.close()
	}
}

// Client is one MCP server process speaking newline-delimited JSON-RPC.
type Client struct {
	name   string
	cfg    config.MCPServerCfg
	cmd    *exec.Cmd
	stdin  io_WriteCloser
	stdout *bufio.Reader
	lines  chan lineOrErr // sole consumer of c.stdout is the pump goroutine
	nextID int
	tools  []*agent.ToolHandler
}

// io_WriteCloser avoids importing io just for one interface.
type io_WriteCloser = interface {
	Write([]byte) (int, error)
}

type lineOrErr struct {
	line string
	err  error
}

func connect(name string, cfg config.MCPServerCfg) (*Client, error) {
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Env = append(os.Environ(), envList(cfg.Env)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	logPath := fmt.Sprintf("/tmp/friday-mcp-%s.log", name)
	lf, lerr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if lerr == nil {
		cmd.Stderr = lf
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", cfg.Command, err)
	}
	c := &Client{
		name:   name,
		cfg:    cfg,
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdout, 4*1024*1024),
		lines:  make(chan lineOrErr, 64),
	}
	go c.pump()
	if err := c.handshake(); err != nil {
		c.kill()
		return nil, err
	}
	if err := c.discoverTools(); err != nil {
		c.kill()
		return nil, err
	}
	return c, nil
}

// pump is the ONLY goroutine that reads the server's stdout. Lines are
// shipped to c.lines; if a consumer timed out earlier, buffered capacity
// absorbs the stragglers and nothing races.
func (c *Client) pump() {
	for {
		line, err := c.stdout.ReadString('\n')
		select {
		case c.lines <- lineOrErr{line, err}:
		default: // buffer full: drop oldest
			select {
			case <-c.lines:
			default:
			}
			select {
			case c.lines <- lineOrErr{line, err}:
			default:
			}
		}
		if err != nil {
			close(c.lines)
			return
		}
	}
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func (c *Client) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcNotify struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

// readResponse waits for the response with the given id, skipping
// notifications and unrelated messages. Fails on process death or timeout.
func (c *Client) readResponse(id int, timeout time.Duration) (*rpcResponse, error) {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	deadline := time.After(timeout)
	for {
		select {
		case le, ok := <-c.lines:
			if !ok {
				return nil, fmt.Errorf("server %s exited", c.name)
			}
			if le.err != nil {
				return nil, fmt.Errorf("server %s: %v", c.name, le.err)
			}
			line := strings.TrimSpace(le.line)
			if line == "" {
				continue
			}
			var probe struct {
				ID     *int   `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal([]byte(line), &probe) != nil {
				continue
			}
			if probe.ID == nil || *probe.ID != id {
				continue // notification or foreign id; skip
			}
			var resp rpcResponse
			if err := json.Unmarshal([]byte(line), &resp); err != nil {
				return nil, err
			}
			if resp.Error != nil {
				return nil, fmt.Errorf("rpc error %d: %s", resp.Error.Code, resp.Error.Message)
			}
			return &resp, nil
		case <-deadline:
			return nil, fmt.Errorf("timeout waiting for %s", c.name)
		}
	}
}

func (c *Client) handshake() error {
	c.nextID++
	if err := c.send(rpcRequest{
		JSONRPC: "2.0", ID: c.nextID, Method: "initialize",
		Params: map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "friday", "version": "0.3.0"},
		},
	}); err != nil {
		return err
	}
	if _, err := c.readResponse(c.nextID, 30*time.Second); err != nil {
		return err
	}
	return c.send(rpcNotify{JSONRPC: "2.0", Method: "notifications/initialized"})
}

type remoteTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

func (c *Client) discoverTools() error {
	c.nextID++
	if err := c.send(rpcRequest{JSONRPC: "2.0", ID: c.nextID, Method: "tools/list"}); err != nil {
		return err
	}
	resp, err := c.readResponse(c.nextID, 30*time.Second)
	if err != nil {
		return err
	}
	var out struct {
		Tools []remoteTool `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return err
	}
	for _, t := range out.Tools {
		c.tools = append(c.tools, c.wrapTool(t))
	}
	return nil
}

// sanitizeToolName keeps tool names lowercase and identifier-safe.
func sanitizeToolName(parts ...string) string {
	joined := strings.Join(parts, "_")
	var b strings.Builder
	for _, r := range strings.ToLower(joined) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		case r == '-', r == '.', r == ' ':
			b.WriteRune('_')
		}
	}
	return b.String()
}

// Tool-schema budgets. MCP servers (playwright, docker, godot, ...) ship
// huge descriptions; untrimmed they push the planner prompt past 40k tokens
// and local models truncate it, corrupting the tool list.
const (
	maxToolDesc  = 300
	maxParamDesc = 150
)

func (c *Client) wrapTool(t remoteTool) *agent.ToolHandler {
	fullName := sanitizeToolName("mcp", c.name, t.Name)
	desc := t.Description
	if desc == "" {
		desc = "MCP tool " + t.Name
	}
	desc = clip(desc, maxToolDesc)
	desc = fmt.Sprintf("[mcp:%s] %s", c.name, desc)
	callTimeout := time.Duration(c.cfg.TimeoutSeconds) * time.Second
	if callTimeout <= 0 {
		callTimeout = 300 * time.Second
	}
	params := map[string]any{}
	var required []string
	if len(t.InputSchema) > 0 {
		var schema struct {
			Properties map[string]any `json:"properties"`
			Required   []string       `json:"required"`
		}
		if json.Unmarshal(t.InputSchema, &schema) == nil {
			params = schema.Properties
			required = schema.Required
		}
	}
	trimParamDescriptions(params)
	return &agent.ToolHandler{
		Name:        fullName,
		Description: desc,
		Parameters:  params,
		Required:    required,
		Sensitive:   c.cfg.Approve, // default true: MCP tools are arbitrary
		Run: func(tc agent.ToolContext, args map[string]any) (string, error) {
			return c.call(t.Name, args, callTimeout)
		},
	}
}

// trimParamDescriptions shortens "description" strings inside a tool's
// parameter properties (recursively for nested objects) in place.
func trimParamDescriptions(props map[string]any) {
	for _, v := range props {
		prop, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if d, ok := prop["description"].(string); ok {
			prop["description"] = clip(d, maxParamDesc)
		}
		if nested, ok := prop["items"].(map[string]any); ok {
			if inner, ok := nested["properties"].(map[string]any); ok {
				trimParamDescriptions(inner)
			}
		}
		if inner, ok := prop["properties"].(map[string]any); ok {
			trimParamDescriptions(inner)
		}
	}
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

type callResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func (c *Client) call(tool string, args map[string]any, timeout time.Duration) (string, error) {
	c.nextID++
	if err := c.send(rpcRequest{
		JSONRPC: "2.0", ID: c.nextID, Method: "tools/call",
		Params: map[string]any{"name": tool, "arguments": args},
	}); err != nil {
		return "", err
	}
	resp, err := c.readResponse(c.nextID, timeout)
	if err != nil {
		return "", err
	}
	var res callResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		return "", err
	}
	var texts []string
	for _, part := range res.Content {
		if part.Type == "text" || part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	out := strings.Join(texts, "\n")
	if res.IsError {
		return "", fmt.Errorf("mcp %s: %s", tool, firstLine(out))
	}
	if out == "" {
		out = "(ok — empty result)"
	}
	return out, nil
}

func (c *Client) close() {
	c.kill()
}

func (c *Client) kill() {
	if c.cmd == nil || c.cmd.Process == nil {
		return
	}
	syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
	done := make(chan struct{})
	go func() { c.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

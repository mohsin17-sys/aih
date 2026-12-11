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
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"aiharness/config"
	"aiharness/internal/agent"
)

const protocolVersion = "2024-11-05"

// Registry holds every configured MCP server. Servers start LAZILY: a
// gateway exists for every enabled server in the config, but the process
// is spawned, handshaked and discovered only on the first call (see
// EnsureConnected). This keeps launch fast and idle processes at zero.
type Registry struct {
	cfg map[string]config.MCPServerCfg
	mu  sync.Mutex
	// clients is the live server list; byServer indexes each server's
	// tools by their ORIGINAL tool name for gateway routing.
	clients  []*Client
	byServer map[string]map[string]*agent.ToolHandler
	started  map[string]bool
	failed   map[string]string // server -> last start error
	count    int
}

func NewRegistry(servers map[string]config.MCPServerCfg) *Registry {
	return &Registry{
		cfg:      servers,
		byServer: map[string]map[string]*agent.ToolHandler{},
		started:  map[string]bool{},
		failed:   map[string]string{},
	}
}

// EnsureConnected starts one server if it is not running yet. Safe to call
// concurrently; the first caller wins, the rest wait and reuse.
func (r *Registry) EnsureConnected(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started[name] {
		return nil
	}
	cfg, ok := r.cfg[name]
	if !ok {
		return fmt.Errorf("unknown server %q", name)
	}
	if !cfg.Enabled || cfg.Command == "" {
		return fmt.Errorf("server %q is disabled in config", name)
	}
	c, err := connect(name, cfg)
	if err != nil {
		r.failed[name] = err.Error()
		return fmt.Errorf("start %s: %w", name, err)
	}
	r.clients = append(r.clients, c)
	r.byServer[name] = c.byTool
	r.count += len(c.byTool)
	r.started[name] = true
	delete(r.failed, name)
	return nil
}

// ConnectAll starts every enabled server eagerly. Kept for compatibility
// and diagnostics; normal launches use lazy start and never call this.
// Individual server failures are collected and returned together.
func (r *Registry) ConnectAll() error {
	var problems []string
	for name, cfg := range r.cfg {
		if !cfg.Enabled || cfg.Command == "" {
			continue
		}
		if err := r.EnsureConnected(name); err != nil {
			problems = append(problems, err.Error())
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("mcp servers failed to start: %s", strings.Join(problems, "; "))
	}
	return nil
}

// Status renders one line per configured server for the mcp_status tool.
func (r *Registry) Status() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.cfg))
	for n := range r.cfg {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		switch {
		case r.started[n]:
			fmt.Fprintf(&b, "%s: running (%d tools)\n", n, len(r.byServer[n]))
		case r.failed[n] != "":
			fmt.Fprintf(&b, "%s: FAILED — %s\n", n, r.failed[n])
		default:
			if r.cfg[n].Enabled {
				fmt.Fprintf(&b, "%s: not started yet (lazy — starts on first call)\n", n)
			} else {
				fmt.Fprintf(&b, "%s: disabled in config\n", n)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// Gateways returns ONE ToolHandler per ENABLED server (whether or not it
// has been started yet — servers connect lazily on first call). Each
// gateway takes {tool, arguments} and routes to that server's tool. This
// keeps the planner prompt small (~one entry per server instead of one per
// tool) — with 11 servers exposing ~190 tools, per-tool registration alone
// exceeds most local models' context windows.
func (r *Registry) Gateways() map[string]*agent.ToolHandler {
	// Snapshot the enabled servers under the lock, then build gateways
	// WITHOUT it: gatewayDesc re-locks to read live tools, and sync.Mutex
	// is not reentrant — calling it under this lock deadlocks at startup.
	type entry struct {
		name string
		cfg  config.MCPServerCfg
	}
	r.mu.Lock()
	var entries []entry
	for name, cfg := range r.cfg {
		if !cfg.Enabled || cfg.Command == "" {
			continue
		}
		entries = append(entries, entry{name: name, cfg: cfg})
	}
	r.mu.Unlock()

	out := map[string]*agent.ToolHandler{}
	for _, e := range entries {
		out[gatewayName(e.name)] = gatewayTool(r, e.name, e.cfg)
	}
	return out
}

func gatewayName(server string) string {
	return sanitizeToolName("mcp", server)
}

func gatewayTool(r *Registry, server string, cfg config.MCPServerCfg) *agent.ToolHandler {
	callTimeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if callTimeout <= 0 {
		callTimeout = 300 * time.Second
	}
	approve := cfg.Approve
	return &agent.ToolHandler{
		Name:        gatewayName(server),
		Description: clip(gatewayDesc(r, server), 1400),
		Parameters: map[string]any{
			"tool":      map[string]any{"type": "string", "description": "Tool name (without the mcp_<server>_ prefix)"},
			"arguments": map[string]any{"type": "object", "description": "Arguments object for that tool"},
		},
		Required:  []string{"tool"},
		Sensitive: approve,
		Run: func(tc agent.ToolContext, args map[string]any) (string, error) {
			toolName, _ := args["tool"].(string)
			if toolName == "" {
				return "", fmt.Errorf("tool is required")
			}
			// Lazy start: first call spawns the server, handshakes and
			// discovers tools; later calls reuse the live process.
			if err := r.EnsureConnected(server); err != nil {
				return "", fmt.Errorf("%v (call mcp_status for details)", err)
			}
			handler, ok := r.lookup(server, "mcp_"+server+"_"+sanitizeToolName(toolName))
			if !ok {
				// tolerate exact names that are already fully qualified
				handler, ok = r.lookup(server, sanitizeToolName(toolName))
			}
			if !ok {
				return "", fmt.Errorf("unknown tool %q on server %q; call mcp_list_tools to see valid names", toolName, server)
			}
			callArgs, _ := args["arguments"].(map[string]any)
			if callArgs == nil {
				callArgs = map[string]any{}
			}
			return handler.Run(tc, callArgs)
		},
	}
}

// gatewayDesc builds the gateway description from live tools when the
// server is already running, or a lazy-start notice when it is not.
func gatewayDesc(r *Registry, server string) string {
	r.mu.Lock()
	tools := r.byServer[server]
	r.mu.Unlock()
	if len(tools) > 0 {
		names := make([]string, 0, len(tools))
		for n := range tools {
			names = append(names, strings.TrimPrefix(n, "mcp_"+server+"_"))
		}
		sort.Strings(names)
		return fmt.Sprintf("[mcp:%s] Run a tool on the %s MCP server. Available tools: %s. "+
			"Call mcp_list_tools with this server name first if you need a tool's exact parameters.",
			server, server, strings.Join(names, ", "))
	}
	return fmt.Sprintf("[mcp:%s] Run a tool on the %s MCP server. The server starts on first use "+
		"(first call is slower). Call mcp_list_tools with this server name to see its tools "+
		"and their exact parameters.", server, server)
}

// lookup finds a tool handler by original name on one server.
func (r *Registry) lookup(server, name string) (*agent.ToolHandler, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tools, ok := r.byServer[server]
	if !ok {
		return nil, false
	}
	h, ok := tools[name]
	return h, ok
}

// Tools returns every discovered handler keyed by its full name
// (mcp_<server>_<tool>). Diagnostic use — the agent sees gateways instead.
func (r *Registry) Tools() map[string]*agent.ToolHandler {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]*agent.ToolHandler)
	for _, tools := range r.byServer {
		for k, v := range tools {
			out[k] = v
		}
	}
	return out
}

// ServerToolNames returns the original tool names for one server.
func (r *Registry) ServerToolNames(server string) ([]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tools, ok := r.byServer[server]
	if !ok {
		return nil, false
	}
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, strings.TrimPrefix(name, "mcp_"+server+"_"))
	}
	sort.Strings(names)
	return names, true
}

// LookupTool routes one original tool name to its handler.
func (r *Registry) LookupTool(server, tool string) (*agent.ToolHandler, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tools, ok := r.byServer[server]
	if !ok {
		return nil, false
	}
	h, ok := tools["mcp_"+server+"_"+sanitizeToolName(tool)]
	return h, ok
}

// Count returns how many MCP tools were discovered.
func (r *Registry) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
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
	byTool map[string]*agent.ToolHandler // original tool name -> handler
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
		byTool: map[string]*agent.ToolHandler{},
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
		h := c.wrapTool(t)
		c.tools = append(c.tools, h)
		c.byTool[t.Name] = h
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

// Tool-schema budgets. MCP servers (godot, playwright, docker, ...) ship
// enormous schemas — untrimmed the planner prompt passes 48k tokens, and a
// context-truncated tool list corrupts the model's view (it answers with
// nothing). Compaction is progressive and hard-bounded per tool.
const (
	maxToolDesc   = 240
	maxParamDesc  = 100
	maxProperties = 10
	// schemaBudget caps one tool's serialized parameter schema.
	schemaBudget = 700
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
	compactSchema(params, required)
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

// compactSchema shrinks a tool's parameter schema in place until it fits
// schemaBudget. Degradation order: trim descriptions, flatten nested
// schemas, drop optional properties, cap enums, keep required only. The
// final fallback guarantees the budget unconditionally.
func compactSchema(props map[string]any, required []string) {
	if props == nil {
		return
	}
	trimValues(props, maxParamDesc)
	limitProperties(props, required, maxProperties*2)
	if schemaSize(props) <= schemaBudget {
		return
	}
	flattenNested(props)
	capEnums(props, 8)
	if schemaSize(props) <= schemaBudget {
		return
	}
	stripDescriptions(props)
	if schemaSize(props) <= schemaBudget {
		return
	}
	keep := propertySet(required)
	keepRequiredOnly(props, keep)
	capEnums(props, 4)
	if schemaSize(props) <= schemaBudget {
		return
	}
	limitProperties(props, required, maxProperties)
	if schemaSize(props) <= schemaBudget {
		return
	}
	// hard fallback: schema stays unreadable no matter what — keep the
	// required key names and let the model ask via a plain string
	var req []string
	for _, r := range required {
		req = append(req, r)
	}
	for k := range props {
		delete(props, k)
	}
	if len(req) == 0 {
		props["_note"] = map[string]any{
			"type":        "string",
			"description": "schema too large to include; pass the arguments you know are needed",
		}
	} else {
		props["_keys"] = map[string]any{
			"type":        "string",
			"description": "JSON object with these keys: " + strings.Join(req, ", "),
		}
	}
}

// capEnums truncates enum arrays to their first n values.
func capEnums(props map[string]any, n int) {
	for _, v := range props {
		prop, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if e, ok := prop["enum"].([]any); ok && len(e) > n {
			prop["enum"] = append(e[:n:n], fmt.Sprintf("…+%d more", len(e)-n))
		}
		if nested, ok := prop["properties"].(map[string]any); ok {
			capEnums(nested, n)
		}
	}
}

// trimValues shortens description strings anywhere in the schema.
func trimValues(props map[string]any, n int) {
	for _, v := range props {
		prop, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if d, ok := prop["description"].(string); ok {
			prop["description"] = clip(d, n)
		}
		if nested, ok := prop["properties"].(map[string]any); ok {
			trimValues(nested, n)
		}
	}
}

// flattenNested replaces array/object sub-schemas with bare types; nested
// trees are the single biggest source of schema bloat.
func flattenNested(props map[string]any) {
	for _, v := range props {
		prop, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if it, ok := prop["items"].(map[string]any); ok {
			typ, _ := it["type"].(string)
			if typ == "" {
				typ = "any"
			}
			prop["items"] = map[string]any{"type": typ}
		}
		if _, ok := prop["properties"]; ok {
			delete(prop, "properties")
			prop["type"] = "object"
			prop["description"] = "object (use required keys only)"
		}
	}
}

// limitProperties keeps at most n properties, preferring required ones.
func limitProperties(props map[string]any, required []string, n int) {
	if len(props) <= n {
		return
	}
	keep := propertySet(required)
	for k := range props {
		if len(keep) >= n {
			break
		}
		keep[k] = true
	}
	for k := range props {
		if !keep[k] {
			delete(props, k)
		}
	}
}

func propertySet(required []string) map[string]bool {
	keep := map[string]bool{}
	for _, r := range required {
		keep[r] = true
	}
	return keep
}

// stripDescriptions removes description keys recursively.
func stripDescriptions(props map[string]any) {
	for _, v := range props {
		if prop, ok := v.(map[string]any); ok {
			delete(prop, "description")
			if nested, ok := prop["properties"].(map[string]any); ok {
				stripDescriptions(nested)
			}
		}
	}
}

// keepRequiredOnly reduces every property to bare type information.
func keepRequiredOnly(props map[string]any, keep map[string]bool) {
	for k, v := range props {
		prop, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if !keep[k] {
			typ, _ := prop["type"].(string)
			props[k] = map[string]any{"type": typ}
			continue
		}
		for key := range prop {
			switch key {
			case "type", "enum", "required":
			default:
				delete(prop, key)
			}
		}
	}
}

func schemaSize(props map[string]any) int {
	b, _ := json.Marshal(props)
	return len(b)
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

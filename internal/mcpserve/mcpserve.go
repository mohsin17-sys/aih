// Package mcpserve exposes FRIDAY as a Model Context Protocol server over
// stdio, so other agents (Claude, Vibe, ...) can delegate tasks to it:
//
//	friday mcp-serve
//
// Tools:
//   - friday_task   — run one autonomous agent task in a directory
//   - friday_status — report models, backends, and registered tools
//
// GPU lifecycle: local backends start on demand for a task and are stopped
// again after idle_release_minutes without work (default 5), so the GPU
// frees up while the host agent sits idle.
package mcpserve

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"aiharness/config"
	"aiharness/internal/agent"
	"aiharness/internal/app"
	"aiharness/internal/backends"
	"aiharness/internal/providers"
)

// idleReleaseDefault is how long backends stay up after the last task.
const idleReleaseDefault = 5 * time.Minute

type Server struct {
	cfg *config.Config

	mu        sync.Mutex
	lastUsed  time.Time
	running   bool
	current   *backends.Manager
	backendMx sync.Mutex // serializes tasks

	stopCh chan struct{}
}

func New(cfg *config.Config) *Server {
	return &Server{cfg: cfg, stopCh: make(chan struct{})}
}

// Run serves until stdin closes or a termination signal arrives.
func (s *Server) Run() error {
	// external kill must still release spawned backends
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sigs
		s.shutdown()
		os.Exit(1)
	}()

	// idle reaper: release GPU backends when nothing has run for a while
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopCh:
				return
			case <-ticker.C:
				s.mu.Lock()
				idle := time.Since(s.lastUsed)
				running := s.running
				s.mu.Unlock()
				if running && idle > s.idleTimeout() {
					s.stopBackends()
				}
			}
		}
	}()
	s.lastUsed = time.Now()

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1024*1024), 4*1024*1024)
	out := bufio.NewWriter(os.Stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		resp := s.handle(line)
		if resp == nil {
			continue // notification
		}
		b, _ := json.Marshal(resp)
		out.Write(b)
		out.WriteByte('\n')
		out.Flush()
	}
	// parent went away — release everything
	s.shutdown()
	return nil
}

func (s *Server) idleTimeout() time.Duration {
	if s.cfg.Backends.IdleReleaseMinutes > 0 {
		return time.Duration(s.cfg.Backends.IdleReleaseMinutes) * time.Minute
	}
	return idleReleaseDefault
}

// ensureBackends (re)starts the local model servers before a task.
func (s *Server) ensureBackends() error {
	s.mu.Lock()
	s.lastUsed = time.Now()
	running := s.running
	s.mu.Unlock()
	if running {
		return nil
	}
	bm := backends.New(s.cfg.Backends)
	if err := bm.Start(); err != nil {
		return err
	}
	s.mu.Lock()
	s.current = bm
	s.running = true
	s.mu.Unlock()
	return nil
}

func (s *Server) stopBackends() {
	s.mu.Lock()
	bm := s.current
	s.current = nil
	s.running = false
	s.mu.Unlock()
	if bm != nil {
		bm.Stop()
	}
}

func (s *Server) shutdown() {
	closeOnce.Do(s.stopBackends)
}

var closeOnce sync.Once

// ---- JSON-RPC plumbing ----

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int            `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type response struct {
	JSONRPC string  `json:"jsonrpc"`
	ID      *int    `json:"id,omitempty"`
	Result  any     `json:"result,omitempty"`
	Error   *rpcErr `json:"error,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *Server) handle(line string) *response {
	var req request
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		return &response{JSONRPC: "2.0", Error: &rpcErr{Code: -32700, Message: "parse error"}}
	}
	if req.ID == nil {
		return nil // notification (e.g. notifications/initialized)
	}
	switch req.Method {
	case "initialize":
		return &response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "friday", "version": "0.3.0"},
		}}
	case "tools/list":
		return &response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": toolDefs()}}
	case "tools/call":
		res := s.callTool(req.Params)
		return &response{JSONRPC: "2.0", ID: req.ID, Result: res}
	case "ping":
		return &response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	default:
		return &response{JSONRPC: "2.0", ID: req.ID, Error: &rpcErr{Code: -32601, Message: "method not found: " + req.Method}}
	}
}

func toolDefs() []map[string]any {
	return []map[string]any{
		{
			"name":        "friday_task",
			"description": "Run an autonomous FRIDAY agent task in a working directory. FRIDAY plans multi-step work, reads files, runs read-only shell commands, and answers. Writes and non-read-only commands are refused unless the FRIDAY safety config auto-approves them. Returns the final answer and the session audit file path.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task":      map[string]any{"type": "string", "description": "Complete, self-contained task description"},
					"cwd":       map[string]any{"type": "string", "description": "Working directory (absolute); defaults to the directory friday was started in"},
					"max_steps": map[string]any{"type": "integer", "description": "Maximum agent steps; default 40"},
				},
				"required": []string{"task"},
			},
		},
		{
			"name":        "friday_status",
			"description": "Report FRIDAY's configured models (main/fallback/editor), local backends, and delegation runners.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
}

func (s *Server) callTool(params json.RawMessage) map[string]any {
	var req struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &req); err != nil {
		return errResult("bad arguments")
	}
	switch req.Name {
	case "friday_status":
		return okResult(s.status())
	case "friday_task":
		var args struct {
			Task     string `json:"task"`
			CWD      string `json:"cwd"`
			MaxSteps int    `json:"max_steps"`
		}
		if err := json.Unmarshal(req.Arguments, &args); err != nil || strings.TrimSpace(args.Task) == "" {
			return errResult("argument 'task' is required")
		}
		out, err := s.runTask(args.Task, args.CWD, args.MaxSteps)
		if err != nil {
			return errResult(err.Error())
		}
		return okResult(out)
	default:
		return errResult("unknown tool: " + req.Name)
	}
}

// runTask executes one headless agent run, serially.
func (s *Server) runTask(task, cwd string, maxSteps int) (string, error) {
	s.backendMx.Lock()
	defer s.backendMx.Unlock()

	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(cwd) {
			return "", fmt.Errorf("cwd must be absolute")
		}
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return "", fmt.Errorf("cwd %q is not an accessible directory", cwd)
	}
	if maxSteps <= 0 {
		maxSteps = 40
	}
	if err := s.ensureBackends(); err != nil {
		return "", fmt.Errorf("backends: %v", err)
	}

	ag, err := app.NewAgent(cwd, nil)
	if err != nil {
		return "", err
	}
	defer ag.Shutdown()
	ag.Messages = append(ag.Messages, providers.Message{Role: "user", Content: task})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if err := ag.Run(ctx, maxSteps); err != nil {
		return "", err
	}
	final := ""
	for i := len(ag.Events) - 1; i >= 0; i-- {
		if ag.Events[i].Type == "assistant" {
			final = ag.Events[i].Content
			break
		}
	}
	sess := writeSession(cwd, ag)
	out := strings.TrimSpace(final)
	if out == "" {
		out = "(no final answer recorded)"
	}
	if sess != "" {
		out += "\n\nsession: " + sess
	}
	return out, nil
}

func writeSession(cwd string, ag *agent.Agent) string {
	sessDir := filepath.Join(cwd, ".aih", "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		return ""
	}
	f, err := os.Create(filepath.Join(sessDir, time.Now().Format("20060102-150405")+".jsonl"))
	if err != nil {
		return ""
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, ev := range ag.Events {
		enc.Encode(ev)
	}
	return f.Name()
}

func (s *Server) status() string {
	var b strings.Builder
	m := s.cfg.Models
	if m.Main.Model != "" {
		fmt.Fprintf(&b, "main:     %s (%s)\n", m.Main.Model, m.Main.BaseURL)
	}
	if s.cfg.FallbackEnabled() {
		fmt.Fprintf(&b, "fallback: %s (%s)\n", m.Fallback.Model, m.Fallback.BaseURL)
	}
	if e := s.cfg.EditorBaseURL(); e != "" {
		fmt.Fprintf(&b, "editor:   %s (%s)\n", s.cfg.EditorModel(), e)
	}
	if s.cfg.Backends.Enabled {
		fmt.Fprintf(&b, "backends: %d service(s), released after %s idle\n", len(s.cfg.Backends.Services), s.idleTimeout())
	}
	if len(s.cfg.Runners) > 0 {
		var names []string
		for n, r := range s.cfg.Runners {
			if r.Enabled {
				names = append(names, n)
			}
		}
		fmt.Fprintf(&b, "runners:  %s\n", strings.Join(names, ", "))
	}
	return strings.TrimSpace(b.String())
}

func okResult(text string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
	}
}

func errResult(msg string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
		"isError": true,
	}
}

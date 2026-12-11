// Package app constructs the agent identically for headless and TUI modes.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"aiharness/config"
	"aiharness/internal/agent"
	"aiharness/internal/backends"
	"aiharness/internal/mcp"
	"aiharness/internal/providers"
	"aiharness/internal/runners"
)

// NewAgent builds a fully-equipped Agent for the given working directory.
// approver: if non-nil, it is used for every write/command approval (the TUI
// passes an interactive y/n prompt). If nil, the config auto-approve policy
// applies (headless behavior, unchanged).
//
// The returned Agent owns every spawned process (local model backends, MCP
// servers). Callers MUST invoke ag.Shutdown on every exit path to release
// them — main.go and the TUI both wire this up, including signals.
func NewAgent(wd string, approver func(agent.ApprovalRequest) bool) (*agent.Agent, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}

	// ---- local model backends (GPU lifecycle) ----
	bm := backends.New(cfg.Backends)
	if err := bm.Start(); err != nil {
		return nil, err
	}

	// ---- planner: main model + optional fallback ----
	planner, err := buildPlanner(cfg)
	if err != nil {
		bm.Stop()
		return nil, err
	}

	tools := map[string]*agent.ToolHandler{
		"read_file":   agent.ReadFileTool(),
		"list_dir":    agent.ListDirTool(),
		"write_file":  agent.WriteFileTool(),
		"run_command": agent.RunCommandTool(),
	}
	if cfg.Jev.Enabled {
		tools["jev_route"] = agent.JevRouteTool()
	}
	if baseURL := cfg.EditorBaseURL(); baseURL != "" && cfg.EditorModel() != "" {
		editor := providers.NewOpenAI(
			cfg.EditorModel(), baseURL, cfg.EditorModel(), cfg.Models.Editor.Key(),
			time.Duration(maxInt(60, cfg.Models.Editor.TimeoutSeconds))*time.Second,
		)
		tools["generate_edit"] = agent.GenerateEditTool(editor)
	}

	// ---- MCP servers as gateway tools (lazy start) ----
	// 11 servers expose ~190 tools; registering each tool would blow past
	// local context windows. Each server gets ONE gateway tool; schemas are
	// fetched on demand via mcp_list_tools. No server process is spawned at
	// launch — a gateway's first call (or mcp_list_tools) starts it, which
	// keeps launch fast and idle processes at zero.
	registry := mcp.NewRegistry(cfg.MCP.Servers)
	tools["mcp_status"] = &agent.ToolHandler{
		Name:        "mcp_status",
		Description: "Reports the state of every configured MCP server: running, not started yet (lazy start), failed, or disabled. Call this if a gateway errors.",
		Parameters:  map[string]any{},
		Run: func(tc agent.ToolContext, args map[string]any) (string, error) {
			return registry.Status(), nil
		},
	}
	for name, gateway := range registry.Gateways() {
		tools[name] = gateway
	}
	tools["mcp_list_tools"] = listMCPToolsTool(registry)

	// ---- delegation runners (claude_run, vibe_run, agy_run, nvidia_run, subq_run) ----
	runnerTools := runners.Build(cfg.Runners)
	for name, handler := range runnerTools {
		tools[name] = handler
	}
	if len(runnerTools) > 0 {
		tools["delegate_parallel"] = delegateParallelTool(runnerTools)
	}

	shutdowns := []func(){registry.CloseAll, bm.Stop}
	ag := &agent.Agent{
		Planner:    planner,
		Preplan:    buildPreplan(cfg),
		Summarizer: buildPreplan(cfg),
		Tools:      tools,
		WorkDir:    wd,
		Messages:   []providers.Message{{Role: "system", Content: agent.SystemPrompt}},
		Shutdown: func() {
			for i := len(shutdowns) - 1; i >= 0; i-- {
				shutdowns[i]()
			}
		},
	}

	if approver != nil {
		ag.Approve = approver
	} else if cfg.Safety.AutoApproveAll {
		// Unattended headless runs: approve every sensitive call (runners,
		// MCP servers, writes, shell). The TUI never takes this path.
		ag.Approve = func(r agent.ApprovalRequest) bool { return true }
	} else {
		ag.Approve = func(r agent.ApprovalRequest) bool {
			return (r.Tool == "write_file" && cfg.Safety.AutoApproveWrite) ||
				(r.Tool == "run_command" && cfg.Safety.AutoApproveShell)
		}
	}

	// ---- watchers (hard rule): installed reviewers review the session
	// automatically. The loop schedules them (watch.go); each review is
	// read-only by instruction and a steer verdict is mandatory for the
	// main model. Tiers keep it cheap: the fast local model reviews every
	// cycle; cloud CLIs (claude_run, agy_run) confirm steers and join
	// trigger reviews.
	if h, ok := runnerTools["fast_run"]; ok {
		ag.Watchers = append(ag.Watchers, agent.Watcher{
			Name: "fast_run", Tier: "local",
			Ask: func(ctx context.Context, prompt string) (string, error) {
				return h.Run(agent.ToolContext{}, map[string]any{"prompt": prompt})
			},
		})
	}
	for _, name := range []string{"claude_run", "agy_run"} {
		if h, ok := runnerTools[name]; ok {
			runner := h
			ag.Watchers = append(ag.Watchers, agent.Watcher{
				Name: name, Tier: "escalate",
				Ask: func(ctx context.Context, prompt string) (string, error) {
					return runner.Run(agent.ToolContext{}, map[string]any{"prompt": prompt})
				},
			})
		}
	}
	return ag, nil
}

// listMCPToolsTool exposes on-demand schema discovery: given a server name,
// it prints each tool with its full parameter schema.
func listMCPToolsTool(reg *mcp.Registry) *agent.ToolHandler {
	return &agent.ToolHandler{
		Name:        "mcp_list_tools",
		Description: "List the tools of one MCP server with their exact parameter schemas. Call this before using an mcp_<server> gateway when you don't know the tool's arguments.",
		Parameters: map[string]any{
			"server": map[string]any{"type": "string", "description": "Server name, e.g. godot, playwright, filesystem"},
		},
		Required:  []string{"server"},
		Sensitive: false,
		Run: func(tc agent.ToolContext, args map[string]any) (string, error) {
			server, _ := args["server"].(string)
			if server == "" {
				return "", fmt.Errorf("server is required")
			}
			// Lazy start: listing tools from a not-yet-started server
			// spawns it (that is the point — discovery without launch cost).
			if err := reg.EnsureConnected(server); err != nil {
				return "", fmt.Errorf("%v (call mcp_status for details)", err)
			}
			names, ok := reg.ServerToolNames(server)
			if !ok {
				return "", fmt.Errorf("unknown server %q (it may have failed to start; try mcp_status)", server)
			}
			var b strings.Builder
			for _, n := range names {
				h, ok := reg.LookupTool(server, n)
				if !ok {
					continue
				}
				schema, _ := json.Marshal(map[string]any{"properties": h.Parameters, "required": h.Required})
				fmt.Fprintf(&b, "%s %s\n  args: %s\n", n, clip(h.Description, 160), schema)
			}
			return b.String(), nil
		},
	}
}

// delegateParallelTool returns a tool that fans a set of runner calls out
// concurrently (independent sub-tasks, reviews, analyses) and returns all
// outputs together. Calls run in parallel; the result blocks keep input order.
func delegateParallelTool(runnerTools map[string]*agent.ToolHandler) *agent.ToolHandler {
	return &agent.ToolHandler{
		Name:        "delegate_parallel",
		Description: "Launch several delegation runners CONCURRENTLY and collect every output. Use when sub-tasks are independent — e.g. implement one piece while another agent reviews a different file, or fan out analysis across modules. Each call is {runner: <runner tool name>, prompt: <complete self-contained instruction>}. Runners are approval-gated individually.",
		Parameters: map[string]any{
			"calls": map[string]any{
				"type":        "array",
				"description": "2-4 calls to run in parallel",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"runner": map[string]any{"type": "string", "description": "Runner tool name, e.g. claude_run, vibe_run, agy_run, nvidia_run, subq_run"},
						"prompt": map[string]any{"type": "string", "description": "Complete, self-contained instruction for that delegate"},
					},
					"required": []string{"runner", "prompt"},
				},
			},
		},
		Required:  []string{"calls"},
		Sensitive: true,
		Run: func(tc agent.ToolContext, args map[string]any) (string, error) {
			calls, _ := args["calls"].([]any)
			if len(calls) == 0 {
				return "", fmt.Errorf("calls array is required")
			}
			type result struct {
				runner string
				out    string
				err    error
			}
			results := make([]result, len(calls))
			var wg sync.WaitGroup
			for i, raw := range calls {
				m, _ := raw.(map[string]any)
				runner, _ := m["runner"].(string)
				prompt, _ := m["prompt"].(string)
				h := runnerTools[runner]
				if h == nil {
					results[i] = result{runner: runner, err: fmt.Errorf("unknown runner %q", runner)}
					continue
				}
				wg.Add(1)
				go func(i int, runner string, h *agent.ToolHandler, prompt string) {
					defer wg.Done()
					// runners read "prompt" (CLI) or "question" (model); pass both
					out, err := h.Run(agent.ToolContext{WorkDir: tc.WorkDir, Emit: tc.Emit}, map[string]any{
						"prompt": prompt, "question": prompt,
					})
					results[i] = result{runner: runner, out: out, err: err}
				}(i, runner, h, prompt)
			}
			wg.Wait()
			var b strings.Builder
			failed := 0
			for i, r := range results {
				fmt.Fprintf(&b, "=== call %d: %s ===\n", i+1, r.runner)
				switch {
				case r.err != nil:
					failed++
					fmt.Fprintf(&b, "ERROR: %v\n\n", r.err)
				default:
					b.WriteString(strings.TrimSpace(r.out) + "\n\n")
				}
			}
			if failed == len(calls) && len(calls) > 0 {
				return "", fmt.Errorf("all %d parallel calls failed:\n%s", len(calls), b.String())
			}
			return strings.TrimSpace(b.String()), nil
		},
	}
}

// buildPlanner resolves the planner from config:
//   - [models.main] (OpenAI-compatible base_url) wins when set
//   - otherwise legacy [planner] with provider "mistral" (Mistral API)
//   - [models.fallback] is chained when configured
func buildPlanner(cfg *config.Config) (providers.Planner, error) {
	var main providers.Planner

	if m := cfg.Models.Main; m.Model != "" {
		if m.BaseURL == "" {
			return nil, errConfig("models.main.base_url is required when models.main.model is set")
		}
		main = providers.NewOpenAI(
			m.Model, m.BaseURL, m.Model, m.Key(),
			time.Duration(maxInt(60, m.TimeoutSeconds))*time.Second,
		)
	} else if cfg.Planner.Model != "" {
		main = providers.NewMistral(cfg.Planner.Model)
	} else {
		return nil, errConfig("no planner configured: set [models.main] (base_url + model)")
	}

	chain := &providers.Chain{Main: main}
	if cfg.FallbackEnabled() {
		f := cfg.Models.Fallback
		chain.Fallback = providers.NewOpenAI(
			f.Model, f.BaseURL, f.Model, f.Key(),
			time.Duration(maxInt(60, f.TimeoutSeconds))*time.Second,
		)
	}
	return chain, nil
}

// buildPreplan returns the initial-planner model, or nil when unset.
func buildPreplan(cfg *config.Config) providers.Planner {
	p := cfg.Models.Preplan
	if p.Model == "" || p.BaseURL == "" {
		return nil
	}
	return providers.NewOpenAI(
		p.Model, p.BaseURL, p.Model, p.Key(),
		time.Duration(maxInt(60, p.TimeoutSeconds))*time.Second,
	)
}

type errConfig string

func (e errConfig) Error() string { return string(e) }

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// clip shortens s to n runes with an ellipsis marker.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

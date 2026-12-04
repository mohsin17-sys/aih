// Package app constructs the agent identically for headless and TUI modes.
package app

import (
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

	// ---- MCP servers as tools ----
	registry := mcp.NewRegistry(cfg.MCP.Servers)
	if err := registry.ConnectAll(); err != nil {
		// partial failures are non-fatal: keep the servers that did start,
		// and give the agent a tool to read the failure report
		tools["mcp_status"] = &agent.ToolHandler{
			Name:        "mcp_status",
			Description: "Reports which MCP servers failed to start (call if earlier mcp_* tools errored with unknown tool).",
			Parameters:  map[string]any{},
			Run: func(tc agent.ToolContext, args map[string]any) (string, error) {
				return err.Error(), nil
			},
		}
	}
	for name, handler := range registry.Tools() {
		tools[name] = handler
	}

	// ---- delegation runners (claude_run, vibe_run, agy_run, nvidia_run, subq_run) ----
	for name, handler := range runners.Build(cfg.Runners) {
		tools[name] = handler
	}

	shutdowns := []func(){registry.CloseAll, bm.Stop}
	ag := &agent.Agent{
		Planner:  planner,
		Tools:    tools,
		WorkDir:  wd,
		Messages: []providers.Message{{Role: "system", Content: agent.SystemPrompt}},
		Shutdown: func() {
			for i := len(shutdowns) - 1; i >= 0; i-- {
				shutdowns[i]()
			}
		},
	}

	if approver != nil {
		ag.Approve = approver
	} else {
		ag.Approve = func(r agent.ApprovalRequest) bool {
			return (r.Tool == "write_file" && cfg.Safety.AutoApproveWrite) ||
				(r.Tool == "run_command" && cfg.Safety.AutoApproveShell)
		}
	}
	return ag, nil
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

type errConfig string

func (e errConfig) Error() string { return string(e) }

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

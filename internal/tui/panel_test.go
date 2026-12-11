package tui

import (
	"strings"
	"testing"

	"aiharness/internal/agent"
)

func TestSideLinesTelemetry(t *testing.T) {
	m := Model{clipWidth: 40}
	events := []agent.Event{
		{Type: "usage", Tool: "preplan", Args: map[string]any{"planner": "subq-savant-1.4", "in": 100, "out": 50}},
		{Type: "usage", Tool: "planner", Args: map[string]any{"planner": "qwen3-coder-friday:latest", "in": 4302, "out": 34}},
		{Type: "tool_call", Tool: "list_dir", Args: map[string]any{}},
		{Type: "tool_call", Tool: "mcp_godot", Args: map[string]any{"tool": "scene_open"}},
		{Type: "tool_call", Tool: "mcp_laya", Args: map[string]any{"tool": "route"}},
		{Type: "tool_call", Tool: "delegate_parallel", Args: map[string]any{"calls": []any{1, 2}}},
		{Type: "usage", Tool: "nvidia_run", Args: map[string]any{"in": 200, "out": 80, "model": "moonshotai/kimi-k3.1-pro"}},
		{Type: "usage", Tool: "qwen", Args: map[string]any{"in": 500, "out": 1500, "ms": 4200, "model": "qwen-coder-friday:latest"}},
	}
	for _, ev := range events {
		m.renderEvent(ev)
	}
	panel := strings.Join(m.sideLines(), "\n")
	for _, want := range []string{
		"By model:",
		"Laya calls:  1",
		"MCP calls:   1",
		"Delegations: 2",
		"qwen3-coder-fr", "4.3k/34", // humanized; qwen editor event excluded from global totals
		"subq-savant-1.4 100/50",
		"200/80",
		"500/1.5k",
		"Tokens in:  ", meter(4302+200, meterMax), "4.6k", // 100+4302+200 (qwen editor excluded); bar between label and value
		"Tokens out: ", meter(164, meterMax), "164",
		"Editor avg: 4.2s",
	} {
		if !strings.Contains(panel, want) {
			t.Errorf("panel missing %q\n--- panel ---\n%s", want, panel)
		}
	}
	if strings.Contains(panel, "Jev") || strings.Contains(panel, "Tools avail") {
		t.Errorf("panel still shows Jev:\n%s", panel)
	}
}

package tui

import (
	"strings"
	"testing"
	"time"

	"aiharness/internal/agent"

	"github.com/charmbracelet/bubbles/spinner"
)

// While thinking, the status bar must still show the layer lights: the
// thinking segment renders beside them, never as a takeover (owner report:
// the old "⏳ thinking…" hid the layers exactly when they mattered).
func TestThinkingKeepsLights(t *testing.T) {
	m := Model{
		ready:         true,
		width:         200,
		height:        30,
		thinking:      true,
		thinkingStart: time.Now().Add(-5 * time.Second),
		layers: []layerState{
			{name: "main", model: "qwen3-coder-friday", up: true},
			{name: "editor", model: "qwen-coder-friday", up: false},
		},
		spin: func() spinner.Model { s := spinner.New(); s.Spinner = spinner.MiniDot; return s }(),
	}
	view := stripANSI(m.View())
	if !strings.Contains(view, "thinking") {
		t.Errorf("status bar missing thinking segment:\n%s", view)
	}
	if !strings.Contains(view, "qwen3-coder-friday") {
		t.Errorf("status bar lost layer lights while thinking:\n%s", view)
	}
	// approval keeps the lights too
	m.pending = &agent.ApprovalRequest{Tool: "write_file"}
	view = stripANSI(m.View())
	if !strings.Contains(view, "y / n") || !strings.Contains(view, "qwen3-coder-friday") {
		t.Errorf("approval state lost the lights:\n%s", view)
	}
	// side panel shows the Layers section first with dots
	panel := stripANSI(strings.Join(m.sideLines(), "\n"))
	if !strings.Contains(panel, "Layers") || !strings.Contains(panel, "● main") || !strings.Contains(panel, "○ editor") {
		t.Errorf("side panel Layers section wrong:\n%s", panel)
	}
}

func stripANSI(s string) string {
	var b strings.Builder
	inEsc := false
	for _, r := range s {
		if r == 0x1b {
			inEsc = true
			continue
		}
		if inEsc {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				inEsc = false
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

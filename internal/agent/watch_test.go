package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"aiharness/internal/providers"
)

func TestParseVerdict(t *testing.T) {
	cases := []struct {
		out  string
		kind string
	}{
		{"LOOP: it keeps re-running the same test", "LOOP"},
		{"HALLUCINATION: the file src/x.go was never written", "HALLUCINATION"},
		{"WRONG_APPROACH: rewrite the parser instead", "WRONG_APPROACH"},
		{"OK: progress looks honest", "OK"},
		{"loop: lowercase should normalise", "LOOP"},
		{"The verdict is LOOP: repeated identical calls", "LOOP"},
		{"I am not sure what happened here at all", "OK"},
		{"", "OK"},
	}
	for _, c := range cases {
		v := parseVerdict("t", c.out)
		if v.Kind != c.kind {
			t.Errorf("parseVerdict(%q) = %s, want %s", c.out, v.Kind, c.kind)
		}
	}
}

func TestWatcherDue(t *testing.T) {
	a := &Agent{Watchers: []Watcher{{Name: "w"}}}
	if !a.watcherDue(0, 0, 3) {
		t.Error("3 consecutive errors should force a review")
	}
	if !a.watcherDue(2, 3, 0) {
		t.Error("spin escalation should force a review (past cooldown)")
	}
	if a.watcherDue(1, 3, 0) {
		t.Error("cooldown: re-review 1 step after a review is spam")
	}
	if !a.watcherDue(8, 0, 0) {
		t.Error("periodic review is due at the default interval of 8")
	}
	if a.watcherDue(7, 0, 0) {
		t.Error("periodic review is not due before the interval")
	}
	empty := &Agent{}
	if empty.watcherDue(100, 5, 5) {
		t.Error("no watchers configured — never due")
	}
}

// fakeWatcher answers with a fixed verdict line and records the prompts.
type fakeWatcher struct {
	reply   string
	prompts []string
}

func (f *fakeWatcher) asWatcher() Watcher {
	return Watcher{Name: "fake", Ask: func(ctx context.Context, prompt string) (string, error) {
		f.prompts = append(f.prompts, prompt)
		return f.reply, nil
	}}
}

func TestSteerInjection(t *testing.T) {
	a := &Agent{Tools: map[string]*ToolHandler{}}
	a.spinKey, a.spinCount = "x", 5
	a.errStreak = 4
	a.record(Event{Type: "tool_call", Tool: "run_command", Args: map[string]any{"command": "go test ./..."}})
	a.record(Event{Type: "error", Tool: "run_command", Result: "exit status 1"})
	fw := &fakeWatcher{reply: "LOOP: stuck repeating the same call"}
	a.Watchers = []Watcher{fw.asWatcher()}

	verdicts := a.runWatchers(context.Background(), "test")
	if len(verdicts) != 1 || verdicts[0].Kind != "LOOP" {
		t.Fatalf("expected one LOOP verdict, got %+v", verdicts)
	}
	a.applySteer(verdicts[0])

	last := a.Messages[len(a.Messages)-1]
	if last.Role != "system" || !strings.Contains(last.Content, "WATCHER STEER") ||
		!strings.Contains(last.Content, "LOOP via fake") {
		t.Fatalf("steer message missing: %+v", last)
	}
	if a.spinCount != 0 || a.errStreak != 0 {
		t.Errorf("spin/err state must reset after a steer, got spin=%d err=%d", a.spinCount, a.errStreak)
	}
	if len(fw.prompts) != 1 || !strings.Contains(fw.prompts[0], "WATCHER") {
		t.Errorf("watcher did not receive the review prompt: %v", fw.prompts)
	}
}

func TestWatcherUnavailableNonFatal(t *testing.T) {
	a := &Agent{Tools: map[string]*ToolHandler{}}
	a.record(Event{Type: "assistant", Content: "working"})
	a.Watchers = []Watcher{{Name: "dead", Ask: func(ctx context.Context, prompt string) (string, error) {
		return "", fmt.Errorf("cli not found")
	}}}
	vs := a.runWatchers(context.Background(), "test")
	if len(vs) != 0 {
		t.Fatalf("dead watcher must yield no verdicts, got %+v", vs)
	}
	last := a.Events[len(a.Events)-1]
	if last.Type != "watcher" || !strings.Contains(last.Result, "unavailable") {
		t.Errorf("unavailability must be recorded, got %+v", last)
	}
}

// fakePlanner always emits the same list_dir tool call — a guaranteed spin loop.
type fakePlanner struct{ calls int }

func (f *fakePlanner) Name() string { return "fake" }

func (f *fakePlanner) Chat(msgs []providers.Message, tools []providers.Tool) (*providers.ChatResult, error) {
	f.calls++
	tc := providers.ToolCall{ID: fmt.Sprintf("t%d", f.calls), Type: "function"}
	tc.Function.Name = "list_dir"
	tc.Function.Arguments = "{}"
	return &providers.ChatResult{
		Messages: []providers.Message{{Role: "assistant", ToolCalls: []providers.ToolCall{tc}}},
		Via:      "fake",
	}, nil
}

func TestRunLoopAssignsWatchers(t *testing.T) {
	fw := &fakeWatcher{reply: "HALLUCINATION: it keeps listing the same dir"}
	planner := &fakePlanner{}
	a := &Agent{
		Planner:  planner,
		Tools:    map[string]*ToolHandler{"list_dir": ListDirTool()},
		Watchers: []Watcher{fw.asWatcher()},
		Messages: []providers.Message{{Role: "user", Content: "loop forever"}},
	}
	err := a.Run(context.Background(), 5)
	if err == nil || !strings.Contains(err.Error(), "max steps") {
		t.Fatalf("expected max-steps error, got %v", err)
	}
	if len(fw.prompts) == 0 {
		t.Fatal("watcher was never consulted despite an endless identical-call loop")
	}
	steered := false
	for _, m := range a.Messages {
		if m.Role == "system" && strings.Contains(m.Content, "WATCHER STEER") {
			steered = true
		}
	}
	if !steered {
		t.Fatal("a steer verdict did not inject a WATCHER STEER system message")
	}
	watched := false
	for _, ev := range a.Events {
		if ev.Type == "watcher" && ev.Tool == "fake" {
			watched = true
		}
	}
	if !watched {
		t.Error("watcher review not recorded as an event")
	}
}

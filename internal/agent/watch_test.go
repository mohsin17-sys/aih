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

	verdicts, _ := a.runWatchers(context.Background(), "test", "")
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
	vs, _ := a.runWatchers(context.Background(), "test", "")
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

func TestTieredEscalation(t *testing.T) {
	// Periodic review: a local steer alone must NOT steer while the cloud
	// tier is alive and says OK; it must steer when the cloud confirms.
	newAgent := func(local, cloud *fakeWatcher) *Agent {
		a := &Agent{Tools: map[string]*ToolHandler{}}
		a.record(Event{Type: "tool_call", Tool: "list_dir", Args: map[string]any{}})
		lw := *local
		cw := *cloud
		lwTier := Watcher{Name: "fast", Tier: "local", Ask: lw.asWatcher().Ask}
		cwTier := Watcher{Name: "claude_run", Tier: "escalate", Ask: cw.asWatcher().Ask}
		a.Watchers = []Watcher{lwTier, cwTier}
		return a
	}

	// cloud overrules → no steer
	a := newAgent(&fakeWatcher{reply: "LOOP: suspicious"}, &fakeWatcher{reply: "OK: fine actually"})
	vs, alive := a.runWatchers(context.Background(), "r", "local")
	if !anySteer(vs) || alive != 1 {
		t.Fatalf("local should flag, got %+v alive=%d", vs, alive)
	}
	cloud, cloudAlive := a.runWatchers(context.Background(), "r", "escalate")
	if cloudAlive == 0 || anySteer(cloud) {
		t.Fatalf("cloud should overrule, got %+v", cloud)
	}

	// cloud confirms → steer applies
	a2 := newAgent(&fakeWatcher{reply: "LOOP: suspicious"}, &fakeWatcher{reply: "LOOP: confirmed, stuck"})
	vs2, _ := a2.runWatchers(context.Background(), "r", "local")
	cloud2, alive2 := a2.runWatchers(context.Background(), "r", "escalate")
	if alive2 == 0 || !anySteer(vs2) || !anySteer(cloud2) {
		t.Fatalf("both tiers should flag: %+v / %+v", vs2, cloud2)
	}
	a2.applySteer(cloud2[len(cloud2)-1])
	if !strings.Contains(a2.Messages[len(a2.Messages)-1].Content, "WATCHER STEER") {
		t.Fatal("confirmed steer did not apply")
	}

	// cloud unavailable → local verdict stands (handled in Run; here the
	// watcherDue + dead-escalate path is covered by alive==0 semantics)
	dead := &Agent{Tools: map[string]*ToolHandler{}}
	dead.record(Event{Type: "tool_call", Tool: "list_dir", Args: map[string]any{}})
	dead.Watchers = []Watcher{{Name: "claude_run", Tier: "escalate",
		Ask: func(ctx context.Context, prompt string) (string, error) {
			return "", fmt.Errorf("cli not found")
		}}}
	_, aliveDead := dead.runWatchers(context.Background(), "r", "escalate")
	if aliveDead != 0 {
		t.Fatal("dead watcher must report alive=0")
	}
}

func TestParallelWatchersRun(t *testing.T) {
	// Both tiers asked together on a trigger review: "" tier filter means
	// everyone answers, and all verdicts come back.
	a := &Agent{Tools: map[string]*ToolHandler{}}
	a.record(Event{Type: "tool_call", Tool: "list_dir", Args: map[string]any{}})
	a.Watchers = []Watcher{
		{Name: "fast", Tier: "local", Ask: func(ctx context.Context, prompt string) (string, error) {
			return "OK: fine", nil
		}},
		{Name: "claude_run", Tier: "escalate", Ask: func(ctx context.Context, prompt string) (string, error) {
			return "HALLUCINATION: file never written", nil
		}},
	}
	vs, alive := a.runWatchers(context.Background(), "r", "")
	if alive != 2 || len(vs) != 2 {
		t.Fatalf("expected 2 verdicts from 2 watchers, got %d verdicts, alive %d", len(vs), alive)
	}
	if !anySteer(vs) {
		t.Fatal("escalate hallucination verdict should steer")
	}
}

func TestPreplanMinChars(t *testing.T) {
	t.Setenv("AIH_PREPLAN_MIN_CHARS", "10")
	if preplanMinChars() != 10 {
		t.Fatal("env override ignored")
	}
	t.Setenv("AIH_PREPLAN_MIN_CHARS", "")
	if preplanMinChars() != 200 {
		t.Fatal("default should be 200")
	}
}

// fakeSummarizer is a Planner that returns a fixed state card.
type fakeSummarizer struct{ calls int }

func (f *fakeSummarizer) Name() string { return "fake-sum" }

func (f *fakeSummarizer) Chat(msgs []providers.Message, tools []providers.Tool) (*providers.ChatResult, error) {
	f.calls++
	if len(msgs) < 2 {
		return nil, fmt.Errorf("expected system+user prompt")
	}
	return &providers.ChatResult{
		Messages: []providers.Message{{Role: "assistant", Content: "TASK: x\nDONE: old work summarized"}},
		Via:      f.Name(),
	}, nil
}

func bigHistory(turns int) []providers.Message {
	msgs := []providers.Message{{Role: "system", Content: agentSystemForTest}}
	msgs = append(msgs, providers.Message{Role: "user", Content: strings.Repeat("do the thing ", 200)})
	for i := 0; i < turns; i++ {
		msgs = append(msgs,
			providers.Message{Role: "assistant", Content: fmt.Sprintf("step %d answer %s", i, strings.Repeat("detail ", 200))},
			providers.Message{Role: "tool", Name: "list_dir", Content: fmt.Sprintf("result %d %s", i, strings.Repeat("data ", 200))},
		)
	}
	return msgs
}

const agentSystemForTest = "system rules here"

func TestCompactTriggersAndPreservesTail(t *testing.T) {
	s := &fakeSummarizer{}
	a := &Agent{Tools: map[string]*ToolHandler{}, Summarizer: s}
	a.Messages = bigHistory(40) // ~50k chars of history

	a.compactIfNeeded(context.Background())
	if s.calls != 1 {
		t.Fatalf("summarizer should be called once, got %d", s.calls)
	}
	total := 0
	for _, m := range a.Messages {
		total += msgWeight(m)
	}
	if total >= compactAt() {
		t.Fatalf("compaction did not shrink enough: %d chars", total)
	}
	// state card present, original system prompt preserved
	foundCard, foundSys := false, false
	for _, m := range a.Messages {
		if m.Role == "system" && strings.Contains(m.Content, "Session state") {
			foundCard = true
		}
		if m.Role == "system" && m.Content == agentSystemForTest {
			foundSys = true
		}
	}
	if !foundCard || !foundSys {
		t.Fatalf("state card=%v original system=%v", foundCard, foundSys)
	}
	// recent turns kept verbatim
	last := a.Messages[len(a.Messages)-1]
	if !strings.Contains(last.Content, "result 39") {
		t.Fatal("recent tool results must stay verbatim")
	}
	// second call is a no-op below threshold
	a.compactIfNeeded(context.Background())
	if s.calls != 1 {
		t.Fatal("compaction must not retrigger below threshold")
	}
}

func TestCompactSafeBoundary(t *testing.T) {
	msgs := []providers.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: strings.Repeat("u", 30000)},
		{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "t1", Type: "function"}}}, // args set below
		{Role: "tool", Content: strings.Repeat("t", 30000)},
		{Role: "assistant", Content: strings.Repeat("a", 50)},
	}
	msgs[2].ToolCalls[0].Function.Name = "run_command"
	msgs[2].ToolCalls[0].Function.Arguments = "{}"
	cut := safeBoundary(msgs, 2) // would split the tool-call group
	if cut != 4 {
		t.Fatalf("boundary must advance to the tool-free assistant, got %d", cut)
	}
}

func TestCompactSkipsWithoutSummarizer(t *testing.T) {
	a := &Agent{Tools: map[string]*ToolHandler{}}
	a.Messages = bigHistory(40)
	a.compactIfNeeded(context.Background()) // must not panic
	if len(a.Messages) == 0 {
		t.Fatal("history must be untouched without a summarizer")
	}
}

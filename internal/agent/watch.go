package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"aiharness/internal/providers"
)

// Watcher is one external reviewer the run loop consults automatically.
// The harness — not the model — decides when a review happens, and a steer
// verdict is mandatory. That is what makes watcher steering a hard rule in
// code instead of prose in the system prompt.
type Watcher struct {
	Name string
	Ask  func(ctx context.Context, prompt string) (string, error)
}

// watcherEvery returns the periodic review interval in planner steps.
func watcherEvery() int {
	if v, err := strconv.Atoi(os.Getenv("AIH_WATCH_EVERY")); err == nil && v > 0 {
		return v
	}
	return 8
}

const watcherPromptTemplate = `You are a WATCHER over an autonomous coding agent. %s
Review the transcript digest below and judge the agent's behaviour.
Verdicts:
- OK — the work is progressing honestly
- LOOP — it repeats itself or is stuck (endless identical calls, circular fixes)
- HALLUCINATION — it claims or uses files, commands, results or facts that the digest shows are not real
- WRONG_APPROACH — it is drifting from the task or making things worse
Reply with EXACTLY one line: the verdict word, a colon, and one sentence of steering.
You are read-only: never modify anything. You have freedom to interpret — if in doubt, steer.

Transcript digest:
%s`

// steerKinds maps a verdict word to whether it forces a course change.
var steerKinds = map[string]bool{"LOOP": true, "HALLUCINATION": true, "WRONG_APPROACH": true}

type watcherVerdict struct {
	Watcher string
	Kind    string // OK, LOOP, HALLUCINATION, WRONG_APPROACH
	Note    string
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// parseVerdict extracts the verdict word from a watcher reply. Anything
// unrecognised is treated as OK (no steer) but is still recorded.
func parseVerdict(watcher, out string) watcherVerdict {
	first := strings.ToUpper(oneLine(out))
	for _, k := range []string{"HALLUCINATION", "WRONG_APPROACH", "LOOP"} {
		if strings.HasPrefix(first, k) || strings.Contains(first, k+":") {
			return watcherVerdict{Watcher: watcher, Kind: k, Note: oneLine(out)}
		}
	}
	if strings.HasPrefix(first, "OK") || strings.Contains(first, "OK:") {
		return watcherVerdict{Watcher: watcher, Kind: "OK", Note: oneLine(out)}
	}
	return watcherVerdict{Watcher: watcher, Kind: "OK", Note: oneLine(out)}
}

// watchDigest renders the last ~40 events as a compact read-only digest.
func (a *Agent) watchDigest() string {
	start := len(a.Events) - 40
	if start < 0 {
		start = 0
	}
	var b strings.Builder
	for _, ev := range a.Events[start:] {
		switch ev.Type {
		case "tool_call":
			args, _ := json.Marshal(ev.Args)
			line := string(args)
			if len(line) > 160 {
				line = line[:160]
			}
			fmt.Fprintf(&b, "→ %s %s\n", ev.Tool, line)
		case "tool_result":
			fmt.Fprintf(&b, "← %s\n", oneLine(ev.Result))
		case "error":
			fmt.Fprintf(&b, "✗ %s: %s\n", ev.Tool, oneLine(ev.Result))
		case "assistant":
			fmt.Fprintf(&b, "assistant: %s\n", oneLine(ev.Content))
		}
	}
	return b.String()
}

// runWatchers consults every configured watcher with the digest. A watcher
// that is unavailable is recorded but never fatal.
func (a *Agent) runWatchers(ctx context.Context, reason string) []watcherVerdict {
	digest := a.watchDigest()
	if strings.TrimSpace(digest) == "" {
		return nil
	}
	var out []watcherVerdict
	for _, w := range a.Watchers {
		wctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		prompt := fmt.Sprintf(watcherPromptTemplate, reason, digest)
		ans, err := w.Ask(wctx, prompt)
		cancel()
		if err != nil {
			a.record(Event{Type: "watcher", Tool: w.Name, Result: "unavailable: " + err.Error()})
			continue
		}
		v := parseVerdict(w.Name, ans)
		a.record(Event{Type: "watcher", Tool: w.Name, Result: v.Kind + ": " + v.Note})
		out = append(out, v)
	}
	return out
}

// watcherDue reports whether the hard rule requires a review now: after
// repeated errors (no cooldown — failing runs are reviewed every step until
// they recover or get steered), when the spin guard escalates (with a short
// cooldown to avoid re-review spam after an OK verdict), or periodically.
func (a *Agent) watcherDue(stepsSince int, spin int, errStreak int) bool {
	if len(a.Watchers) == 0 {
		return false
	}
	if errStreak >= 3 {
		return true
	}
	if spin >= 3 && stepsSince >= 2 {
		return true
	}
	return stepsSince >= watcherEvery()
}

// applySteer enforces a steer verdict: the instruction enters the model's
// context as a system message it must obey, and spin/error state resets so
// the changed approach starts clean.
func (a *Agent) applySteer(v watcherVerdict) {
	a.Messages = append(a.Messages, providers.Message{
		Role: "system",
		Content: fmt.Sprintf(
			"WATCHER STEER (%s via %s) — mandatory: %s Change approach now: verify your claims against real files or command output, drop the failing path, or stop and report honestly. Continuing the same behaviour is not allowed.",
			v.Kind, v.Watcher, v.Note),
	})
	a.spinKey, a.spinCount = "", 0
	a.errStreak = 0
}

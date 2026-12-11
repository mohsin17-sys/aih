package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"aiharness/internal/providers"
)

// Watcher is one external reviewer the run loop consults automatically.
// The harness — not the model — decides when a review happens, and a steer
// verdict is mandatory. That is what makes watcher steering a hard rule in
// code instead of prose in the system prompt.
//
// Tier splits the cost: "local" watchers (small local models) run every
// scheduled review; "escalate" watchers (cloud CLIs) run only on trigger
// reviews (errors, spin guard) or to confirm a local steer.
type Watcher struct {
	Name string
	Tier string // "", "local" = cheap tier; "escalate" = cloud tier
	Ask  func(ctx context.Context, prompt string) (string, error)
}

func watcherTier(w Watcher) string {
	if w.Tier == "escalate" {
		return "escalate"
	}
	return "local"
}

// hasTier reports whether any watcher belongs to the given tier.
func (a *Agent) hasTier(tier string) bool {
	for _, w := range a.Watchers {
		if watcherTier(w) == tier {
			return true
		}
	}
	return false
}

// watcherEvery returns the periodic review interval in planner steps.
func watcherEvery() int {
	if v, err := strconv.Atoi(os.Getenv("AIH_WATCH_EVERY")); err == nil && v > 0 {
		return v
	}
	return 8
}

// preplanMinChars: tasks shorter than this skip the cloud preplan draft.
func preplanMinChars() int {
	if v, err := strconv.Atoi(os.Getenv("AIH_PREPLAN_MIN_CHARS")); err == nil && v >= 0 {
		return v
	}
	return 200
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

// runWatchers consults the watchers of one tier ("" = all) in parallel with
// the digest. A watcher that is unavailable is recorded but never fatal.
// Recording happens on the calling goroutine only — Ask runs concurrently,
// record does not. Returns the verdicts and how many watchers answered.
func (a *Agent) runWatchers(ctx context.Context, reason string, tier string) ([]watcherVerdict, int) {
	digest := a.watchDigest()
	if strings.TrimSpace(digest) == "" {
		return nil, 0
	}
	var chosen []Watcher
	for _, w := range a.Watchers {
		if tier == "" || watcherTier(w) == tier {
			chosen = append(chosen, w)
		}
	}
	if len(chosen) == 0 {
		return nil, 0
	}

	type wres struct {
		w   Watcher
		ans string
		err error
	}
	results := make([]wres, len(chosen))
	var wg sync.WaitGroup
	for i, w := range chosen {
		wg.Add(1)
		go func(i int, w Watcher) {
			defer wg.Done()
			wctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			ans, err := w.Ask(wctx, fmt.Sprintf(watcherPromptTemplate, reason, digest))
			results[i] = wres{w: w, ans: ans, err: err}
		}(i, w)
	}
	wg.Wait()

	var out []watcherVerdict
	alive := 0
	for _, r := range results {
		if r.err != nil {
			a.record(Event{Type: "watcher", Tool: r.w.Name, Result: "unavailable: " + r.err.Error()})
			continue
		}
		alive++
		v := parseVerdict(r.w.Name, r.ans)
		a.record(Event{Type: "watcher", Tool: r.w.Name, Result: v.Kind + ": " + v.Note})
		out = append(out, v)
	}
	return out, alive
}

// anySteer reports whether any verdict forces a course change.
func anySteer(vs []watcherVerdict) bool {
	for _, v := range vs {
		if steerKinds[v.Kind] {
			return true
		}
	}
	return false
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

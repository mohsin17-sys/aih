package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"aiharness/internal/providers"
)

const SystemPrompt = `You are AIH, an autonomous coding agent working in a real repository.
You operate through tool calls only — never describe changes, execute them.
Rules:
- read_file before writing or discussing any file; never guess file contents
- use the built-in read_file, list_dir, write_file for files in the working directory (relative paths)
- mcp_* tools take paths relative to their own server roots, NOT the working directory; prefer them only for what built-ins cannot do (docker, browser, devices, memory)
- mcp_* and runner tools appear and disappear with the config; if a call fails with unknown tool, call mcp_status or pick another tool — never invent tool names
- for large file bodies (>200 lines), call generate_edit to produce content, then write_file to save it
- before run_command with side effects, call jev_route and include its decision
- work incrementally; after each step, verify with read_file or run_command
- never wrap verification or gate commands (test suites, linters, builds) in timeout(1) —
  a killed suite proves nothing; run them bare and wait for the full output
- a gate that exits non-zero is RED: fix it or record it as blocked; never commit a change
  whose gates you have not seen pass, and never re-run a red gate "with more force"
- when the task is complete, reply with a short summary and no tool calls
- watchers review this session automatically (claude_run, agy_run or any configured
  reviewer); a message beginning "WATCHER STEER" is a hard rule: comply immediately —
  change approach, verify your claims against real files or command output, or stop.
  Never continue the behaviour the watcher flagged.
- in an unattended loop (one task of many, invoked repeatedly): completing one milestone is
  a START, not the end — when you finish a milestone, continue with the next open item from
  the task's own work list; only end the run when the WHOLE task is verified done or you are
  genuinely blocked. Fix mechanical problems yourself; reserve questions for decisions only
  a human can make.`

type Agent struct {
	Planner providers.Planner
	// Preplan, when non-nil, drafts an initial plan before the first step
	// (see Run). The main planner remains the executor.
	Preplan  providers.Planner
	Tools    map[string]*ToolHandler
	Approve  Approver
	WorkDir  string
	Messages []providers.Message
	Events   []Event

	// Shutdown, when non-nil, releases every spawned backend (local model
	// servers, MCP server processes). It must be safe to call more than
	// once and is invoked on every exit path (normal quit, signals).
	Shutdown func()

	// Emit, when non-nil, is called for every event as it happens
	// (in addition to appending to Events). The TUI uses this to
	// stream tool calls live; headless mode prints from it.
	Emit func(Event)

	// Watchers are external reviewers consulted automatically by the run
	// loop (see watch.go): periodically, on spin-guard escalation and after
	// repeated errors. A steer verdict from any watcher is mandatory.
	Watchers []Watcher

	// Summarizer, when non-nil, compacts old conversation turns into a
	// state card once the history grows past the compaction threshold
	// (see compact.go). Without it, history grows unbounded.
	Summarizer providers.Planner

	// Session telemetry
	TokensIn  int `json:"tokens_in"`
	TokensOut int `json:"tokens_out"`

	// Spin guard state: consecutive identical tool calls (same tool + args).
	// Unattended runs have been observed re-running the same verification
	// command for 40+ minutes; after 3 identical calls in a row the tool
	// result gets a GUARD warning telling the model to change approach.
	spinKey   string
	spinCount int

	// errStreak: consecutive tool errors. Three or more force a watcher
	// review (see watch.go) regardless of the periodic interval.
	errStreak int
}

// spinCheck tracks consecutive identical tool calls and returns how many
// times the current call has now been made in a row (1 on first occurrence).
func (a *Agent) spinCheck(name, args string) int {
	key := name + "\x1f" + args
	if key == a.spinKey {
		a.spinCount++
	} else {
		a.spinKey = key
		a.spinCount = 1
	}
	return a.spinCount
}

// record appends an event and streams it if an emitter is attached.
func (a *Agent) record(ev Event) {
	a.Events = append(a.Events, ev)
	if a.Emit != nil {
		a.Emit(ev)
	}
}

type Event struct {
	Type    string         `json:"type"`
	Tool    string         `json:"tool,omitempty"`
	Args    map[string]any `json:"args,omitempty"`
	Result  string         `json:"result,omitempty"`
	Content string         `json:"content,omitempty"`
}

func (a *Agent) Step(ctx context.Context) (done bool, err error) {
	// Cooperative deadline check: an iteration cap (AIH_ITERATION_MINUTES in
	// headless mode) ends the run between steps without killing the process,
	// so shutdown hooks still release backends cleanly.
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("iteration cap reached: %v", err)
	}
	var tools []providers.Tool
	for _, t := range a.Tools {
		tools = append(tools, t.Definition())
	}
	res, err := a.Planner.Chat(a.Messages, tools)
	if err != nil {
		return false, err
	}
	a.TokensIn += res.Usage.PromptTokens
	a.TokensOut += res.Usage.CompletionTokens
	a.record(Event{Type: "usage", Tool: "planner", Args: map[string]any{
		"in": res.Usage.PromptTokens, "out": res.Usage.CompletionTokens,
		"planner": res.Via}})
	a.Messages = append(a.Messages, res.Messages...)

	assistantMsg := res.Messages[0]
	if len(assistantMsg.ToolCalls) == 0 {
		// Recovery: some models emit the call as text markup. Parse it so an
		// unattended run does not silently stop on a text-only turn.
		if calls := parseTextToolCalls(assistantMsg.Content); len(calls) > 0 {
			assistantMsg.ToolCalls = calls
			if idx := strings.Index(assistantMsg.Content, "<function="); idx >= 0 {
				assistantMsg.Content = strings.TrimSpace(assistantMsg.Content[:idx])
			}
			a.Messages[len(a.Messages)-1] = assistantMsg
			a.record(Event{Type: "error", Tool: "planner",
				Result: "model emitted tool call as text; recovered by fallback parser"})
		}
	}
	if len(assistantMsg.ToolCalls) == 0 {
		a.record(Event{Type: "assistant", Content: assistantMsg.Content})
		return true, nil
	}

	for _, call := range assistantMsg.ToolCalls {
		var args map[string]any
		json.Unmarshal([]byte(call.Function.Arguments), &args)
		a.record(Event{Type: "tool_call", Tool: call.Function.Name, Args: args})

		spin := a.spinCheck(call.Function.Name, call.Function.Arguments)
		result, err := a.runTool(ctx, call.Function.Name, args)
		msg := providers.Message{
			Role:       "tool",
			ToolCallID: call.ID,
			Name:       call.Function.Name,
		}
		if err != nil {
			msg.Content = "ERROR: " + err.Error()
			a.errStreak++
			a.record(Event{Type: "error", Tool: call.Function.Name, Result: err.Error()})
		} else {
			msg.Content = result
			a.errStreak = 0
			a.record(Event{Type: "tool_result", Tool: call.Function.Name, Result: result})
		}
		if spin >= 3 {
			warn := fmt.Sprintf("GUARD: this identical call has now been made %d times in a row. Stop repeating it — change approach, act on the result you already have, or finish and stop.", spin)
			msg.Content = warn + "\n\n" + msg.Content
			a.record(Event{Type: "error", Tool: call.Function.Name,
				Result: fmt.Sprintf("spin guard: identical call repeated %dx", spin)})
		}
		a.Messages = append(a.Messages, msg)
	}
	return false, nil
}

func (a *Agent) Run(ctx context.Context, maxSteps int) error {
	a.applyPreplan()
	stepsSinceWatch := 0
	for i := 0; i < maxSteps; i++ {
		done, err := a.Step(ctx)
		stepsSinceWatch++
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		// Hard rule: the harness — not the model — schedules watcher
		// reviews, and a steer verdict is injected as a mandatory system
		// message (see watch.go). Tiers keep it cheap: periodic reviews
		// consult local watchers only; cloud watchers join on triggers
		// (repeated errors, spin guard) or to confirm a local steer.
		if a.watcherDue(stepsSinceWatch, a.spinCount, a.errStreak) {
			trigger := a.errStreak >= 3 || a.spinCount >= 3
			if trigger {
				a.record(Event{Type: "watcher", Tool: "trigger",
					Result: fmt.Sprintf("trigger review at step %d (errors=%d spin=%d)", i+1, a.errStreak, a.spinCount)})
				verdicts, _ := a.runWatchers(ctx,
					"The agent hit repeated errors or repeated identical calls; judge hard whether it is looping, hallucinating or on the wrong path.", "")
				for _, v := range verdicts {
					if steerKinds[v.Kind] {
						a.applySteer(v)
					}
				}
			} else {
				a.record(Event{Type: "watcher", Tool: "trigger",
					Result: fmt.Sprintf("periodic review at step %d", i+1)})
				verdicts, _ := a.runWatchers(ctx,
					"The agent is mid-task; check for loops, hallucinations or a wrong approach.", "local")
				if anySteer(verdicts) {
					// Local flag alone is not trusted: confirm with the
					// escalate tier before steering. If no escalate watcher
					// exists, or every one of them is unavailable, the
					// local verdict stands.
					cloud, alive := a.runWatchers(ctx,
						"A local watcher flagged this session. Review the digest yourself and confirm or overrule the flag.", "escalate")
					if alive > 0 {
						verdicts = cloud
					}
					for _, v := range verdicts {
						if steerKinds[v.Kind] {
							a.applySteer(v)
							break
						}
					}
				}
			}
			stepsSinceWatch = 0
		}
		// Keep the per-step prompt (and the KV cache under it) bounded.
		a.compactIfNeeded(ctx)
	}
	return fmt.Errorf("max steps (%d) reached", maxSteps)
}

// applyPreplan consults the preplan model (if configured) for an initial
// plan and injects it as a system message. Failure is non-fatal: the main
// planner simply starts without a draft.
func (a *Agent) applyPreplan() {
	if a.Preplan == nil {
		return
	}
	task := ""
	for _, m := range a.Messages {
		if m.Role == "user" {
			task = m.Content
			break
		}
	}
	if task == "" {
		return
	}
	// Cheap rule: short tasks do not need a cloud plan draft — the main
	// planner handles them fine and preplanning them wastes a paid call
	// and startup latency. Threshold is tunable via AIH_PREPLAN_MIN_CHARS.
	if len(strings.TrimSpace(task)) < preplanMinChars() {
		return
	}
	system := `Draft a concise step-by-step execution plan for the task below.
Steps only — no code, no prose beyond the steps. The calling agent executes
the steps itself with its own tools.`
	res, err := a.Preplan.Chat([]providers.Message{
		{Role: "system", Content: system},
		{Role: "user", Content: task},
	}, nil)
	if err != nil {
		a.record(Event{Type: "error", Tool: "preplan", Result: err.Error()})
		return
	}
	plan := strings.TrimSpace(res.Messages[0].Content)
	a.Messages = append(a.Messages, providers.Message{
		Role: "system",
		Content: fmt.Sprintf("Initial plan drafted by %s — you are the executor; adapt it as you learn from tool results:\n%s",
			res.Via, plan),
	})
	a.record(Event{Type: "usage", Tool: "preplan", Args: map[string]any{"planner": res.Via}})
}

func (a *Agent) runTool(ctx context.Context, name string, args map[string]any) (string, error) {
	t, ok := a.Tools[name]
	if !ok {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	sensitive := t.Sensitive
	if name == "run_command" {
		if cmd, ok := args["command"].(string); ok {
			sensitive = ShouldPrompt(cmd)
		}
	}
	if sensitive && a.Approve != nil {
		if !a.Approve(ApprovalRequest{Tool: name, Args: args}) {
			return "", fmt.Errorf("denied by user — do not retry this or similar commands; continue with non-sensitive tools (read-only shell commands and file reads are always available) or state the limitation in your final answer")
		}
	}
	return t.Run(ToolContext{WorkDir: a.WorkDir, Emit: a.record}, args)
}

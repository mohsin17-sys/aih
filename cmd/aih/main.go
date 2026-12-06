package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"aiharness/config"
	"aiharness/internal/agent"
	"aiharness/internal/app"
	"aiharness/internal/mcpserve"
	"aiharness/internal/providers"
	"aiharness/internal/tui"
)

// cleanup is the single shutdown hook for whichever mode is running. It is
// invoked on normal exit AND on SIGTERM/SIGHUP so spawned model backends
// (GPU holders) and MCP servers never outlive friday.
var cleanup func()

func main() {
	// `friday mcp-serve`: run as a Model Context Protocol server so other
	// agents (Claude, Vibe, ...) can delegate tasks; see internal/mcpserve.
	if len(os.Args) > 1 && os.Args[1] == "mcp-serve" {
		cfg, err := config.Load()
		if err != nil {
			fmt.Fprintln(os.Stderr, "config:", err)
			os.Exit(1)
		}
		if err := mcpserve.New(cfg).Run(); err != nil {
			fmt.Fprintln(os.Stderr, "friday mcp-serve:", err)
			os.Exit(1)
		}
		return
	}

	execMode := flag.String("e", "", "headless: execute a single task and exit")
	maxSteps := flag.Int("steps", 40, "maximum agent steps")
	tmuxLoop := flag.String("tmuxloop", "", "unattended: run the prompt headless in a detached tmux session (auto-approve on, survives terminal close)")
	until := flag.String("until", "", "with -tmuxloop: keep re-running the prompt in fresh sessions until this file (relative to the launch dir) exists — e.g. state/MORNING_REPORT.md")
	flag.Parse()

	// Did the caller pass -steps explicitly? -tmuxloop raises the default
	// budget (a night of loop work needs far more than the interactive 40),
	// but an explicit -steps always wins.
	stepsSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "steps" {
			stepsSet = true
		}
	})

	// Go's flag package consumes the token after -tmuxloop as its value, so
	// `friday -tmuxloop -until X "prompt"` parses as tmuxLoop="-until".
	// Re-associate so both flag orders work.
	if strings.HasPrefix(*tmuxLoop, "-") {
		name := strings.TrimPrefix(*tmuxLoop, "-")
		rest := flag.Args()
		if name == "until" || name == "steps" {
			if len(rest) >= 1 {
				if name == "until" {
					*until = rest[0]
				} else if n, err := strconv.Atoi(rest[0]); err == nil {
					*maxSteps = n
					stepsSet = true
				}
				rest = rest[1:]
			}
			*tmuxLoop = strings.Join(rest, " ")
		}
	}

	// Kill spawned backends on external termination signals. Inside the TUI
	// the terminal is in raw mode, so ctrl+c arrives as a key (bubbletea
	// quits normally) and SIGINT here means an external kill.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sigs
		if cleanup != nil {
			cleanup()
		}
		os.Exit(1)
	}()

	wd, _ := os.Getwd()

	// -tmuxloop: unattended run inside a detached tmux session. Headless (-e)
	// with auto-approve forced on via AIH_AUTO_APPROVE_ALL (no config edits),
	// a large step budget unless -steps was given explicitly, and a live log
	// in /tmp. The working directory is whatever directory the flag is run in.
	if *tmuxLoop != "" {
		if err := startTmuxLoop(*tmuxLoop, *maxSteps, stepsSet, *until); err != nil {
			fmt.Fprintln(os.Stderr, "tmuxloop:", err)
			os.Exit(1)
		}
		return
	}

	// TUI mode: live agent, interactive approvals, FRIDAY branding
	if *execMode == "" {
		if err := tui.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "friday:", err)
			os.Exit(1)
		}
		return
	}

	// ---- headless mode (config auto-approve policy, live streaming) ----
	// AIH_ITERATION_MINUTES caps a single -e run (used by -tmuxloop so a
	// churning iteration ends cleanly and the outer loop starts a fresh one).
	ctx := context.Background()
	if mins := os.Getenv("AIH_ITERATION_MINUTES"); mins != "" {
		if n, err := strconv.Atoi(mins); err == nil && n > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(n)*time.Minute)
			defer cancel()
		}
	}
	ag, err := app.NewAgent(wd, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(1)
	}
	cleanup = ag.Shutdown
	defer ag.Shutdown() // covers normal exit and panics

	ag.Messages = append(ag.Messages, providers.Message{Role: "user", Content: *execMode})
	ag.Emit = printEvent

	if err := ag.Run(ctx, *maxSteps); err != nil {
		fmt.Fprintln(os.Stderr, "agent:", err)
	}

	sessDir := filepath.Join(wd, ".aih", "sessions")
	os.MkdirAll(sessDir, 0o755)
	sessFile := filepath.Join(sessDir, time.Now().Format("20060102-150405")+".jsonl")
	if f, err := os.Create(sessFile); err == nil {
		enc := json.NewEncoder(f)
		for _, ev := range ag.Events {
			enc.Encode(ev)
		}
		f.Close()
		fmt.Fprintf(os.Stderr, "session: %s\n", sessFile)
	}
}

func printEvent(ev agent.Event) {
	switch ev.Type {
	case "tool_call":
		fmt.Printf("→ %s %s\n", ev.Tool, compactArgs(ev.Args))
	case "tool_result":
		fmt.Printf("← %s\n", firstLine(ev.Result))
	case "error":
		fmt.Printf("✗ %s: %s\n", ev.Tool, firstLine(ev.Result))
	case "assistant":
		fmt.Printf("\n%s\n", ev.Content)
	}
}

func compactArgs(args map[string]any) string {
	b, _ := json.Marshal(args)
	s := string(b)
	if len(s) > 120 {
		s = s[:120] + "..."
	}
	return s
}

func firstLine(s string) string {
	for i, c := range s {
		if c == '\n' {
			return s[:i]
		}
	}
	if len(s) > 120 {
		return s[:120] + "..."
	}
	return s
}

// startTmuxLoop launches the prompt as a headless friday run inside a new
// detached tmux session, so unattended work survives closing the terminal.
// Approvals are forced on through the AIH_AUTO_APPROVE_ALL environment
// override — the user's config.toml is never modified. The prompt is passed
// to the inner shell through a file, so any quoting in it survives.
//
// With until != "" the inner shell re-runs the prompt in fresh agent sessions
// (each re-reads the repo state, so it resumes cleanly) until the given file
// exists — the model can only end one task per run, so the loop lives here.
// A hard cap of 500 iterations bounds a runaway loop.
func startTmuxLoop(prompt string, maxSteps int, stepsSet bool, until string) error {
	if _, err := exec.LookPath("tmux"); err != nil {
		return fmt.Errorf("tmux not found in PATH (brew install tmux)")
	}
	steps := maxSteps
	if !stepsSet {
		steps = 200000 // effectively unbounded: a night of loop work
	}
	// One loop per project: a second loop in the same tree means two agents
	// editing the same files. The lock names the session; a stale lock (its
	// session is gone) is simply overwritten.
	lockDir := filepath.Join(wd(), ".aih")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		return err
	}
	lockFile := filepath.Join(lockDir, "tmuxloop.lock")
	if old, err := os.ReadFile(lockFile); err == nil {
		name := strings.TrimSpace(string(old))
		if name != "" {
			err := exec.Command("tmux", "has-session", "-t", name).Run()
			if err == nil {
				return fmt.Errorf("this project already has a loop running (tmux session %q); kill it first: tmux kill-session -t %s", name, name)
			}
		}
	}
	name := "friday-loop-" + time.Now().Format("20060102-150405")
	if err := os.WriteFile(lockFile, []byte(name), 0o600); err != nil {
		return err
	}
	promptFile := filepath.Join(os.TempDir(), name+"-prompt.md")
	if err := os.WriteFile(promptFile, []byte(prompt), 0o600); err != nil {
		return err
	}
	logFile := filepath.Join(os.TempDir(), name+".log")
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	// The loop lives in a generated runner script: no nested shell quoting
	// (which bit us once — the prompt collapsed to empty inside sh -c), and
	// no external timeout(1), whose process-group games SIGSTOPped the agent
	// inside a detached tmux pane. The per-iteration cap is enforced inside
	// friday itself via AIH_ITERATION_MINUTES (checked between steps).
	untilPath := until
	if untilPath != "" && !filepath.IsAbs(untilPath) {
		untilPath = filepath.Join(wd(), untilPath)
	}
	maxIters := 500
	singleRun := until == ""
	runner := fmt.Sprintf(`#!/bin/sh
# generated by friday -tmuxloop; safe to delete when the loop is done
LOG=%q
PROMPT=%q
LOCK=%q
BIN=%q
STEPS=%d
ITER_MINUTES=90
MAX_ITERS=%d
UNTIL=%q
i=0
while [ "$i" -lt "$MAX_ITERS" ]; do
  i=$((i + 1))
  echo "===== loop iteration $i =====" >> "$LOG"
  AIH_AUTO_APPROVE_ALL=1 AIH_ITERATION_MINUTES=$ITER_MINUTES AIH_COMMAND_TIMEOUT=${AIH_COMMAND_TIMEOUT:-900} "$BIN" -e "$(cat "$PROMPT")" -steps "$STEPS" 2>&1 | tee -a "$LOG"
  rm -f "$LOCK"
  if [ -n "$UNTIL" ] && [ -f "$UNTIL" ]; then
    echo "loop done: $UNTIL exists" >> "$LOG"
    break
  fi
  if [ -n "$UNTIL" ]; then
    sleep 10
  else
    break
  fi
done
`, logFile, promptFile, lockFile, bin, steps, maxIters, untilPath)
	runnerFile := filepath.Join(os.TempDir(), name+"-run.sh")
	if err := os.WriteFile(runnerFile, []byte(runner), 0o700); err != nil {
		return err
	}
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "/bin/sh", runnerFile).CombinedOutput(); err != nil {
		return fmt.Errorf("tmux new-session: %v: %s", err, strings.TrimSpace(string(out)))
	}
	fmt.Printf("friday tmuxloop started: %s\n", name)
	fmt.Printf("  dir:  %s\n", wd())
	if !singleRun {
		fmt.Printf("  loops: until %s exists (max %d iterations, 90 min each)\n", until, maxIters)
	}
	fmt.Printf("  attach:  tmux attach -t %s   (detach: Ctrl+B then D)\n", name)
	fmt.Printf("  log:     tail -f %s\n", logFile)
	fmt.Printf("  prompt:  %s\n", promptFile)
	fmt.Printf("  steps:   %d (auto-approve ON for this session only)\n", steps)
	return nil
}

func wd() string {
	d, err := os.Getwd()
	if err != nil {
		return "?"
	}
	return d
}

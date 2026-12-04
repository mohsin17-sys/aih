package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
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
	flag.Parse()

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

	// TUI mode: live agent, interactive approvals, FRIDAY branding
	if *execMode == "" {
		if err := tui.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "friday:", err)
			os.Exit(1)
		}
		return
	}

	// ---- headless mode (config auto-approve policy, live streaming) ----
	ag, err := app.NewAgent(wd, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(1)
	}
	cleanup = ag.Shutdown
	defer ag.Shutdown() // covers normal exit and panics

	ag.Messages = append(ag.Messages, providers.Message{Role: "user", Content: *execMode})
	ag.Emit = printEvent

	if err := ag.Run(context.Background(), *maxSteps); err != nil {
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

// Package runners turns [runners.*] config entries into agent tools:
// CLI delegators (claude_run, vibe_run, agy_run, ...) spawn an external
// agent binary with the prompt and return its output; model runners
// (nvidia_run, subq_run) issue one raw OpenAI-compatible completion.
package runners

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"aiharness/config"
	"aiharness/internal/agent"
	"aiharness/internal/providers"
)

const maxOutput = 8000 // runes returned to the planner

// Build returns one ToolHandler per enabled runner, keyed by runner name.
func Build(cfg map[string]config.RunnerCfg) map[string]*agent.ToolHandler {
	out := map[string]*agent.ToolHandler{}
	for name, rc := range cfg {
		if !rc.Enabled {
			continue
		}
		switch {
		case rc.Command != "":
			out[name] = cliTool(name, rc)
		case rc.Model != "" && rc.BaseURL != "":
			out[name] = modelTool(name, rc)
		}
	}
	return out
}

func description(name string, rc config.RunnerCfg, kind string) string {
	if rc.Description != "" {
		return rc.Description
	}
	if kind == "cli" {
		return fmt.Sprintf("Delegate a self-contained task to the %s agent CLI and return its final output. The delegate cannot ask you questions — inline all needed context (file paths, requirements, constraints). Use for an independent second opinion or a scoped sub-task.", name)
	}
	return fmt.Sprintf("Ask the %s model one raw question (no tools, no filesystem — inline any text you need) and return its answer. Good for a cheap second opinion on reasoning or text.", name)
}

func cliTool(name string, rc config.RunnerCfg) *agent.ToolHandler {
	timeout := time.Duration(rc.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	return &agent.ToolHandler{
		Name:        name,
		Description: description(name, rc, "cli"),
		Parameters: map[string]any{
			"prompt": map[string]any{"type": "string", "description": "Complete, self-contained instruction for the delegate agent"},
		},
		Required:  []string{"prompt"},
		Sensitive: true, // delegates can edit files; approval required per call
		Run: func(tc agent.ToolContext, args map[string]any) (string, error) {
			prompt, _ := args["prompt"].(string)
			if prompt == "" {
				return "", fmt.Errorf("prompt is required")
			}
			cmdArgs := make([]string, 0, len(rc.Args))
			for _, a := range rc.Args {
				cmdArgs = append(cmdArgs, strings.ReplaceAll(a, "{prompt}", prompt))
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, rc.Command, cmdArgs...)
			out, err := cmd.CombinedOutput()
			res := strings.TrimSpace(string(out))
			if err != nil {
				if ctx.Err() == context.DeadlineExceeded {
					return "", fmt.Errorf("%s timed out after %s (partial output: %s)", name, timeout, clip(res, 300))
				}
				if res == "" {
					return "", fmt.Errorf("%s failed: %v", name, err)
				}
				// delegate agents often exit non-zero while still producing
				// useful output; surface both instead of discarding
				return fmt.Sprintf("%s exited with error (%v); output:\n%s", name, err, clip(res, maxOutput)), nil
			}
			if res == "" {
				return "(no output)", nil
			}
			return clip(res, maxOutput), nil
		},
	}
}

func modelTool(name string, rc config.RunnerCfg) *agent.ToolHandler {
	timeout := time.Duration(rc.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	client := providers.NewOpenAI(rc.Model, rc.BaseURL, rc.Model, apiKey(rc), timeout)
	return &agent.ToolHandler{
		Name:        name,
		Description: description(name, rc, "model"),
		Parameters: map[string]any{
			"question": map[string]any{"type": "string", "description": "The complete question or text to process"},
		},
		Required:  []string{"question"},
		Sensitive: false, // read-only model call
		Run: func(tc agent.ToolContext, args map[string]any) (string, error) {
			question, _ := args["question"].(string)
			if question == "" {
				return "", fmt.Errorf("question is required")
			}
			res, err := client.CompleteWithUsage(
				"You are a precise assistant answering one question. Answer directly, no preamble.",
				question)
			if err != nil {
				return "", err
			}
			if tc.Emit != nil {
				tc.Emit(agent.Event{Type: "usage", Tool: name, Args: map[string]any{
					"in": res.PromptTokens, "out": res.CompletionToken, "model": rc.Model}})
			}
			return strings.TrimSpace(res.Content), nil
		},
	}
}

// apiKey resolves the runner's API key (inline wins, then key file).
func apiKey(rc config.RunnerCfg) string {
	if rc.APIKey != "" {
		return rc.APIKey
	}
	if rc.APIKeyFile == "" {
		return ""
	}
	m := config.ModelCfg{APIKeyFile: rc.APIKeyFile}
	return m.Key()
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

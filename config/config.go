package config

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// ModelCfg describes one OpenAI-compatible model endpoint. Any provider that
// speaks /chat/completions (Ollama, SubQ, NVIDIA NIM, Mistral's compatible
// endpoint, a LAN mlx-lm server) is configured through this struct.
type ModelCfg struct {
	Provider       string `toml:"provider"` // label only (ollama, subq, ...)
	BaseURL        string `toml:"base_url"` // must include the /v1 suffix
	Model          string `toml:"model"`
	APIKeyFile     string `toml:"api_key_file"`    // path to a file holding the key (~ expanded)
	APIKey         string `toml:"api_key"`         // inline alternative
	TimeoutSeconds int    `toml:"timeout_seconds"` // per-request timeout; 0 = provider default
}

// Key returns the API key: inline value wins, then the key file.
func (m ModelCfg) Key() string {
	if m.APIKey != "" {
		return m.APIKey
	}
	if m.APIKeyFile == "" {
		return ""
	}
	path := m.APIKeyFile
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			path = filepath.Join(home, path[2:])
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// ServiceCfg is one local backend process friday may spawn (e.g. ollama serve).
type ServiceCfg struct {
	Name    string            `toml:"name"`
	Command string            `toml:"command"`
	Args    []string          `toml:"args"`
	Env     map[string]string `toml:"env"`      // extra environment (OLLAMA_MODELS, OLLAMA_CONTEXT_LENGTH, ...)
	Port    int               `toml:"port"`     // readiness probe: TCP port on 127.0.0.1
	LogFile string            `toml:"log_file"` // stdout/stderr sink; default /tmp/friday-<name>.log
}

// BackendsCfg controls local model server lifecycle. When Enabled, friday
// spawns these on launch and tears them down on every exit path so the GPU
// is released for other uses (e.g. gaming).
type BackendsCfg struct {
	Enabled       bool `toml:"enabled"`
	ReleaseOnExit bool `toml:"release_on_exit"`
	// IdleReleaseMinutes applies to `friday mcp-serve`: GPU backends spawned
	// for a task are stopped again after this many idle minutes (0 = 5).
	IdleReleaseMinutes int          `toml:"idle_release_minutes"`
	Services           []ServiceCfg `toml:"services"`
}

// MCPServerCfg is one Model Context Protocol server (stdio transport).
type MCPServerCfg struct {
	Command        string            `toml:"command"`
	Args           []string          `toml:"args"`
	Env            map[string]string `toml:"env"`
	Enabled        bool              `toml:"enabled"`
	Approve        bool              `toml:"approve"` // require y/n before each call (default true)
	TimeoutSeconds int               `toml:"timeout_seconds"`
}

// RunnerCfg is a delegation tool. Two kinds:
//   - CLI runner: Command + Args (with {prompt} placeholder) spawn an
//     external agent binary (claude, vibe, agy, ...) and return its output.
//   - Model runner: Model + BaseURL (+ key) issue one raw OpenAI-compatible
//     completion (nvidia_run, subq_run style).
type RunnerCfg struct {
	Enabled        bool     `toml:"enabled"`
	Description    string   `toml:"description"` // overrides the default tool description
	Command        string   `toml:"command"`     // CLI runner
	Args           []string `toml:"args"`        // CLI runner; {prompt} substituted
	TimeoutSeconds int      `toml:"timeout_seconds"`
	Model          string   `toml:"model"`    // model runner
	BaseURL        string   `toml:"base_url"` // model runner (with /v1)
	APIKeyFile     string   `toml:"api_key_file"`
	APIKey         string   `toml:"api_key"`
}

type Config struct {
	// Legacy planner section: kept for backward compatibility. New configs
	// should use [models.main].
	Planner struct {
		Provider string `toml:"provider"`
		Model    string `toml:"model"`
	} `toml:"planner"`

	// Editor legacy section: local Qwen on mlx-lm. New configs use
	// [models.editor] with any OpenAI-compatible server.
	Editor struct {
		Provider string `toml:"provider"`
		BaseURL  string `toml:"base_url"`
		Model    string `toml:"model"`
	} `toml:"editor"`

	Models struct {
		Main     ModelCfg `toml:"main"`     // primary planner, drives the loop
		Fallback ModelCfg `toml:"fallback"` // used when main is unreachable
		Editor   ModelCfg `toml:"editor"`   // large-content generation
		// Preplan optionally drafts an initial plan before the main model
		// starts executing (e.g. a big-context online model plans, the fast
		// local model drives). Empty = disabled.
		Preplan ModelCfg `toml:"preplan"`
	} `toml:"models"`

	Jev struct {
		Enabled bool `toml:"enabled"`
	} `toml:"jev"`

	Safety struct {
		AutoApproveWrite bool `toml:"auto_approve_write"`
		AutoApproveShell bool `toml:"auto_approve_shell"`
		// AutoApproveAll approves EVERY sensitive call — headless (-e) and
		// the TUI alike — including delegation runners and MCP tools flagged
		// approve = true. Intended for unattended runs. AIH_AUTO_APPROVE_ALL=1
		// overrides it on. The TUI shows a persistent AUTO-APPROVE badge when
		// this is on, so it is never on silently.
		AutoApproveAll bool    `toml:"auto_approve_all"`
		MaxCostUSD     float64 `toml:"max_cost_usd"`
	} `toml:"safety"`

	Backends BackendsCfg `toml:"backends"`

	Runners map[string]RunnerCfg `toml:"runners"`

	MCP struct {
		Servers map[string]MCPServerCfg `toml:"servers"`
	} `toml:"mcp"`

	UI struct {
		Theme string `toml:"theme"`
	} `toml:"ui"`
}

// EditorBaseURL returns the editor endpoint from either the new or legacy
// config shape, with the trailing /v1 guaranteed present.
func (c *Config) EditorBaseURL() string {
	u := c.Models.Editor.BaseURL
	if u == "" {
		u = c.Editor.BaseURL
	}
	if u == "" {
		return ""
	}
	u = strings.TrimSuffix(u, "/")
	if !strings.HasSuffix(u, "/v1") {
		u += "/v1"
	}
	return u
}

// EditorModel returns the editor model name from either config shape.
func (c *Config) EditorModel() string {
	if c.Models.Editor.Model != "" {
		return c.Models.Editor.Model
	}
	return c.Editor.Model
}

// FallbackEnabled reports whether a usable fallback model is configured.
func (c *Config) FallbackEnabled() bool {
	return c.Models.Fallback.Model != "" && c.Models.Fallback.BaseURL != ""
}

func Load() (*Config, error) {
	path := filepath.Join(os.Getenv("HOME"), ".config", "aih", "config.toml")
	var c Config
	if _, err := os.Stat(path); err == nil {
		if _, err := toml.DecodeFile(path, &c); err != nil {
			return nil, err
		}
	}
	// AIH_AUTO_APPROVE_ALL=1 overrides the config file. Used by -tmuxloop so
	// unattended sessions never touch (or leave flipped) the user's config.
	if os.Getenv("AIH_AUTO_APPROVE_ALL") == "1" {
		c.Safety.AutoApproveAll = true
	}
	return &c, nil
}

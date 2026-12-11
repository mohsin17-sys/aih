# FRIDAY (AIH)

**A terminal-based AI coding agent with a hybrid brain: a cloud planner (Mistral) that thinks, a local editor model (Qwen on MLX) that writes, and a routing layer (Jev) that decides who handles what — with you approving every sensitive action.**

FRIDAY reads, writes, and edits files in a real repository, runs shell commands, and reports everything it does live in a terminal UI (TUI), while keeping a full audit trail of every session.

---

## Table of Contents

1. [What FRIDAY does](#what-friday-does)
2. [How it works (the 30-second version)](#how-it-works)
3. [Requirements](#requirements)
4. [Installation](#installation)
5. [Configuration](#configuration)
6. [Usage](#usage)
7. [The approval system (read this!)](#the-approval-system)
8. [The telemetry panel](#the-telemetry-panel)
9. [Branding (custom footer)](#branding)
10. [Maintaining FRIDAY](#maintaining-friday)
11. [Troubleshooting](#troubleshooting)
12. [License](#license)

---

## What FRIDAY does

- **Autonomous coding tasks**: "summarize this repo", "draft a config file", "fix the failing test" — FRIDAY plans multi-step work with tool calls and executes it.
- **File operations**: read, list, and write files (every write requires your approval).
- **Shell commands**: runs commands with a 30-second timeout; read-only commands (like `df -h` or `git status`) run freely, destructive ones are refused outright, everything in between asks first.
- **Pluggable models**: the planner, fallback, and editor roles all speak the OpenAI-compatible protocol — point them at Ollama, SubQ, NVIDIA NIM, mlx-lm, or anything else. When the local model is unreachable, the fallback takes over automatically.
- **MCP tools**: any Model Context Protocol server configured in `[mcp.servers]` is discovered at launch and surfaced as `mcp_<server>_<tool>` — filesystem, docker, playwright, godot, you name it.
- **Delegation runners**: hand a self-contained sub-task to another agent CLI (`claude_run`, `vibe_run`, `agy_run`) or ask a raw remote model (`nvidia_run`, `subq_run`) for a second opinion.
- **GPU releases when you quit**: locally spawned model servers (e.g. `ollama serve`) are torn down on every exit path — normal quit, ctrl+C, SIGTERM, SIGHUP, panic — so the GPU is free for gaming the moment FRIDAY closes.
- **Full audit trail**: every session is written to a `.aih/sessions/*.jsonl` file — every tool call, every result, every approval.

## How it works

```
        your task
            |
            v
   +-----------------+     routing decision      +--------------+
   |  PLANNER        | ---------------------->   | JEV          |
   |  (Mistral API)  |   "which tool handles     | (orchestr.)  |
   |  thinks & plans |    this task?"            +--------------+
   +--------+--------+
            | tool calls
            v
   +----------------------------------------------------------+
   | TOOLS: read_file | list_dir | write_file | run_command   |
   |        generate_edit (-> local Qwen model)               |
   +-----------------------------+----------------------------+
            | sensitive action?
            v
        +------+    approved?    +-----------+
        |  YOU | --------------> | EXECUTION | -> live TUI + JSONL audit
        +------+                 +-----------+
```

## Requirements

- **Go 1.22+** (builds the binary)
- **A planner model**: any OpenAI-compatible endpoint. The shipped default is a local `gpt-oss:20b` via [Ollama](https://ollama.com) with `subq-savant-1.4` as the online fallback — a Mistral key still works via the legacy `[planner]` section.
- **Optional**: local backend services (Ollama, an mlx-lm server). FRIDAY can spawn and tear them down itself — see `[backends]` below.
- **Optional**: a Jev orchestrator endpoint for routing decisions. Without it, `jev_route` is disabled and everything still functions.

## Installation

```
# 1. get the code
git clone https://github.com/mohsin17-sys/aih.git
cd aih

# 2. build (installs the binary as ~/.local/bin/friday)
mkdir -p ~/.local/bin
go build -o ~/.local/bin/friday ./cmd/aih

# 3. make sure ~/.local/bin is on your PATH (one-time setup)
echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.zshrc   # or ~/.bashrc
source ~/.zshrc

# 4. verify
friday --help
```

## Configuration

FRIDAY reads `~/.config/aih/config.toml`. A full annotated example ships in
[`config.example.toml`](config.example.toml). Quick start:

```
mkdir -p ~/.config/aih
cp config.example.toml ~/.config/aih/config.toml
# then edit: set your planner model; everything else has sane defaults
```

The file looks like this (see the example file for every option explained):

```
[models.main]                                  # the model that plans and drives tool calls
provider = "ollama"
base_url = "http://127.0.0.1:11434/v1"
model = "gpt-oss:20b"

[models.fallback]                              # used when main is unreachable
provider = "subq"
base_url = "https://api.subq.ai/v1"
model = "subq-savant-1.4"
api_key_file = "~/.config/opencode/subq.key"

[models.editor]                                # menial/large generation — offloaded to another box on the LAN
provider = "fedora"
base_url = "http://10.0.0.103:11434/v1"
model = "qwen-coder-friday:latest"
timeout_seconds = 600

[backends]                                     # local servers friday owns
enabled = true
release_on_exit = true

[[backends.services]]
name = "ollama"
command = "ollama"
args = ["serve"]
port = 11434

[jev]
enabled = false                                # true if you run a Jev orchestrator

[safety]
auto_approve_write = false         # headless mode only (see below)
auto_approve_shell = false
max_cost_usd = 5.0
```

**Warning — important convention:** every `base_url` must include the `/v1`
suffix (e.g. `http://127.0.0.1:11434/v1`, not `http://127.0.0.1:11434`).
FRIDAY appends paths like `/chat/completions` and `/models` to this base.

API keys come from `api_key_file` (a path, `~` expanded) or inline via
`api_key`. The legacy `[planner]` section (provider `mistral`, key in
`MISTRAL_API_KEY`) still works when `[models.main]` is absent.

### Local backends and GPU release

Anything under `[[backends.services]]` is spawned as its own process group
when FRIDAY starts and killed on **every** exit path: normal quit, ctrl+C,
`kill` (SIGTERM/SIGHUP), and panics. When `release_on_exit = true`, quitting
FRIDAY frees the GPU — safe to close it and launch a game. If the port is
already served by something else, FRIDAY uses it and leaves it alone.

### MCP servers

Each server in `[mcp.servers]` is started over stdio at launch; its tools
appear as `mcp_<server>_<tool>` in the agent's toolset. `approve = true`
(the default) requires a y/n per call; `enabled = false` skips the server.
A server that fails to start never blocks the launch — ask the agent to
call `mcp_status`, or read `/tmp/friday-mcp-<name>.log`.

### Delegation runners

`[runners.*]` entries become tools:

| kind | config | behavior |
|---|---|---|
| CLI | `command` + `args` (`{prompt}` substituted) | spawns the external agent (`claude -p …`, `vibe -p …`, `agy -p …`), returns its output; **approval-gated** |
| model | `model` + `base_url` + key | one raw completion (no tools/filesystem); not gated |

## Usage

**Interactive TUI (the normal way):**

```
cd ~/my-project
friday
```

Type a task, press Enter. Watch the live transcript: `-> tool args` for calls,
`<- result` for outputs, a `run_command -- allow? [y]es / [n]o` prompt when
something needs approval. Type `exit` to quit.

**Headless (single task, scriptable):**

```
cd ~/my-project
friday -e "read go.mod and tell me the module name"
friday -e "draft a config example file" -steps 20
```

In headless mode there are no interactive prompts: the `[safety]` config
decides what runs (`auto_approve_write` / `auto_approve_shell`, both default
`false` — the agent will state limitations instead of doing sensitive things).

Every run leaves an audit trail in `.aih/sessions/<timestamp>.jsonl` — one
JSON event per line, safe to `grep`, `jq`, or commit to git.

## The approval system

Three safety tiers for shell commands:

| Tier | Examples | Behavior |
|---|---|---|
| **Read-only allowlist** | `ls`, `cat`, `df`, `git status`, `head` | Runs immediately, no prompt |
| **Hard-blocked** | `rm -rf /`, `mkfs`, `dd of=/dev/...`, fork bombs, `shutdown` | **Refused always**, even if you approve |
| **Everything else** | `touch`, `sudo ...`, `git push` | interactive prompt (TUI) or config policy (headless) |

All `write_file` calls require approval in the TUI. Chains are analyzed
per-command: `cat a && rm b` is *not* read-only. Commands time out after
30 seconds. Denied agents are told not to retry and to state the limitation
in their answer.

## Watcher reviews (hard rule)

Installed reviewers watch every session automatically. The run loop itself —
not the model — decides when a review fires: every 8 steps (`AIH_WATCH_EVERY`),
after 3 consecutive tool errors, and when the spin guard sees repeated
identical calls.

Reviews are **tiered** to keep them cheap:

- **local tier** — the fast local model (`fast_run`) reviews every periodic
  cycle; sub-second, zero API cost.
- **escalate tier** — cloud CLIs `claude_run` and `agy_run` join trigger
  reviews (errors, spin guard) and confirm any local steer before it applies.
  Watchers of the same tier run in parallel.

A steer verdict is mandatory: it is injected into the model's context as a
`WATCHER STEER` system message, the system prompt forbids continuing the
flagged behaviour, and spin/error state resets so the changed approach starts
clean. A local flag alone never steers while a live cloud reviewer overrules
it; if every cloud watcher is unavailable, the local verdict stands. Verdicts
appear live in the transcript as `⚖ claude_run: ...` (cyan OK, red steer) and
in the panel as **Watch reviews**. Watchers are reviewers only — they cannot
edit files; their verdicts are instructions to the main planner, enforced by
the harness.

## Context compaction

Long sessions (overnight loops) grow the message history without bound, which
inflates every prompt and the KV cache computed from it. When the conversation
passes `AIH_COMPACT_AT` chars (default 40000), older turns are replaced by one
system message holding a **state card** (TASK / DONE / DECISIONS / NEXT /
GOTCHAS) summarized by the preplan model. The last `AIH_COMPACT_KEEP` chars
(default 12000) stay verbatim, tool-call groups are never split, and system
messages (plans, watcher steers) are always kept. Prompt length per step stays
near-constant no matter how long the session runs. Compaction events show as
`⌁` lines in the transcript.

## Lazy MCP servers

No MCP server process is spawned at launch. Every enabled server gets its
gateway tool immediately, but the process starts on the first gateway call or
`mcp_list_tools` — launch stays fast and idle processes are zero. `mcp_status`
reports per-server state: running, not started yet, failed, or disabled.

## The telemetry panel

The right side of the TUI shows live session stats:

- **Tool / Jev / Editor calls, Tools avail, Files changed** — activity counters
- **Tokens in / out** — planner usage for this session (the status bar shows which planner answered: `gpt-oss:20b` or the fallback)
- **Qwen calls / avg** — editor model invocations and mean latency
- **Cost** — set `FRIDAY_PRICE_MTOK=2.0` (dollars per million tokens) before launch to see estimated spend
- **editor dot** — health of your local editor server, re-checked every 15 seconds

## Branding

The TUI footer ("Mo's AI space" by default) is yours to change:

```
# per-invocation
FRIDAY_FOOTER="my workspace" friday

# permanently
echo "my workspace" > ~/.config/friday/footer.txt
```

## Maintaining FRIDAY

**Update to the latest version:**

```
cd aih                              # wherever you cloned it
git pull
go build -o ~/bin/friday ./cmd/aih
```

**Rebuild after changing any Go source:** same `go build` command. The
binary is a single static file; no runtime dependencies beyond your config.

**Check code health before/after hacking on it:**

```
go vet ./...
go build ./...
```

**Where things live (source map):**

| Path | Purpose |
|---|---|
| `cmd/aih/main.go` | entry point, TUI/headless dispatch, session logging, signal-safe shutdown |
| `internal/app/app.go` | constructs the agent (planner chain, tools, MCP, backends, approvals) |
| `internal/agent/loop.go` | the agent loop, event stream, approval gate |
| `internal/agent/shell.go` | command execution: tiers, timeout, truncation |
| `internal/agent/editor.go` | generate_edit -> local editor offload |
| `internal/agent/jevtool.go` | jev_route routing consultation |
| `internal/providers/planner.go` | Planner interface, OpenAI-compatible client, fallback Chain |
| `internal/providers/mistral.go` | legacy Mistral planner client (usage-aware) |
| `internal/providers/mlx.go` | legacy mlx-lm client (usage + latency + health) |
| `internal/backends/backends.go` | local model server lifecycle: spawn, health, teardown (GPU release) |
| `internal/mcp/mcp.go` | MCP stdio client: initialize, tools/list, tools/call, teardown |
| `internal/runners/runners.go` | delegation runners (claude_run, vibe_run, agy_run, nvidia_run, subq_run) |
| `internal/tui/` | the terminal UI |
| `config/config.go` | config loading (`~/.config/aih/config.toml`) |

**Session audit files** accumulate in each project's `.aih/sessions/`. They
are plain JSONL; delete old ones freely, or add `.aih/` to your project's
`.gitignore` if you don't want them committed.

## Troubleshooting

**`friday: command not found`** — `~/bin` isn't on your PATH (see Installation
step 3), or open a new terminal after editing your rc file.

**`config: ...` error on launch** — your `~/.config/aih/config.toml` has a
TOML syntax error. Compare against `config.example.toml`; common causes: a
missing quote, or a section header like `[planner]` misspelled.

**Mistral calls fail (`mistral HTTP 401`)** — `MISTRAL_API_KEY` isn't set or
has expired. Check: `echo ur1W6utY62J0qvnVMZlUiN2eM0u6dNDN`. In the TUI the key comes from
the environment you launched it from.

**qwen dot shows "down" in the status bar but the model works** — the health
check pings `<base_url>/models`. Remember the convention: `base_url` **must
end in `/v1`**. Test it yourself: `curl -s http://YOUR-HOST:8080/v1/models`
should return a JSON model list within a couple of seconds. If the MLX server
is on another machine (e.g. over Tailscale), make sure it's reachable and not
sleeping.

**`generate_edit` errors like `Post ".../chat/completions": connection refused`**
— the mlx-lm server is down or the URL is wrong. Start it with
`mlx_lm.server --model mlx-community/Qwen2.5-Coder-14B-Instruct-4bit` (on the
Mac serving the model) and verify with the curl above. FRIDAY's planner will
often retry with a rephrased request and recover on its own.

**Qwen generation seems slow** — check `Qwen avg` in the telemetry panel.
Tens of seconds for a 200+ line file is normal for a 14B model on a Mac.
The agent retries failed calls automatically; a single failed attempt
followed by a success shows up as `Editor calls: 2, Qwen calls: 1`.

**Commands "hang"** — they don't; every command dies at 30 seconds and the
result line says `(timed out after 30s; partial output above)`.

**A command I expected to run was refused** — it matched a hard-blocked
pattern (see the approval table). FRIDAY refuses unrecoverable destruction
outright; rephrase the task (e.g. delete a *specific* path, not `/`).

**Text selection / copying in the TUI doesn't work** — hold **Shift** while
dragging to select (bypasses the TUI's keyboard handling in most terminals).
For long outputs you need to copy, use headless mode instead:
`friday -e "..."` prints plain scrolling text.

**Weird characters or clipped output** — long answers are word-wrapped to
your terminal width; resize the window or use a bigger font. If lines look
garbled, ensure your terminal supports UTF-8 and has a Nerd Font for the
arrow/dot glyphs.

**Debugging the TUI itself** — stdout is captured by the TUI, so
`fmt.Println` debugging goes nowhere. Write to a log file instead
(`/tmp/friday-debug.log` is the convention in this project).

**Something else** — check the session JSONL (`.aih/sessions/`) for the exact
event sequence, then file an issue with the relevant lines.

## License

MIT — see [LICENSE](LICENSE).

## Known trap: writing loop prompt files from an agent shell

`-tmuxloop` prompt files (and any hand-edited `*-prompt.md`) contain backticks. If an
agent rewrites one with an UNQUOTED heredoc (`cat > f <<EOF`) or a double-quoted
string, the shell executes the backticked phrases as command substitution and the
prompt arrives silently mangled — e.g. "NEVER  — it is merged and dead" with the
branch name gone. This bit the 2026-12-05 overnight run (had to kill the iteration
and restart with a fixed file).

Rule: always write/edit prompt files with a QUOTED delimiter (`cat > f <<'EOF'`)
or with `perl -pi -e` / python. Verify with `grep -c '\`' <file>` that expected
backticked phrases survived before starting/restarting a loop.

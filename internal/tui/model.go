package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"aiharness/config"
	"aiharness/internal/agent"
	"aiharness/internal/app"
	"aiharness/internal/providers"

	"net/http"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

var (
	// Panels: rounded (btop/glow convention), with a state-reactive chat
	// border — the frame glows by what friday is doing right now.
	borderStyle    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder())
	titleStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Bold(true)
	userStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	assistantStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("46"))
	toolStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("51"))
	resultStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	jevStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("226"))
	errStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	watchStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("87")) // bright cyan — watcher reviews
	okStyle        = lipgloss.NewStyle().Foreground(lipgloss.Color("84"))
	askStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("213")).Bold(true)
	inputStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	statusStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("250"))
	hintStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	thinkStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))

	// FRIDAY branding — Blade Runner neon: magenta glow, cyan chrome, dark
	// purple shadows.
	neonStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("201")).Bold(true)
	shadowStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("93"))
	footerStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("46"))
	layerDotStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("201")) // lit dot
	layerNameSty  = lipgloss.NewStyle().Foreground(lipgloss.Color("231")) // model name on the purple segment
	layerOffStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("245")) // dark layer

	// HUD section styling: section headers in cyan chrome, green dot =
	// healthy, amber dot = down, plain model names.
	sectionStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("51")).Bold(true)
	upStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("84"))
	downStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	kvKeyStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))

	// Title chips (reference shot: " Chat " tag in the border) and the
	// powerline status bar (vim-airline/lazygit convention): colored blocks
	// with  separators, semantic colors only.
	titleTagStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("231")).
			Background(lipgloss.Color("57")).
			Bold(true).Padding(0, 1)
	pwBrandStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("16")).
			Background(lipgloss.Color("201")).Bold(true).Padding(0, 1)
	pwLightsStyle = lipgloss.NewStyle().
			Background(lipgloss.Color("57")).Padding(0, 1)
	pwThinkStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("16")).
			Background(lipgloss.Color("214")).Bold(true).Padding(0, 1)
	pwHintStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("250")).
			Background(lipgloss.Color("236")).Padding(0, 1)
	pwFootStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("16")).
			Background(lipgloss.Color("240")).Padding(0, 1)
)

const (
	sidePanelWidth = 32
	maxSteps       = 40
)

// bannerLines spells FRIDAY in ANSI-Shadow block letters.
var bannerLines = []string{
	" _____ ____  ___ ____    _ __   __",
	"|  ___|  _ \\|_ _|  _ \\  / \\\\ \\ / /",
	"| |_  | |_) || || | | |/ _ \\\\ V / ",
	"|  _| |  _ < | || |_| / ___ \\| |  ",
	"|_|   |_| \\_\\___|____/_/   \\_\\_|  ",
	"                                  ",
}

// footerText returns the editable branding footer:
// env FRIDAY_FOOTER > ~/.config/friday/footer.txt > default.
func footerText() string {
	if v := os.Getenv("FRIDAY_FOOTER"); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil {
		if b, err := os.ReadFile(filepath.Join(home, ".config", "friday", "footer.txt")); err == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				return s
			}
		}
	}
	return "Mo's AI space"
}

// branding renders the FRIDAY banner with a subtle one-cell dark-purple
// shadow, followed by the italic footer line.
func branding() string {
	rows := make([][]rune, len(bannerLines))
	width := 0
	for i, l := range bannerLines {
		rows[i] = []rune(l)
		if len(rows[i]) > width {
			width = len(rows[i])
		}
	}

	var b strings.Builder
	for r := 0; r < len(rows)+1; r++ { // +1: shadow spills one row below
		for c := 0; c < width+2; c++ {
			// bright glyph at (r, c)
			if r < len(rows) && c < len(rows[r]) && rows[r][c] != ' ' {
				b.WriteString(neonStyle.Render(string(rows[r][c])))
				continue
			}
			// shadow glyph: banner line r-1 shifted one column right
			sr, sc := r-1, c-1
			if sr >= 0 && sr < len(rows) && sc >= 0 && sc < len(rows[sr]) && rows[sr][sc] != ' ' {
				b.WriteString(shadowStyle.Render(string(rows[sr][sc])))
				continue
			}
			b.WriteString(" ")
		}
		b.WriteString("\n")
	}
	b.WriteString(footerStyle.Render("        "+footerText()) + "\n\n")
	return b.String()
}

// ---- messages ----

// layerMsg reports one model layer's health after a ping.
type layerMsg struct {
	name string
	up   bool
}

type agentEventMsg agent.Event
type agentDoneMsg struct{ err error }
type approvalReqMsg struct{ req agent.ApprovalRequest }

type Model struct {
	width, height int
	input         textinput.Model
	vp            viewport.Model
	transcript    string // copy-safe
	spin          spinner.Model

	ag     *agent.Agent
	events chan agent.Event

	approvalReqs chan agent.ApprovalRequest
	approvalRes  chan bool
	pending      *agent.ApprovalRequest
	autoApprove  bool // config/env auto-approve: no y/n prompts, badge shown

	thinking      bool
	thinkingStart time.Time
	bannerShown   bool
	layaCalls     int
	mcpCalls      int
	runnerCalls   int
	editorCalls   int
	toolCalls     int
	watcherCalls  int
	filesChanged  []string
	clipWidth     int
	ready         bool
	quitting      bool

	// telemetry
	tokensIn    int
	tokensOut   int
	qwenCalls   int
	qwenMsTotal int64
	// model layers: health lights in the status bar, config-ordered
	// (main, fallback, editor, then local backend tiers like mlx/embedder).
	layers []layerState
	// per-model token usage, insertion-ordered for the side panel
	tokByModel map[string][2]int
	tokOrder   []string
}

// layerState is one monitored endpoint with its display name and model.
type layerState struct {
	name  string // short label shown in the status bar
	model string // model name shown next to the light
	url   string // base to probe (…/v1/models)
	key   string // optional bearer token
	up    bool
}

// New builds the TUI model with a live agent. With auto-approve on
// (config [safety] auto_approve_all, or AIH_AUTO_APPROVE_ALL=1), the
// agent runs with the config's approval policy instead of the interactive
// y/n prompt — intended for unattended sessions; the status bar shows a
// persistent AUTO-APPROVE badge so it is never on silently.
func New(wd string) (Model, error) {
	reqs := make(chan agent.ApprovalRequest)
	res := make(chan bool)

	cfg, cfgErr := config.Load()
	autoApprove := os.Getenv("AIH_AUTO_APPROVE_ALL") == "1" ||
		(cfgErr == nil && cfg.Safety.AutoApproveAll)

	var ag *agent.Agent
	var err error
	if autoApprove {
		// nil approver → app.NewAgent applies the config safety policy,
		// which with auto_approve_all approves every sensitive call.
		ag, err = app.NewAgent(wd, nil)
	} else {
		ag, err = app.NewAgent(wd, func(r agent.ApprovalRequest) bool {
			reqs <- r
			return <-res
		})
	}
	if err != nil {
		return Model{}, err
	}

	ti := textinput.New()
	ti.Placeholder = "ask friday anything…"
	ti.Prompt = "❯ "
	ti.CharLimit = 0
	ti.Focus()

	var layers []layerState
	if cfgErr == nil {
		layers = layersFromConfig(cfg)
	}

	sp := spinner.New()
	sp.Spinner = spinner.MiniDot
	sp.Style = thinkStyle

	return Model{
		input:        ti,
		autoApprove:  autoApprove,
		vp:           viewport.New(0, 0),
		ag:           ag,
		events:       make(chan agent.Event, 64),
		approvalReqs: reqs,
		approvalRes:  res,
		layers:       layers,
		spin:         sp,
	}, nil
}

func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{textinput.Blink, m.spin.Tick}
	for _, l := range m.layers {
		cmds = append(cmds, pingLayer(l))
	}
	return tea.Batch(cmds...)
}

// layersFromConfig lists every model layer worth a health light: main,
// fallback (if configured), editor, and every local backend that owns a port
// (mlx fast tier, llama.cpp embedder, …).
func layersFromConfig(cfg *config.Config) []layerState {
	var ls []layerState
	if cfg.Models.Main.BaseURL != "" {
		ls = append(ls, layerState{name: "main", model: cfg.Models.Main.Model,
			url: strings.TrimSuffix(cfg.Models.Main.BaseURL, "/"), key: cfg.Models.Main.Key()})
	}
	if cfg.FallbackEnabled() {
		ls = append(ls, layerState{name: "fallback", model: cfg.Models.Fallback.Model,
			url: strings.TrimSuffix(cfg.Models.Fallback.BaseURL, "/"), key: cfg.Models.Fallback.Key()})
	}
	if u := cfg.EditorBaseURL(); u != "" {
		ls = append(ls, layerState{name: "editor", model: cfg.EditorModel(), url: u, key: cfg.Models.Editor.Key()})
	}
	for _, svc := range cfg.Backends.Services {
		if svc.Port == 0 {
			continue
		}
		model := ""
		for i, a := range svc.Args {
			if a == "--model" && i+1 < len(svc.Args) {
				model = svc.Args[i+1]
			}
		}
		if strings.HasSuffix(strings.ToLower(model), ".gguf") {
			model = strings.TrimSuffix(filepath.Base(model), filepath.Ext(model))
		}
		ls = append(ls, layerState{name: svc.Name, model: model,
			url: fmt.Sprintf("http://127.0.0.1:%d", svc.Port)})
	}
	return ls
}

// pingLayer probes one layer every 15s and reports its health.
func pingLayer(l layerState) tea.Cmd {
	return tea.Tick(15*time.Second, func(time.Time) tea.Msg {
		req, err := http.NewRequest(http.MethodGet, l.url+"/v1/models", nil)
		if err != nil {
			return layerMsg{name: l.name, up: false}
		}
		if l.key != "" {
			req.Header.Set("Authorization", "Bearer "+l.key)
		}
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
		if err != nil {
			return layerMsg{name: l.name, up: false}
		}
		resp.Body.Close()
		return layerMsg{name: l.name, up: resp.StatusCode == 200}
	})
}

// waitEvent blocks until the next agent event.
func waitEvent(ch chan agent.Event) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return agentDoneMsg{}
		}
		return agentEventMsg(ev)
	}
}

// waitApproval blocks until the agent asks for approval.
func waitApproval(ch chan agent.ApprovalRequest) tea.Cmd {
	return func() tea.Msg {
		r, ok := <-ch
		if !ok {
			return nil
		}
		return approvalReqMsg{r}
	}
}

// startAgent runs the agent loop in the background until it completes.
func (m Model) startAgent() tea.Cmd {
	ag := m.ag
	return func() tea.Msg {
		err := ag.Run(context.Background(), maxSteps)
		return agentDoneMsg{err}
	}
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.ready = true
		m.layout()
		if !m.bannerShown && m.vp.Width >= 48 {
			m.appendTranscript(branding())
			m.bannerShown = true
		}
		return m, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd

	case layerMsg:
		for i := range m.layers {
			if m.layers[i].name == msg.name {
				m.layers[i].up = msg.up
			}
		}
		for _, l := range m.layers {
			if l.name == msg.name {
				return m, pingLayer(l)
			}
		}
		return m, nil

	case agentEventMsg:
		m.renderEvent(agent.Event(msg))
		if m.thinking || len(m.events) > 0 {
			return m, waitEvent(m.events)
		}
		return m, nil

	case approvalReqMsg:
		m.pending = &msg.req
		m.input.Blur()
		m.appendTranscript(askStyle.Render("🔑 "+msg.req.Tool+" — allow? [y]es / [n]o") + "\n")
		return m, nil

	case agentDoneMsg:
		m.thinking = false
		m.input.Focus()
		if msg.err != nil {
			m.appendTranscript(errStyle.Render("✗ agent error: "+firstLine(msg.err.Error())) + "\n\n")
		}
		if len(m.events) > 0 {
			return m, waitEvent(m.events)
		}
		return m, nil

	case tea.KeyMsg:
		// approval prompt takes priority over all other keys
		if m.pending != nil {
			switch strings.ToLower(msg.String()) {
			case "y":
				m.approvalRes <- true
				m.appendTranscript(okStyle.Render("✓ approved") + "\n")
				m.pending = nil
				m.input.Focus()
				return m, waitApproval(m.approvalReqs)
			case "n", "esc":
				m.approvalRes <- false
				m.appendTranscript(errStyle.Render("✗ denied") + "\n")
				m.pending = nil
				m.input.Focus()
				return m, waitApproval(m.approvalReqs)
			}
			return m, nil // swallow everything else while pending
		}

		switch msg.Type {
		case tea.KeyCtrlC, tea.KeyEsc:
			m.quitting = true
			return m, tea.Quit
		case tea.KeyEnter:
			if m.thinking {
				return m, nil
			}
			line := strings.TrimSpace(m.input.Value())
			m.input.SetValue("")
			if line == "" {
				return m, nil
			}
			if line == "exit" || line == "quit" {
				m.quitting = true
				return m, tea.Quit
			}
			m.ag.Messages = append(m.ag.Messages, providers.Message{Role: "user", Content: line})
			m.appendTranscript(userStyle.Render("you: ") + clip(line, maxInt(10, m.clipWidth)) + "\n")
			m.thinking = true
			m.thinkingStart = time.Now()
			m.input.Blur()
			m.ag.Emit = func(ev agent.Event) { m.events <- ev }
			return m, tea.Batch(m.startAgent(), waitEvent(m.events), waitApproval(m.approvalReqs))
		}
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.vp, cmd = m.vp.Update(msg)
	return m, cmd
}

// renderEvent styles one agent event into the transcript and updates counters.
func (m *Model) renderEvent(ev agent.Event) {
	switch ev.Type {
	case "tool_call":
		m.toolCalls++
		switch {
		case ev.Tool == "jev_route" || strings.HasPrefix(ev.Tool, "mcp_laya"):
			m.layaCalls++
		case strings.HasPrefix(ev.Tool, "mcp_"):
			m.mcpCalls++
		case ev.Tool == "delegate_parallel":
			if calls, ok := ev.Args["calls"].([]any); ok {
				m.runnerCalls += len(calls)
			} else {
				m.runnerCalls++
			}
		case strings.HasSuffix(ev.Tool, "_run"):
			m.runnerCalls++
		}
		switch ev.Tool {
		case "generate_edit":
			m.editorCalls++
		case "write_file":
			p := ""
			if v, ok := ev.Args["file_path"].(string); ok {
				p = v
			} else if v, ok := ev.Args["path"].(string); ok {
				p = v
			}
			if p != "" {
				m.filesChanged = appendUnique(m.filesChanged, p)
			}
		}
		m.appendTranscript(toolStyle.Render("→ "+ev.Tool+" "+clip(marshalArgs(ev.Args), maxInt(10, m.clipWidth-4))) + "\n")

	case "tool_result":
		style := resultStyle
		if ev.Tool == "jev_route" {
			style = jevStyle
		}
		m.appendTranscript(style.Render("← "+clip(firstLine(ev.Result), maxInt(10, m.clipWidth-2))) + "\n")

	case "error":
		m.appendTranscript(errStyle.Render("✗ "+ev.Tool+": "+clip(firstLine(ev.Result), maxInt(10, m.clipWidth-2))) + "\n")

	case "compact":
		m.appendTranscript(watchStyle.Render("⌁ "+clip(firstLine(ev.Result), maxInt(10, m.clipWidth-3))) + "\n")

	case "watcher":
		// Pseudo-event from the loop: a review is starting (not counted).
		if ev.Tool == "trigger" {
			m.appendTranscript(watchStyle.Render("⚖ watchers reviewing ("+clip(firstLine(ev.Result), maxInt(10, m.clipWidth-24))+")") + "\n")
			return
		}
		m.watcherCalls++
		style := watchStyle
		if strings.HasPrefix(ev.Result, "LOOP") ||
			strings.HasPrefix(ev.Result, "HALLUCINATION") ||
			strings.HasPrefix(ev.Result, "WRONG_APPROACH") ||
			strings.HasPrefix(ev.Result, "unavailable") {
			style = errStyle
		}
		m.appendTranscript(style.Render("⚖ "+ev.Tool+": "+clip(firstLine(ev.Result), maxInt(10, m.clipWidth-4))) + "\n")

	case "assistant":
		m.appendTranscript(assistantStyle.Render(wrap(ev.Content, m.clipWidth)) + "\n\n")

	case "usage":
		in, _ := ev.Args["in"].(int)
		out, _ := ev.Args["out"].(int)
		// which model produced this usage?
		model, _ := ev.Args["model"].(string)
		if model == "" {
			model, _ = ev.Args["planner"].(string)
		}
		if model == "" {
			switch ev.Tool {
			case "qwen":
				model = "editor"
			case "planner", "preplan":
				model = ev.Tool
			default:
				model = ev.Tool
			}
		}
		m.addModelTokens(model, in, out)
		if ev.Tool == "qwen" {
			m.qwenCalls++
			var ms int64
			switch v := ev.Args["ms"].(type) {
			case int:
				ms = int64(v)
			case int64:
				ms = v
			case float64:
				ms = int64(v)
			}
			m.qwenMsTotal += ms
		} else {
			m.tokensIn += in
			m.tokensOut += out
		}
	}
}

// addModelTokens accumulates per-model token usage for the side panel.
func (m *Model) addModelTokens(model string, in, out int) {
	if m.tokByModel == nil {
		m.tokByModel = map[string][2]int{}
	}
	t, ok := m.tokByModel[model]
	if !ok {
		m.tokOrder = append(m.tokOrder, model)
	}
	m.tokByModel[model] = [2]int{t[0] + in, t[1] + out}
}

// appendTranscript adds styled content and refreshes the viewport.
func (m *Model) appendTranscript(styled string) {
	m.transcript += styled
	m.vp.SetContent(m.transcript)
	m.vp.GotoBottom()
}

// layout sizes the viewport after a resize.
func (m *Model) layout() {
	leftWidth := m.width - sidePanelWidth - 4
	if leftWidth < 20 {
		leftWidth = 20
	}
	vpHeight := m.height - 6
	if vpHeight < 3 {
		vpHeight = 3
	}
	m.vp.Width = leftWidth - 2
	m.vp.Height = vpHeight
	m.clipWidth = m.vp.Width - 8
	m.vp.GotoBottom()
}

func (m Model) View() string {
	if m.quitting {
		return "happy friday. bye.\n"
	}
	if !m.ready {
		return "loading…"
	}

	// State-reactive frames (contextual intelligence): the chat panel border
	// glows by what friday is doing — violet idle, amber working, magenta
	// approval. The side panel stays calm; the input row is dim chrome.
	frame := "129"
	if m.pending != nil {
		frame = "201"
	} else if m.thinking {
		frame = "214"
	}
	chatBorder := borderStyle.BorderForeground(lipgloss.Color(frame))

	left := chatBorder.
		Width(m.vp.Width + 2).
		Height(m.vp.Height + 2).
		Render(lipgloss.JoinVertical(lipgloss.Left,
			titleTagStyle.Render(" FRIDAY "),
			m.vp.View(),
		))

	right := borderStyle.BorderForeground(lipgloss.Color("93")).
		Width(sidePanelWidth).
		Height(m.vp.Height + 2).
		Render(lipgloss.JoinVertical(lipgloss.Left,
			titleTagStyle.Render(" Context "),
			strings.Join(m.sideLines(), "\n"),
		))

	inputRow := borderStyle.BorderForeground(lipgloss.Color("240")).
		Width(m.width - 2).
		Render(inputStyle.Render("  " + m.input.View()))

	// Blade Runner layer lights: a lit magenta dot with the model name for
	// each healthy layer; dim when down. The lights never disappear: thinking
	// and approvals render as extra powerline segments, never a takeover.
	var lights strings.Builder
	for _, l := range m.layers {
		short := clip(l.model, 24)
		if l.up {
			lights.WriteString(" " + layerDotStyle.Render("●") + layerNameSty.Render(" "+short))
		} else {
			lights.WriteString(" " + layerOffStyle.Render("○ "+short))
		}
	}
	lightsSeg := pwLightsStyle.Render(lights.String())

	// Powerline status bar (lazygit/airline convention): semantic blocks with
	//  separators — brand, state, lights, then the progressive-disclosure
	// key hints and the editable footer on the right.
	segments := []string{pwBrandStyle.Render("◤ FRIDAY"), lightsSeg}
	if m.autoApprove {
		// Never silent: unattended auto-approve stays on the bar.
		segments = append(segments, errStyle.Render("AUTO-APPROVE"))
	}
	switch {
	case m.pending != nil:
		segments = append(segments, pwThinkStyle.Render("🔑 y / n: "+m.pending.Tool))
	case m.thinking:
		elapsed := time.Since(m.thinkingStart).Truncate(time.Second)
		segments = append(segments, pwThinkStyle.Render(m.spin.View()+" thinking "+elapsed.String()))
	}
	hints := pwHintStyle.Render("enter send · ctrl+c quit")
	if !m.autoApprove {
		hints = pwHintStyle.Render("enter send · y/n approve · ctrl+c quit")
	}
	foot := pwFootStyle.Render(footerText())
	gap := strings.Repeat(" ", maxInt(1, m.width-ansiWidth(segments)-lipgloss.Width(hints)-lipgloss.Width(foot)))
	var line strings.Builder
	for i, seg := range segments {
		if i > 0 {
			line.WriteString(pwBrandStyle.Render(""))
		}
		line.WriteString(seg)
	}
	status := line.String() + gap + hints + foot

	return lipgloss.JoinVertical(lipgloss.Left,
		lipgloss.JoinHorizontal(lipgloss.Top, left, " ", right),
		inputRow,
		status,
	)
}

// sideLines builds the live context panel, structured like the reference
// HUD: a Layers section with tier dots first, then Context, then Session.
func (m Model) sideLines() []string {
	lines := []string{sectionStyle.Render("Layers")}
	for _, l := range m.layers {
		name := clip(l.model, sidePanelWidth-16)
		if l.up {
			lines = append(lines, " "+upStyle.Render("●")+" "+clip(l.name, 9)+" "+name)
		} else {
			lines = append(lines, " "+downStyle.Render("○")+" "+clip(l.name, 9)+" "+name)
		}
	}
	lines = append(lines, "", sectionStyle.Render("Context"),
		fmt.Sprintf("Tool calls:  %d", m.toolCalls),
		fmt.Sprintf("MCP calls:   %d", m.mcpCalls),
		fmt.Sprintf("Delegations: %d", m.runnerCalls),
		watchStyle.Render(fmt.Sprintf("Watch reviews: %d", m.watcherCalls)),
		fmt.Sprintf("Laya calls:  %d", m.layaCalls),
		fmt.Sprintf("Editor calls:%d", m.editorCalls),
		"",
		fmt.Sprintf("Files changed: %d", len(m.filesChanged)),
	)
	// per-model usage: local main, online preplan/fallback, editor, runners
	if len(m.tokOrder) > 0 {
		lines = append(lines, "", sectionStyle.Render("By model:"))
		for _, name := range m.tokOrder {
			t := m.tokByModel[name]
			lines = append(lines, fmt.Sprintf("  %s %s/%s",
				clip(name, sidePanelWidth-14), human(t[0]), human(t[1])))
		}
	}
	lines = append(lines,
		"",
		sectionStyle.Render("Session"),
		fmt.Sprintf("Tokens in:  %s %s", meter(m.tokensIn, meterMax), human(m.tokensIn)),
		fmt.Sprintf("Tokens out: %s %s", meter(m.tokensOut, meterMax), human(m.tokensOut)),
		fmt.Sprintf("Editor avg: %s", avgMs(m.qwenMsTotal, m.qwenCalls)),
		fmt.Sprintf("Cost:       %s", costStr(m.tokensIn, m.tokensOut)),
	)
	if m.thinking {
		lines = append(lines, thinkStyle.Render(fmt.Sprintf("working %s",
			time.Since(m.thinkingStart).Truncate(time.Second))))
	}
	for _, f := range m.filesChanged {
		lines = append(lines, "  "+clip(f, sidePanelWidth-4))
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = "  " + l
	}
	return out
}

// ---- small helpers ----

// meterMax caps the session token meters (10 cells each side-panel row).
const meterMax = 200_000

// meter renders a k9s-style inline bar: filled cells first, dim cells after.
func meter(v, max int) string {
	const cells = 10
	if max < 1 {
		max = 1
	}
	filled := v * cells / max
	if filled > cells {
		filled = cells
	}
	bar := upStyle.Render(strings.Repeat("▮", filled)) +
		kvKeyStyle.Render(strings.Repeat("▯", cells-filled))
	return bar
}

// ansiWidth sums the printable widths of already-rendered segments.
func ansiWidth(segments []string) int {
	w := 0
	for _, s := range segments {
		w += lipgloss.Width(s)
	}
	return w
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return "…"
	}
	return string(r[:n-1]) + "…"
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

func marshalArgs(args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	b, err := json.Marshal(args)
	if err != nil {
		return ""
	}
	return string(b)
}

func appendUnique(list []string, s string) []string {
	for _, v := range list {
		if v == s {
			return list
		}
	}
	return append(list, s)
}

// wrap folds s into lines of at most n runes, breaking on spaces where
// possible. Full text is preserved — the viewport scrolls.
func wrap(s string, n int) string {
	if n < 8 {
		n = 8
	}
	var out []string
	for _, para := range strings.Split(s, "\n") {
		line := ""
		for _, word := range strings.Fields(para) {
			switch {
			case line == "":
				line = word
			case len([]rune(line))+1+len([]rune(word)) <= n:
				line += " " + word
			default:
				out = append(out, line)
				line = word
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// human formats token counts compactly.
func human(n int) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprintf("%d", n)
}

func avgMs(total int64, calls int) string {
	if calls == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1fs", float64(total)/float64(calls)/1000)
}

func costStr(in, out int) string {
	p := os.Getenv("FRIDAY_PRICE_MTOK")
	if p == "" {
		return "—  (set $/MTok)"
	}
	var price float64
	fmt.Sscanf(p, "%f", &price)
	return fmt.Sprintf("$%.4f", float64(in+out)/1e6*price)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// Run starts the FRIDAY TUI with a live agent for the current directory.
func Run() error {
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	model, err := New(wd)
	if err != nil {
		return err
	}
	p := tea.NewProgram(model, tea.WithAltScreen())
	_, err = p.Run()
	// every exit path releases spawned backends (GPU) and MCP servers
	model.ag.Shutdown()
	return err
}

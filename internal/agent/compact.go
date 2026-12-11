package agent

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"aiharness/internal/providers"
)

// Context compaction: long sessions (overnight loops especially) grow
// Messages without bound, which inflates every subsequent prompt and the
// KV cache computed from it. When the conversation passes compactAt()
// characters, older turns are replaced by ONE system message holding a
// structured state card produced by the summarizer planner. Recent turns
// stay verbatim. The prompt per step therefore stays near-constant no
// matter how long the session runs.
//
// Summaries replace only NON-system history: system messages (plans,
// watcher steers) are small, mandatory instructions and are always kept.

// compactAt returns the conversation size in chars that triggers compaction.
func compactAt() int {
	if v, err := strconv.Atoi(os.Getenv("AIH_COMPACT_AT")); err == nil && v > 0 {
		return v
	}
	return 40000
}

// compactKeep returns how many chars of recent conversation stay verbatim.
func compactKeep() int {
	if v, err := strconv.Atoi(os.Getenv("AIH_COMPACT_KEEP")); err == nil && v > 0 {
		return v
	}
	return 12000
}

const stateCardPrompt = `Compress the agent transcript below into a STATE CARD for continuing the session seamlessly.
Sections (omit empty ones):
TASK — what was asked
DONE — facts only: files changed, commands run, real results observed
DECISIONS — approach choices already made (do not relitigate)
NEXT — the exact next open steps
GOTCHAS — errors hit, things that failed and must not be retried as-is
Facts only, no prose, under 1500 characters total.`

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// msgWeight is the approximate context cost of one message.
func msgWeight(m providers.Message) int {
	w := len(m.Content) + 64
	for _, tc := range m.ToolCalls {
		w += len(tc.Function.Name) + len(tc.Function.Arguments) + 32
	}
	return w
}

// safeBoundary advances cut until Messages[cut] can legally start a kept
// window: a user message, or an assistant message with no pending tool
// calls. Cutting anywhere else orphans tool results from their calls and
// OpenAI-format endpoints reject the sequence.
func safeBoundary(msgs []providers.Message, cut int) int {
	for cut < len(msgs) {
		m := msgs[cut]
		if m.Role == "user" || (m.Role == "assistant" && len(m.ToolCalls) == 0) {
			return cut
		}
		cut++
	}
	return len(msgs)
}

func renderTranscript(msgs []providers.Message, maxChars int) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case "assistant":
			if len(m.ToolCalls) > 0 {
				var names []string
				for _, tc := range m.ToolCalls {
					args := clip(tc.Function.Arguments, 120)
					names = append(names, tc.Function.Name+"("+args+")")
				}
				fmt.Fprintf(&b, "assistant calls: %s\n", strings.Join(names, "; "))
			}
			if c := strings.TrimSpace(m.Content); c != "" {
				fmt.Fprintf(&b, "assistant: %s\n", clip(c, 300))
			}
		case "tool":
			fmt.Fprintf(&b, "tool(%s): %s\n", m.Name, clip(firstLine(m.Content), 300))
		case "user":
			fmt.Fprintf(&b, "user: %s\n", clip(m.Content, 500))
		case "system":
			fmt.Fprintf(&b, "system: %s\n", clip(m.Content, 200))
		}
	}
	return clip(b.String(), maxChars)
}

// compactIfNeeded replaces older history with a state card when the
// conversation grows past the threshold. Failures are non-fatal: the next
// step retries.
func (a *Agent) compactIfNeeded(ctx context.Context) {
	if a.Summarizer == nil {
		return
	}
	total := 0
	for _, m := range a.Messages {
		total += msgWeight(m)
	}
	if total < compactAt() {
		return
	}

	// Walk back from the newest message until keepRecent chars collected.
	keep := 0
	cut := len(a.Messages)
	for cut > 0 && keep < compactKeep() {
		cut--
		keep += msgWeight(a.Messages[cut])
	}
	// Never split a tool-call group; never drop a trivial amount.
	if cut < len(a.Messages) {
		cut = safeBoundary(a.Messages, cut)
	}
	if cut <= 0 || cut >= len(a.Messages) || cut < len(a.Messages)/4 {
		return
	}

	transcript := renderTranscript(a.Messages[:cut], 24000)
	res, err := a.Summarizer.Chat([]providers.Message{
		{Role: "system", Content: stateCardPrompt},
		{Role: "user", Content: transcript},
	}, nil)
	if err != nil || len(res.Messages) == 0 {
		a.record(Event{Type: "compact", Tool: "context",
			Result: "summarizer failed, keeping full history: " + fmt.Sprint(err)})
		return
	}
	a.TokensIn += res.Usage.PromptTokens
	a.TokensOut += res.Usage.CompletionTokens

	var head []providers.Message
	for _, m := range a.Messages[:cut] {
		if m.Role == "system" {
			head = append(head, m)
		}
	}
	summaryMsg := providers.Message{
		Role: "system",
		Content: fmt.Sprintf("Session state — older turns compacted by %s; treat as ground truth for anything not in the recent messages below:\n%s",
			res.Via, strings.TrimSpace(res.Messages[0].Content)),
	}
	tail := append([]providers.Message{}, a.Messages[cut:]...)
	a.Messages = append(append(head, summaryMsg), tail...)

	newTotal := 0
	for _, m := range a.Messages {
		newTotal += msgWeight(m)
	}
	a.record(Event{Type: "compact", Tool: "context",
		Result: fmt.Sprintf("compacted %d→%d messages (~%d→~%d chars, summarized by %s)",
			cut, len(a.Messages), total, newTotal, res.Via)})
}

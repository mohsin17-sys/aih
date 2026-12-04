package providers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Planner is anything the agent loop can drive multi-turn tool-calling with.
// Mistral (legacy) and OpenAI (any /chat/completions endpoint) implement it.
type Planner interface {
	Chat(msgs []Message, tools []Tool) (*ChatResult, error)
	// Name returns a short human-readable identity for status displays.
	Name() string
}

// Editor is the content-generation backend used by generate_edit.
type Editor interface {
	CompleteWithUsage(system, user string) (*MLXResult, error)
	Complete(system, user string) (string, error)
	// Name identifies the model in telemetry events.
	Name() string
}

// OpenAI is a client for any OpenAI-compatible /chat/completions endpoint:
// Ollama (http://127.0.0.1:11434/v1), SubQ, NVIDIA NIM, mlx-lm, vLLM, ...
type OpenAI struct {
	Display string // display name, e.g. "gpt-oss:20b"
	BaseURL string // must include the /v1 suffix
	Model   string
	Key     string // optional; no Authorization header when empty
	HTTP    *http.Client
}

func NewOpenAI(name, baseURL, model, key string, timeout time.Duration) *OpenAI {
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	if !strings.HasSuffix(baseURL, "/v1") {
		baseURL += "/v1"
	}
	return &OpenAI{
		Display: name,
		BaseURL: baseURL,
		Model:   model,
		Key:     key,
		HTTP:    &http.Client{Timeout: timeout},
	}
}

func (o *OpenAI) Name() string {
	if o.Display != "" {
		return o.Display
	}
	return o.Model
}

func (o *OpenAI) endpoint(path string) string {
	return o.BaseURL + path
}

// Chat runs one planner turn with tool definitions.
func (o *OpenAI) Chat(msgs []Message, tools []Tool) (*ChatResult, error) {
	payload := map[string]any{"model": o.Model, "messages": msgs}
	if len(tools) > 0 {
		payload["tools"] = tools
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest("POST", o.endpoint("/chat/completions"), bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if o.Key != "" {
		req.Header.Set("Authorization", "Bearer "+o.Key)
	}
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		return nil, fmt.Errorf("%s HTTP %d: %s", o.Name(), resp.StatusCode, truncate(buf.String(), 300))
	}
	var out struct {
		Choices []struct {
			Message Message `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if len(out.Choices) == 0 {
		return nil, fmt.Errorf("%s: no choices returned", o.Name())
	}
	res := &ChatResult{Messages: []Message{out.Choices[0].Message}, Via: o.Name()}
	res.Usage.PromptTokens = out.Usage.PromptTokens
	res.Usage.CompletionTokens = out.Usage.CompletionTokens
	return res, nil
}

// CompleteWithUsage runs a plain two-message completion (editor path).
func (o *OpenAI) CompleteWithUsage(system, user string) (*MLXResult, error) {
	payload := map[string]any{
		"model": o.Model,
		"messages": []Message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest("POST", o.endpoint("/chat/completions"), bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if o.Key != "" {
		req.Header.Set("Authorization", "Bearer "+o.Key)
	}
	start := time.Now()
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	dur := time.Since(start).Round(time.Millisecond)
	if resp.StatusCode != 200 {
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		return nil, fmt.Errorf("%s HTTP %d: %s", o.Name(), resp.StatusCode, truncate(buf.String(), 300))
	}
	var out struct {
		Choices []struct {
			Message Message `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if len(out.Choices) == 0 {
		return nil, fmt.Errorf("%s: no choices", o.Name())
	}
	return &MLXResult{
		Content:         out.Choices[0].Message.Content,
		PromptTokens:    out.Usage.PromptTokens,
		CompletionToken: out.Usage.CompletionTokens,
		Duration:        dur,
	}, nil
}

// Complete is the plain-content wrapper (Editor interface).
func (o *OpenAI) Complete(system, user string) (string, error) {
	r, err := o.CompleteWithUsage(system, user)
	if err != nil {
		return "", err
	}
	return r.Content, nil
}

// Healthy pings the endpoint's /v1/models.
func (o *OpenAI) Healthy() bool {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(o.endpoint("/models"))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

// Chain tries Main first; when Main fails and a Fallback is configured, the
// request is retried there. Which planner served the turn is reported in
// ChatResult.Via so the audit log and telemetry show it.
type Chain struct {
	Main     Planner
	Fallback Planner
	// LastError holds Main's failure when the fallback had to be used.
	LastError error
}

func (c *Chain) Name() string {
	if c.Fallback == nil {
		return c.Main.Name()
	}
	return c.Main.Name() + " ⇄ " + c.Fallback.Name()
}

func (c *Chain) Chat(msgs []Message, tools []Tool) (*ChatResult, error) {
	res, err := c.Main.Chat(msgs, tools)
	if err == nil {
		return res, nil
	}
	if c.Fallback == nil {
		return nil, err
	}
	c.LastError = err
	res2, err2 := c.Fallback.Chat(msgs, tools)
	if err2 != nil {
		return nil, fmt.Errorf("main (%s) and fallback (%s) both failed: main: %v; fallback: %v",
			c.Main.Name(), c.Fallback.Name(), err, err2)
	}
	return res2, nil
}

// truncate shortens s to n runes with an ellipsis marker.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

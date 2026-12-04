package agent

import (
	"encoding/json"
	"strings"

	"aiharness/internal/providers"
)

// parseTextToolCalls recovers tool calls that a model emitted as text in the
// <function=name><parameter=key>value</parameter>...</function> markup instead
// of as native tool_calls (small and mid-size open models do this occasionally,
// especially on the first turn of a long-schema session). Without recovery such
// a turn looks like a plain answer and an unattended run just stops.
func parseTextToolCalls(content string) []providers.ToolCall {
	var calls []providers.ToolCall
	rest := content
	for {
		i := strings.Index(rest, "<function=")
		if i < 0 {
			break
		}
		rest = rest[i+len("<function="):]
		j := strings.Index(rest, ">")
		if j < 0 {
			break
		}
		name := strings.TrimSpace(rest[:j])
		rest = rest[j+1:]
		end := strings.Index(rest, "</function>")
		var body string
		if end < 0 {
			body = rest
			rest = ""
		} else {
			body = rest[:end]
			rest = rest[end+len("</function>"):]
		}
		args := map[string]any{}
		b := body
		for {
			k := strings.Index(b, "<parameter=")
			if k < 0 {
				break
			}
			b = b[k+len("<parameter="):]
			m := strings.Index(b, ">")
			if m < 0 {
				break
			}
			key := strings.TrimSpace(b[:m])
			b = b[m+1:]
			e := strings.Index(b, "</parameter>")
			var val string
			if e < 0 {
				val = b
				b = ""
			} else {
				val = b[:e]
				b = b[e+len("</parameter>"):]
			}
			if key != "" {
				args[key] = strings.TrimSpace(val)
			}
		}
		if name == "" {
			continue
		}
		raw, _ := json.Marshal(args)
		var call providers.ToolCall
		call.ID = "textcall-" + name
		call.Function.Name = name
		call.Function.Arguments = string(raw)
		calls = append(calls, call)
	}
	return calls
}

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
			// Accept both <parameter=key> and a keyless <parameter>: a keyless
			// parameter's body must be consumed and dropped, not left in the
			// scan window — leftover text was misparsed into garbage keys.
			k := strings.Index(b, "<parameter")
			if k < 0 {
				break
			}
			b = b[k+len("<parameter"):]
			key := ""
			if strings.HasPrefix(b, "=") {
				b = b[1:]
				m := strings.Index(b, ">")
				if m < 0 {
					break
				}
				key = strings.TrimSpace(b[:m])
				b = b[m+1:]
			} else if strings.HasPrefix(b, ">") {
				b = b[1:]
			} else {
				// <parameterX...> — not a parameter tag after all; skip past
				// this occurrence so the scan advances.
				b = b[1:]
				continue
			}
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
				// Preserve code whitespace for file-content parameters:
				// TrimSpace corrupts leading indentation in emitted files.
				// Only strip the single newline that pretty-printed markup
				// puts after the opening tag, plus trailing blank tail.
				if key == "content" {
					val = strings.TrimPrefix(val, "\n")
					val = strings.TrimRight(val, " \t\n")
				} else {
					val = strings.TrimSpace(val)
				}
				args[key] = val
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

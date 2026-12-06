package agent

import (
	"encoding/json"
	"testing"
)

func TestParseTextToolCalls(t *testing.T) {
	// The exact shape observed in the wild from qwen3-coder (2026-12-04):
	content := "I'll start by reading the required files.\n\n<function=read_file>\n<parameter=path>\nAGENTS.md\n</parameter>\n</function>\n"
	calls := parseTextToolCalls(content)
	if len(calls) != 1 {
		t.Fatalf("want 1 call, got %d", len(calls))
	}
	if calls[0].Function.Name != "read_file" {
		t.Fatalf("want read_file, got %q", calls[0].Function.Name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments not valid JSON: %v", err)
	}
	if args["path"] != "AGENTS.md" {
		t.Fatalf("want path=AGENTS.md, got %v", args["path"])
	}

	// Two calls, one with multiple parameters and no trailing prose.
	two := `<function=run_command>
<parameter=command>
make test
</parameter>
<parameter=timeout>
300
</parameter>
</function>
<function=list_dir>
<parameter=path>
.
</parameter>
</function>`
	calls = parseTextToolCalls(two)
	if len(calls) != 2 {
		t.Fatalf("want 2 calls, got %d", len(calls))
	}
	var args2 map[string]any
	json.Unmarshal([]byte(calls[0].Function.Arguments), &args2)
	if args2["command"] != "make test" || args2["timeout"] != "300" {
		t.Fatalf("bad args: %v", args2)
	}
	if calls[1].Function.Name != "list_dir" {
		t.Fatalf("want list_dir, got %q", calls[1].Function.Name)
	}

	// Plain text yields nothing.
	if c := parseTextToolCalls("just an answer, no calls"); len(c) != 0 {
		t.Fatalf("want 0 calls, got %d", len(c))
	}
}

func TestParseTextToolCallsKeylessParameter(t *testing.T) {
	// A keyless <parameter> body must be consumed and dropped, not rescanned
	// into garbage keys (observed in the wild 2026-12-05).
	content := `<function=write_file>
<parameter>
content>
class_name GameFlow
</parameter>
<parameter=path>
godot-remake/scripts/game_flow.gd
</parameter>
</function>`
	calls := parseTextToolCalls(content)
	if len(calls) != 1 {
		t.Fatalf("want 1 call, got %d", len(calls))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments not valid JSON: %v", err)
	}
	if _, ok := args["content"]; ok {
		t.Fatalf("keyless parameter leaked into args: %v", args)
	}
	if args["path"] != "godot-remake/scripts/game_flow.gd" {
		t.Fatalf("want path preserved, got %v", args["path"])
	}
}

func TestParseTextToolCallsContentWhitespacePreserved(t *testing.T) {
	// file content keeps its inner formatting; only the markup newline and
	// trailing blank tail are stripped (TrimSpace corrupted indentation).
	content := "<function=write_file><parameter=content>\nclass_name X\n\textends Node\n\n\n</parameter></function>"
	calls := parseTextToolCalls(content)
	if len(calls) != 1 {
		t.Fatalf("want 1 call, got %d", len(calls))
	}
	var args map[string]any
	json.Unmarshal([]byte(calls[0].Function.Arguments), &args)
	want := "class_name X\n\textends Node"
	if args["content"] != want {
		t.Fatalf("content mangled:\nwant %q\ngot  %q", want, args["content"])
	}
}

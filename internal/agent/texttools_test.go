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

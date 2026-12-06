package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileRefusesEmptyOverwrite(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "existing.gd")
	if err := os.WriteFile(p, []byte("class_name X\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := WriteFileTool()
	_, err := tool.Run(ToolContext{WorkDir: dir}, map[string]any{
		"path": "existing.gd", "content": "",
	})
	if err == nil {
		t.Fatal("want refusal when overwriting a non-empty file with empty content")
	}
	if !strings.Contains(err.Error(), "refused") {
		t.Fatalf("want refusal message, got %v", err)
	}
	// The file must be untouched.
	b, _ := os.ReadFile(p)
	if string(b) != "class_name X\n" {
		t.Fatalf("file was modified: %q", b)
	}
	// allow_empty=true is the explicit escape hatch.
	if _, err := tool.Run(ToolContext{WorkDir: dir}, map[string]any{
		"path": "existing.gd", "content": "", "allow_empty": true,
	}); err != nil {
		t.Fatalf("allow_empty=true should pass: %v", err)
	}
	if st, _ := os.Stat(p); st.Size() != 0 {
		t.Fatalf("want empty file after explicit allow_empty, got %d bytes", st.Size())
	}
	// Empty content over a NON-EXISTENT file is fine (creating a new file).
	tool2 := WriteFileTool()
	if _, err := tool2.Run(ToolContext{WorkDir: dir}, map[string]any{
		"path": "new.gd", "content": "",
	}); err != nil {
		t.Fatalf("creating an empty new file should pass: %v", err)
	}
}

func TestSpinCheck(t *testing.T) {
	a := &Agent{}
	for i := 1; i <= 4; i++ {
		if got := a.spinCheck("run_command", `{"command":"git diff"}`); got != i {
			t.Fatalf("want %d, got %d", i, got)
		}
	}
	// A different call resets the counter.
	if got := a.spinCheck("read_file", `{"path":"x"}`); got != 1 {
		t.Fatalf("want reset to 1, got %d", got)
	}
	if got := a.spinCheck("run_command", `{"command":"git diff"}`); got != 1 {
		t.Fatalf("want reset to 1 after interruption, got %d", got)
	}
}

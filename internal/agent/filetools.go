package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func ReadFileTool() *ToolHandler {
	return &ToolHandler{
		Name:        "read_file",
		Description: "Read a file's contents from the working directory. Returns the full text (truncated at 50k bytes).",
		Parameters: map[string]any{
			"path": map[string]any{"type": "string", "description": "Path relative to the working directory"},
		},
		Required:  []string{"path"},
		Sensitive: false,
		Run: func(tc ToolContext, args map[string]any) (string, error) {
			p, _ := args["path"].(string)
			data, err := os.ReadFile(filepath.Join(tc.WorkDir, p))
			if err != nil {
				return "", err
			}
			if len(data) > 50_000 {
				return string(data[:50_000]) + "\n...[truncated]", nil
			}
			return string(data), nil
		},
	}
}

func ListDirTool() *ToolHandler {
	return &ToolHandler{
		Name:        "list_dir",
		Description: "List files and directories at a path, one per line, 'd ' prefix for directories.",
		Parameters: map[string]any{
			"path": map[string]any{"type": "string", "description": "Directory path, default '.'"},
		},
		Sensitive: false,
		Run: func(tc ToolContext, args map[string]any) (string, error) {
			p, _ := args["path"].(string)
			if p == "" {
				p = "."
			}
			entries, err := os.ReadDir(filepath.Join(tc.WorkDir, p))
			if err != nil {
				return "", err
			}
			var b strings.Builder
			for _, e := range entries {
				if e.IsDir() {
					fmt.Fprintf(&b, "d %s\n", e.Name())
				} else {
					fmt.Fprintf(&b, "  %s\n", e.Name())
				}
			}
			return b.String(), nil
		},
	}
}

func WriteFileTool() *ToolHandler {
	return &ToolHandler{
		Name:        "write_file",
		Description: "Create or overwrite a file with the given content. Use generate_edit to produce content for files longer than ~200 lines. Refuses to overwrite a non-empty file with empty content unless allow_empty=true — an empty content argument is almost always a malformed call, not a real truncation.",
		Parameters: map[string]any{
			"path":    map[string]any{"type": "string"},
			"content": map[string]any{"type": "string"},
			"allow_empty": map[string]any{
				"type":        "boolean",
				"description": "Set true only to genuinely truncate a file to empty.",
			},
		},
		Required:  []string{"path", "content"},
		Sensitive: true,
		Run: func(tc ToolContext, args map[string]any) (string, error) {
			p, _ := args["path"].(string)
			content, _ := args["content"].(string)
			allowEmpty, _ := args["allow_empty"].(bool)
			full := filepath.Join(tc.WorkDir, p)
			// Data-loss guard: a malformed tool call (bad markup, a truncated
			// JSON string, a text-recovery artifact) can arrive as empty
			// content. Overwriting a real file with 0 bytes destroys work that
			// may be uncommitted. Observed in the wild 2026-12-05: a garbled
			// call emptied game_flow.gd mid-session.
			if strings.TrimSpace(content) == "" && !allowEmpty {
				if st, err := os.Stat(full); err == nil && st.Size() > 0 {
					return "", fmt.Errorf("refused: %s exists and has %d bytes; the content argument is empty, which almost always means a malformed call, not an intended truncation. If you really want an empty file, re-send with allow_empty=true", p, st.Size())
				}
			}
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				return "", err
			}
			return fmt.Sprintf("wrote %d bytes to %s", len(content), p), nil
		},
	}
}

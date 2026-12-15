package cortex

import (
	"os"
	"path/filepath"
	"testing"
)

func TestToolGuidanceLibraryReplacement(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "y/lib/internal/cortex/templates/tools")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"arxiv.md":                 "not admitted",
		"read.md":                  `{{define "tools"}}not the wrapper{{end}}Library read`,
		"edit--control.md":         "Good control",
		"edit--exp-arm-AbCdEfG.md": `{{if eq .AgentType "main"}}{{.Missing}}{{end}}child`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := toolCatalog.Load(home); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(toolCatalog.UseBuiltins)

	// Missing bash guidance must not inherit the shipped text. An edit arm broken
	// only for main must exclude the group for children too.
	got, err := ToolGuidance("child", []string{"tool_read", "tool_bash", "tool_edit"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "## the `yah` toolbox\n\nLibrary read"; got != want {
		t.Errorf("child guidance = %q, want %q", got, want)
	}
}

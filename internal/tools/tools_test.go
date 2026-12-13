package tools

import (
	"strings"
	"testing"
)

func TestToolDefinitions(t *testing.T) {
	// BashTool discovers its enclosing
	// scope; do not start systemctl.
	t.Setenv("PATH", t.TempDir())
	all := []Tool{
		BashTool(),
		ArxivTool("", nil, nil, 0),
		ReadTool(),
		WriteTool(),
		EditTool(),
		BugReportTool(&BugReportParams{}),
		FetchTool("", nil, nil),
		TaskTool(),
		SearchTool(nil, ""),
		OpenAlexTool(nil, ""),
	}
	for _, tool := range all {
		def := tool.Definition()
		t.Run(def.Name, func(t *testing.T) {
			if got, want := def.Verb == "", false; got != want {
				t.Errorf("tool %q empty Verb = %t, want %t", def.Name, got, want)
			}
			if got, want := strings.HasPrefix(def.Verb, NamePrefix), false; got != want {
				t.Errorf("tool %q Verb %q has prefix = %t, want %t", def.Name, def.Verb, got, want)
			}
		})
	}
}

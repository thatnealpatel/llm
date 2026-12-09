package tools

import (
	"maps"
	"slices"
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
		MessageTool(),
		TaskTool(),
		SearchTool(nil, ""),
		OpenAlexTool(nil, ""),
		YtopTool(),
	}
	var background []string
	for _, tool := range all {
		def := tool.Definition()
		if def.Background {
			background = append(background, def.Name)
		}
		t.Run(def.Name, func(t *testing.T) {
			if got, want := def.Verb == "", false; got != want {
				t.Errorf("tool %q empty Verb = %t, want %t", def.Name, got, want)
			}
			if got, want := strings.HasPrefix(def.Verb, NamePrefix), false; got != want {
				t.Errorf("tool %q Verb %q has prefix = %t, want %t", def.Name, def.Verb, got, want)
			}
		})
	}
	if want := []string{"tool_bash", "tool_arxiv"}; !slices.Equal(background, want) {
		t.Errorf("background tools = %v, want %v", background, want)
	}
}

func TestParseToolNames(t *testing.T) {
	if got := ParseToolNames(""); got != nil {
		t.Errorf("ParseToolNames(\"\") = %v, want nil", got)
	}
	const raw = "read:: read:write :read:tool_read:READ"
	want := map[string]bool{"read": true, "": true, " read": true, "write ": true, "tool_read": true, "READ": true}
	if got := ParseToolNames(raw); !maps.Equal(got, want) {
		t.Errorf("ParseToolNames(%q) = %v, want %v", raw, got, want)
	}
}

func TestFilterTools(t *testing.T) {
	for _, tt := range []struct {
		name string
		raw  string
		want []string
	}{
		{name: "Unset", want: []string{"tool_read", "tool_edit", "tool_write"}},
		{
			name: "UnprefixedNames",
			raw:  "read:write",
			want: []string{"tool_read", "tool_write"},
		},
		{
			name: "ExplicitAll",
			raw:  "read:edit:write",
			want: []string{"tool_read", "tool_edit", "tool_write"},
		},
		{
			name: "RegistryOrderAndDeduplication",
			raw:  "write:read:write",
			want: []string{"tool_read", "tool_write"},
		},
		{
			name: "Mixed",
			raw:  "+core:write:+maths:future:+agents",
			want: []string{"tool_write"},
		},
		{name: "ExactTokens", raw: "core:+Core: +core:tool_read::future"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			filtered := FilterTools(FileTools(), ParseToolNames(tt.raw))
			got := make([]string, 0, len(filtered))
			for _, tool := range filtered {
				got = append(got, tool.Definition().Name)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("tool names = %v, want %v", got, tt.want)
			}
		})
	}
}

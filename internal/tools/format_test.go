package tools

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
)

func TestSubagentFormatter(t *testing.T) {
	tests := []struct {
		name      string
		input     jsontext.Value
		output    string
		want      string
		recursive *bool
	}{
		{
			name:      "EffectiveRecursive",
			recursive: new(true),
			input:     jsontext.Value(`{"slug":"worker","message":"task"}`),
			want:      "worker · intent: 0 tokens · prompt: 1 tokens · recursive",
		},
		{
			name:      "EffectiveLeaf",
			recursive: new(false),
			input:     jsontext.Value(`{"slug":"worker","message":"task","recursive":true}`),
			want:      "worker · intent: 0 tokens · prompt: 1 tokens",
		},
		{
			name:  "IntentMetadata",
			input: jsontext.Value(`{"slug":"worker","intent":"secret intent guidance","message":"task"}`),
			want:  "worker · intent: 3 tokens · prompt: 1 tokens",
		},
		{
			name:  "Live",
			input: jsontext.Value(`{"slug":"worker","message":"secret prompt"}`),
			want:  "worker · intent: 0 tokens · prompt: 2 tokens",
		},
		{
			name:  "LiveResumed",
			input: jsontext.Value(`{"slug":"worker","message":"secret prompt","resume":true}`),
			want:  "worker · resumed · prompt: 2 tokens",
		},
		{
			name:  "ResumedWithIntent",
			input: jsontext.Value(`{"slug":"worker","intent":"unused intent","message":"task","resume":true}`),
			want:  "worker · resumed · prompt: 1 tokens",
		},
		{
			name:      "ResumedRecursive",
			recursive: new(true),
			input:     jsontext.Value(`{"slug":"worker","message":"task","resume":true}`),
			want:      "worker · resumed · prompt: 1 tokens · recursive",
		},
		{
			name:   "Malformed",
			input:  jsontext.Value(`not json`),
			output: "child result",
			want:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			formatter := SubagentFormatter{Recursive: tt.recursive}
			if got := formatter.Summary(tt.input, tt.output); got != tt.want {
				t.Errorf("Summary() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatterSummary(t *testing.T) {
	tests := []struct {
		name      string
		formatter Formatter
		input     jsontext.Value
		output    string
		want      string
	}{
		{
			name:      "Read",
			formatter: readFormatter{},
			input:     jsontext.Value(`{"path":"/etc/hosts"}`),
			want:      "/etc/hosts",
		},
		{
			name:      "ReadCompleted",
			formatter: readFormatter{},
			input:     jsontext.Value(`{"path":"internal/tui/subpanel.go"}`),
			output:    strings.Repeat("x\n", 78) + strings.Repeat("x", 2302),
			want:      "internal/tui/subpanel.go · 2.4 KiB · 79 lines",
		},
		{
			name:      "BugReport",
			formatter: bugReportFormatter{},
			input:     jsontext.Value(`{"content":"# broken widget\n\n## what went wrong\nit broke\n"}`),
			want:      "# broken widget",
		},
		{
			name:      "Edit",
			formatter: editFormatter{},
			input:     jsontext.Value(`{"path":"/tmp/x"}`),
			output:    "--- a/x\n+++ b/x\n@@ -1,3 +1,4 @@\n-old one\n-old two\n-old three\n+new one\n+new two\n+new three\n+added\n",
			want:      "/tmp/x · +1 -0 ~3",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.formatter.Summary(test.input, test.output); got != test.want {
				t.Errorf("Summary() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestBashFormatterArgs(t *testing.T) {
	tests := []struct {
		name    string
		command string
		want    string
	}{
		{
			name:    "SingleLine",
			command: "go test ./...",
			want:    "go test ./...",
		},
		{name: "Multiline", command: `python3 - <<'PY'
print(1)
PY`, want: "python3 - <<'PY' print(1) PY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, err := json.Marshal(bashInput{Command: tt.command})
			if err != nil {
				t.Fatalf("json.Marshal() error: %v", err)
			}
			if got := (bashFormatter{}).Summary(in, ""); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

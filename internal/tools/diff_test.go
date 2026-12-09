package tools

import (
	"strings"
	"testing"
)

func hunksText(hunks []diffHunk) string {
	var b strings.Builder
	for _, h := range hunks {
		b.WriteString(h.text)
	}
	return b.String()
}

func TestUnifiedDiffHunksContent(t *testing.T) {
	tests := []struct {
		name         string
		original     string
		patched      string
		wantEmpty    bool
		wantContains []string
	}{
		{
			name:      "IdenticalInputYieldsEmptyDiff",
			original:  "a\nb\nc\n",
			patched:   "a\nb\nc\n",
			wantEmpty: true,
		},
		{
			name:     "SingleLineChangeYieldsAHunk",
			original: "a\nb\nc\n",
			patched:  "a\nB\nc\n",
			wantContains: []string{
				"@@ ",
				"-b\n",
				"+B\n",
				" a\n",
				" c\n",
			},
		},
		{
			name:     "PureInsertion",
			original: "a\nc\n",
			patched:  "a\nb\nc\n",
			wantContains: []string{
				"@@ ",
				"+b\n",
			},
		},
		{
			name:     "PureDeletion",
			original: "a\nb\nc\n",
			patched:  "a\nc\n",
			wantContains: []string{
				"@@ ",
				"-b\n",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hunks := unifiedDiffHunks(tt.original, tt.patched)
			if tt.wantEmpty {
				if len(hunks) != 0 {
					t.Fatalf("unifiedDiffHunks = %d hunks, want 0", len(hunks))
				}
				return
			}
			if len(hunks) == 0 {
				t.Fatalf("unifiedDiffHunks returned no hunks, want at least one")
			}
			got := hunksText(hunks)
			if !strings.Contains(got, "@@ -") {
				t.Errorf("diff missing @@ hunk header:\n%s", got)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("diff missing %q:\n%s", want, got)
				}
			}
		})
	}
}

func TestUnifiedDiffHunksPreservesTerminalNewline(t *testing.T) {
	tests := []struct {
		name       string
		old, new   string
		wantMarker bool
	}{
		{
			name:       "AddTerminal",
			old:        "x",
			new:        "x\n",
			wantMarker: true,
		},
		{
			name:       "RemoveTerminal",
			old:        "x\n",
			new:        "x",
			wantMarker: true,
		},
		{
			name:       "ReplaceUnterminated",
			old:        "x",
			new:        "y",
			wantMarker: true,
		},
		{
			name: "EmptyToNewline",
			old:  "",
			new:  "\n",
		},
		{
			name: "NewlineToEmpty",
			old:  "\n",
			new:  "",
		},
		{
			name:       "NonemptyToEmpty",
			old:        "x",
			new:        "",
			wantMarker: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hunks := unifiedDiffHunks(test.old, test.new)
			if len(hunks) == 0 {
				t.Errorf("unifiedDiffHunks returned no hunks, want at least one")
				return
			}
			got := hunksText(hunks)
			marker := "\\ No newline at end of file\n"
			if gotMarker := strings.Contains(got, marker); gotMarker != test.wantMarker {
				t.Errorf("diff marker present = %t, want %t; diff = %q", gotMarker, test.wantMarker, got)
			}
		})
	}
}

func TestUnifiedDiffRegionCoordinates(t *testing.T) {
	hunks, got := unifiedDiffRegion("f.txt", "x", "x\n", 7, 11)
	if got == "" {
		t.Fatalf("regional diff = empty, want terminal newline change")
	}
	if got, want := len(hunks), 1; got != want {
		t.Errorf("hunks = %d, want %d", got, want)
	}
	if got, want := hunkHeader(hunks[0].oldStart, hunks[0].oldCount, hunks[0].newStart, hunks[0].newCount), "@@ -8,1 +12,1 @@\n"; got != want {
		t.Errorf("header = %q, want %q", got, want)
	}
}

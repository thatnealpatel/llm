package tokenizer

import (
	"strings"
	"testing"
)

func TestCountO200k(t *testing.T) {
	tests := []struct {
		name string
		text string
		want int
	}{
		{
			name: "Empty",
			text: "",
			want: 0,
		},
		{
			name: "Contraction",
			text: "'RE",
			want: 2,
		},
		{
			name: "TwoWords",
			text: "hello world",
			want: 2,
		},
		{
			name: "DoubleSpace",
			text: "hello  world",
			want: 3,
		},
		{
			name: "TripleSpace",
			text: "hello   world",
			want: 3,
		},
		{
			name: "LongWord",
			text: "supercalifragilistic",
			want: 6,
		},
		{
			name: "Sentence",
			text: "We know what we are, but know not what we may be.",
			want: 14,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got, want := Count(test.text), test.want; got != want {
				t.Errorf("Count(%q) = %d, want %d", test.text, got, want)
			}
		})
	}
}

func TestCountOversizedPiece(t *testing.T) {
	blob := strings.Repeat("A", 1<<20)
	if got, want := Count(blob), 131072; got != want {
		t.Errorf("oversized piece count = %d, want %d", got, want)
	}
}

func TestCountJSONMessages(t *testing.T) {
	// Pins the counts for the two
	// transcript-envelope shapes the
	// compaction gate measures: a light
	// single message and a heavy multi-unit
	// envelope with escaped tool input
	// and CJK reasoning. Dense JSON runs
	// ~0.28-0.30 tokens per byte (#761).
	const (
		light = `{"kind":"ordinary","role":"user","text":"fix the bug in main.go"}`
		unit  = `{"kind":"ordinary","role":"assistant","text":"ran tests, 3 failures in internal/agent","reasoning":"需要先重现问题","tool_calls":[{"id":"call_7","item_id":"fc_02ab717d","name":"bash","input":"{\"command\":\"go test -timeout=15s ./...\"}"}]},`
	)

	if got, want := Count(light), 18; got != want {
		t.Errorf("light count = %d, want %d", got, want)
	}

	heavy := `{"version":1,"units":[` + strings.Repeat(unit, 200) + `]}`
	if got, want := Count(heavy), 14608; got != want {
		t.Errorf("heavy count = %d, want %d", got, want)
	}
}

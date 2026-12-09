package llm

import (
	"errors"
	"strings"
	"testing"
)

const (
	loopguardProse = "The quick brown fox jumps over the lazy dog. " +
		"Pack my box with five dozen liquor jugs. " +
		"How vexingly quick daft zebras jump. " +
		"Sphinx of black quartz, judge my vow."

	loopguardRepetitiveGo = `func process(items []string) {
	for _, item := range items {
		result := transform(item)
		if err := validate(result); err != nil {
			log.Printf("validation failed for %s: %v", item, err)
			continue
		}
		output = append(output, result)
	}
}

func transform(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ToLower(s)
	return s
}
`

	loopguardLogLines = "2024-01-15T10:00:01Z INFO request processed id=1001 latency=12ms\n" +
		"2024-01-15T10:00:02Z INFO request processed id=1002 latency=15ms\n" +
		"2024-01-15T10:00:03Z INFO request processed id=1003 latency=11ms\n" +
		"2024-01-15T10:00:04Z INFO request processed id=1004 latency=14ms\n" +
		"2024-01-15T10:00:05Z INFO request processed id=1005 latency=13ms\n" +
		"2024-01-15T10:00:06Z INFO request processed id=1006 latency=16ms\n" +
		"2024-01-15T10:00:07Z INFO request processed id=1007 latency=12ms\n" +
		"2024-01-15T10:00:08Z INFO request processed id=1008 latency=10ms\n" +
		"2024-01-15T10:00:09Z INFO request processed id=1009 latency=17ms\n" +
		"2024-01-15T10:00:10Z INFO request processed id=1010 latency=11ms\n"

	loopguardMarkdownTable = "| Name | Age | City |\n" +
		"|------|-----|------|\n" +
		"| Alice | 30 | NYC |\n" +
		"| Bob | 25 | LA |\n" +
		"|------|-----|------|\n" +
		"| Carol | 35 | CHI |\n" +
		"| Dave | 28 | SF |\n" +
		"|------|-----|------|\n"

	loopguardNumericColumns = "1.234  5.678  9.012\n" +
		"3.456  7.890  1.234\n" +
		"5.678  9.012  3.456\n" +
		"7.890  1.234  5.678\n" +
		"9.012  3.456  7.890\n"
)

func pushLoop(t *testing.T, cycle string, reps, chunk int) *GeneratedLoopError {
	t.Helper()
	g := &loopGuard{channel: "content"}
	payload := strings.Repeat(cycle, reps)
	for i := 0; i < len(payload); i += chunk {
		end := min(i+chunk, len(payload))
		if err := g.push(payload[i:end]); err != nil {
			return err
		}
	}
	return nil
}

func TestLoopGuardTrip(t *testing.T) {
	tests := []struct {
		name       string
		cycle      string
		reps       int
		chunk      int
		wantPeriod int
	}{
		{
			name:       "ASCII",
			cycle:      "abcde",
			reps:       200,
			chunk:      50,
			wantPeriod: 5,
		},
		{
			name:       "CJK",
			cycle:      "你好世界",
			reps:       500,
			chunk:      120,
			wantPeriod: len("你好世界"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loopErr := pushLoop(t, tt.cycle, tt.reps, tt.chunk)
			if loopErr == nil {
				t.Fatalf("pushLoop = nil, want %v", ErrGeneratedLoop)
			}
			if got, want := loopErr.Channel, "content"; got != want {
				t.Errorf("Channel = %q, want %q", got, want)
			}
			if got, want := loopErr.Period, tt.wantPeriod; got != want {
				t.Errorf("Period = %d, want %d", got, want)
			}
			if got, want := loopErr.Cycle, tt.cycle; got != want {
				t.Errorf("Cycle = %q, want %q", got, want)
			}
			if got, want := loopErr.Span >= guardMinSpan, true; got != want {
				t.Errorf("Span >= %d = %t, want %t", guardMinSpan, got, want)
			}
			if !errors.Is(loopErr, ErrGeneratedLoop) {
				t.Errorf("error = %v, want %v", loopErr, ErrGeneratedLoop)
			}
		})
	}
}

func TestLoopGuardNoTrip(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		reps    int
	}{
		{
			name:    "Prose",
			payload: loopguardProse,
			reps:    50,
		},
		{
			name:    "RepetitiveGo",
			payload: loopguardRepetitiveGo,
			reps:    20,
		},
		{
			name:    "LogLines",
			payload: loopguardLogLines,
			reps:    20,
		},
		{
			name:    "MarkdownTable",
			payload: loopguardMarkdownTable,
			reps:    50,
		},
		{
			name:    "NumericColumns",
			payload: loopguardNumericColumns,
			reps:    100,
		},
		{
			name:    "Whitespace",
			payload: "\n\n",
			reps:    5000,
		},
		{
			name:    "Punctuation",
			payload: "====",
			reps:    2000,
		},
		{
			name:    "PipeSeparators",
			payload: "---|---",
			reps:    2000,
		},
		{
			name:    "FortyEightRepetitions",
			payload: "hello world! ",
			reps:    48,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &loopGuard{channel: "content"}
			if err := g.push(strings.Repeat(tt.payload, tt.reps)); err != nil {
				t.Errorf("push = %v, want nil", err)
			}
		})
	}
}

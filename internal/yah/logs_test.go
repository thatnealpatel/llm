package yah

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"patel.codes/llm/internal/supermarket"
)

func TestLogsHelp(t *testing.T) {
	for _, args := range [][]string{{"logs"}, {"help", "logs"}, {"help", "logs", "query"}} {
		var out bytes.Buffer
		if err := Main(t.Context(), args, nil, &out, io.Discard, nil); err != nil {
			t.Fatalf("Main(%q): %v", args, err)
		}
		for _, want := range []string{"yah logs query <regexp> [query flags]", "-hostmatch"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("Main(%q) help missing %q", args, want)
			}
		}
	}
}

func TestParseLogQuery(t *testing.T) {
	got, err := parseLogQuery([]string{"timeout|deadline", "-host", "sandbox", "-hostmatch", "^sand", "-level", "WARN", "-after", "100", "-before", "200", "-limit", "5"})
	want := supermarket.LogQuery{
		Match:     "timeout|deadline",
		Host:      "sandbox",
		HostMatch: "^sand",
		Level:     "WARN",
		After:     100,
		Before:    200,
		Limit:     5,
	}
	if err != nil || got != want {
		t.Errorf("parseLogQuery = %+v, %v; want %+v, nil", got, err, want)
	}
	for _, args := range [][]string{nil, {""}, {"-level", "WARN", "pattern"}, {"pattern", "extra"}, {"pattern", "-limit", "no"}, {"pattern", "-unknown"}} {
		if _, err := parseLogQuery(args); err == nil {
			t.Errorf("parseLogQuery(%q) succeeded", args)
		}
	}
}

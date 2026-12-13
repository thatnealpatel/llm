package yogs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
	"patel.codes/llm/internal/supermarket"
)

func sseServer(t *testing.T, handler func(w http.ResponseWriter, flusher http.Flusher)) *httptest.Server {
	t.Helper()
	return httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		handler(w, flusher)
	}))
}

func TestClientStreamReportsScannerError(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, strings.Repeat("x", (4<<20)+1))
	}))
	c := NewClient("http://logs.example.test", srv.Client())

	resp, err := c.open(t.Context())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	err = c.drain(t.Context(), resp, make(chan Line))
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Errorf("stream error = %v, want %v", err, bufio.ErrTooLong)
	}
}

func TestClientSinkDownTolerance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n <= 2 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			if n == 3 || n == 4 {
				panic(http.ErrAbortHandler)
			}
			flusher, ok := w.(http.Flusher)
			if !ok {
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, "data: host=x ts=1 time=t level=INFO msg=\"up\"\n\n")
			flusher.Flush()
		}))

		c := NewClient("http://logs.example.test", srv.Client())
		ctx, cancel := context.WithCancel(t.Context())
		ch, err := c.Run(ctx)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}

		got := drain(t, ch, 1)
		want := []Line{{
			Machine: "x",
			Level:   LevelInfo,
			Text:    "up",
		}}
		if !slices.Equal(got, want) {
			t.Errorf("lines = %+v, want %+v", got, want)
		}

		cancel()
		for range ch {
		}
	})
}

func TestClientRunFailsFastWhenConnectionAborted(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	c := NewClient("http://logs.example.test", srv.Client())

	ch, err := c.Run(t.Context())
	if !errors.Is(err, io.EOF) {
		t.Fatalf("Run error = %v, want %v", err, io.EOF)
	}
	if ch != nil {
		t.Errorf("Run channel = %v, want nil", ch)
	}
}

func TestParseStamp(t *testing.T) {
	tests := []struct {
		name        string
		line        string
		wantMachine string
		wantRest    string
	}{
		{
			name:        "NormalStamped",
			line:        `host=node1 ts=123 time=t level=INFO msg="hi"`,
			wantMachine: "node1",
			wantRest:    `time=t level=INFO msg="hi"`,
		},
		{
			name:        "NoStamp",
			line:        `time=t level=INFO msg="bare"`,
			wantMachine: "unknown",
			wantRest:    `time=t level=INFO msg="bare"`,
		},
		{
			name:        "HostOnlyNoTS",
			line:        `host=x something else`,
			wantMachine: "x",
			wantRest:    "something else",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotM, gotR := ParseStamp(tt.line)
			if gotM != tt.wantMachine {
				t.Errorf("machine = %q, want %q", gotM, tt.wantMachine)
			}
			if gotR != tt.wantRest {
				t.Errorf("rest = %q, want %q", gotR, tt.wantRest)
			}
		})
	}
}

func TestClientMultipleLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := sseServer(t, func(w http.ResponseWriter, flusher http.Flusher) {
			fmt.Fprint(w, ": keepalive\nevent: log\ndata: \n\n")
			fmt.Fprintf(w, "data: host=alpha ts=1 time=t level=INFO msg=\"one\"\n\n")
			fmt.Fprintf(w, "data: host=beta ts=2 time=t level=WARN msg=\"two\"\n\n")
			fmt.Fprintf(w, "data: host=alpha ts=3 time=t level=ERROR msg=\"three\"\n\n")
			flusher.Flush()
		})

		c := NewClient("http://logs.example.test", srv.Client())
		ctx, cancel := context.WithCancel(t.Context())
		ch, err := c.Run(ctx)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}

		got := drain(t, ch, 3)
		want := []Line{
			{
				Machine: "alpha",
				Level:   LevelInfo,
				Text:    "one",
			},
			{
				Machine: "beta",
				Level:   LevelWarn,
				Text:    "two",
			},
			{
				Machine: "alpha",
				Level:   LevelError,
				Text:    "three",
			},
		}
		if !slices.Equal(got, want) {
			t.Errorf("lines = %+v, want %+v", got, want)
		}

		cancel()
		for range ch {
		}
	})
}

func drain(t *testing.T, ch <-chan Line, n int) []Line {
	t.Helper()
	var got []Line
	for len(got) < n {
		line, ok := <-ch
		if !ok {
			t.Fatalf("channel closed after %d/%d lines", len(got), n)
		}
		got = append(got, line)
	}
	return got
}

var ansiRE = regexp.MustCompile("\x1b\\[[0-9;]*m")

func stripANSI(s string) string { return ansiRE.ReplaceAllString(s, "") }

func TestQueryRendersUntruncatedSanitized(t *testing.T) {
	long := strings.Repeat("x", 120) + "\x1b[31mvisible\x1b[0m\x07"
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/logs/query"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		if got, want := r.Method, http.MethodPost; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("Content-Type"), "application/json"; got != want {
			t.Errorf("content type = %q, want %q", got, want)
		}
		var fields map[string]jsontext.Value
		if err := json.UnmarshalRead(r.Body, &fields); err != nil {
			t.Errorf("decode query: %v", err)
			return
		}
		if got, want := string(fields["match"]), `"visible"`; got != want {
			t.Errorf("match = %q, want %q", got, want)
		}
		if got, want := string(fields["after"]), "9007199254740993"; got != want {
			t.Errorf("after = %q, want %q", got, want)
		}
		for _, name := range []string{"before", "limit"} {
			if got, ok := fields[name]; ok {
				t.Errorf("%s = %s, want omitted", name, got)
			}
		}
		fmt.Fprintf(w, "host=node ts=1 time=2025-01-01T00:00:00Z level=INFO msg=%q\n", long)
	}))
	var out bytes.Buffer
	if err := NewClient("http://logs.example.test", srv.Client()).query(t.Context(), supermarket.LogQuery{Match: "visible", After: 9007199254740993}, &out); err != nil {
		t.Fatalf("query: %v", err)
	}
	plain := stripANSI(out.String())
	want := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).Local().Format("15:04") + " [node] I> " + strings.Repeat("x", 120) + "visible\n"
	if plain != want {
		t.Errorf("output = %q, want %q", plain, want)
	}
}

func TestQueryErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    error
	}{
		{"Aborted", func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) }, io.EOF},
		{"Scanner", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, strings.Repeat("x", (4<<20)+1))
		}, bufio.ErrTooLong},
		{"Status", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, tt.handler)
			err := NewClient("http://logs.example.test", srv.Client()).query(t.Context(), supermarket.LogQuery{}, io.Discard)
			if err == nil {
				t.Fatalf("Query error = %v, want non-nil", err)
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("Query error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestClientCancelBlockedStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := sseServer(t, func(w http.ResponseWriter, flusher http.Flusher) {
			fmt.Fprintln(w, "data: host=node level=INFO msg=hello")
			flusher.Flush()
		})
		ctx, cancel := context.WithCancel(t.Context())
		ch, err := NewClient("http://logs.example.test", srv.Client()).Run(ctx)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		if line, ok := <-ch; ok {
			t.Errorf("stream = %+v, want closed", line)
		}
	})
}

func TestLevelGlyph(t *testing.T) {
	tests := []struct {
		level Level
		want  string
	}{
		{LevelDebug, "D"},
		{LevelInfo, "I"},
		{LevelWarn, "W"},
		{LevelError, "E"},
		{Level(99), "?"},
	}
	for _, tt := range tests {
		if got := LevelGlyph(tt.level); got != tt.want {
			t.Errorf("LevelGlyph(%d) = %q, want %q", tt.level, got, tt.want)
		}
	}
}

func TestStyleMachine(t *testing.T) {
	profile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI)
	t.Cleanup(func() { lipgloss.SetColorProfile(profile) })

	tests := []struct {
		machine string
		want    string
	}{
		{"chonkjr", styleTrusted.Render("[m]")},
		{"forge", styleRemote.Render("[m]")},
		{"proxy", styleTrusted.Render("[m]")},
		{"vm1", styleRemote.Render("[m]")},
	}
	for _, tt := range tests {
		if got := StyleMachine("[m]", tt.machine); got != tt.want {
			t.Errorf("StyleMachine(%q) = %q, want %q", tt.machine, got, tt.want)
		}
	}
}

func TestDisplayName(t *testing.T) {
	tests := []struct {
		machine string
		want    string
	}{
		{"gas-station", "proxy"},
		{"proxy", "proxy"},
		{"chonkjr", "chonkjr"},
	}
	for _, tt := range tests {
		if got := DisplayName(tt.machine); got != tt.want {
			t.Errorf("DisplayName(%q) = %q, want %q", tt.machine, got, tt.want)
		}
	}
}

func TestStyleRowRemapsGasStationToProxy(t *testing.T) {
	line := Line{
		Machine: "gas-station",
		Level:   LevelInfo,
		Text:    "hi",
	}
	styled := StyleRow(line, len("proxy"), 80)
	if want := styleTrusted.Render("[proxy]"); !strings.Contains(styled, want) {
		t.Errorf("got %q, want trusted label %q", styled, want)
	}
	if plain := stripANSI(styled); strings.Contains(plain, "gas-station") {
		t.Errorf("got %q, want no raw gas-station label", plain)
	}
}

func TestStyleRowHintAndWidth(t *testing.T) {
	ts := time.Date(2026, 6, 21, 21, 24, 5, 0, time.UTC)
	wantHint := ts.Local().Format("15:04")
	long := "started up " + strings.Repeat("rev=abc123 ", 30)
	line := Line{
		Machine: "chonkjr",
		Level:   LevelInfo,
		Time:    ts,
		Text:    long,
	}
	plain := stripANSI(StyleRow(line, 5, 40))
	if len([]rune(plain)) > 40 {
		t.Errorf("styled row %d visible runes, want <= 40: %q", len([]rune(plain)), plain)
	}
	if !strings.HasPrefix(plain, wantHint+" ") {
		t.Errorf("got %q, want prefix %q", plain, wantHint+" ")
	}
	if !strings.HasSuffix(plain, "...") {
		t.Errorf("got %q, want suffix %q", plain, "...")
	}
}

func TestTruncateRunes(t *testing.T) {
	tests := []struct {
		s    string
		max  int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello world", 8, "hello..."},
		{"ab", 0, ""},
		{"abcdef", 3, "abc"},
		{"abcdef", 4, "a..."},
		{"", 5, ""},
	}
	for _, tt := range tests {
		got := TruncateRunes(tt.s, tt.max)
		if got != tt.want {
			t.Errorf("TruncateRunes(%q, %d) = %q, want %q", tt.s, tt.max, got, tt.want)
		}
	}
}

func TestRendererGrowsPadding(t *testing.T) {
	var buf bytes.Buffer
	r := NewRenderer(&buf, -1, true)

	r.Print(Line{
		Machine: "longname",
		Level:   LevelInfo,
		Text:    "x",
	})
	r.Print(Line{
		Machine: "a",
		Level:   LevelInfo,
		Text:    "x",
	})

	got := stripANSI(buf.String())
	want := "      [longname] I> x\n      [a       ] I> x\n"
	if got != want {
		t.Errorf("rendered output = %q, want %q", got, want)
	}
}

func TestRendererStripsEscapes(t *testing.T) {
	var buf bytes.Buffer
	r := NewRenderer(&buf, -1, true)
	r.Print(Line{
		Machine: "chonkjr",
		Level:   LevelInfo,
		Text:    "\x1b[31mred text\x1b[0m with \x07bell",
	})
	plain := stripANSI(buf.String())
	want := "      [chonkjr] I> red text with bell\n"
	if plain != want {
		t.Errorf("rendered output = %q, want %q", plain, want)
	}
}

func TestParseLine(t *testing.T) {
	wantTime := time.Date(2026, 6, 21, 20, 19, 16, 749000000,
		time.FixedZone("", -4*60*60))
	tests := []struct {
		name      string
		line      string
		wantLevel Level
		wantTime  time.Time
		wantText  string
	}{
		{
			name:      "DebugWithAttrs",
			line:      `time=2026-06-21T20:19:16.749-04:00 level=DEBUG msg="yah: starting" rev=abc123 mode=default model=qwen`,
			wantLevel: LevelDebug,
			wantTime:  wantTime,
			wantText:  "yah: starting rev=abc123 mode=default model=qwen",
		},
		{
			name:      "InfoBareMsg",
			line:      `time=2026-06-21T20:19:16.749-04:00 level=INFO msg="a plain message" rev=abc123`,
			wantLevel: LevelInfo,
			wantTime:  wantTime,
			wantText:  "a plain message rev=abc123",
		},
		{
			name:      "Warn",
			line:      `time=2026-06-21T20:19:16.749-04:00 level=WARN msg="watch out" rev=abc123 err=boom`,
			wantLevel: LevelWarn,
			wantTime:  wantTime,
			wantText:  "watch out rev=abc123 err=boom",
		},
		{
			name:      "ErrorWithQuotedAttrValue",
			line:      `time=2026-06-21T20:19:16.749-04:00 level=ERROR msg="it broke" rev=abc123 err="kaboom kaboom"`,
			wantLevel: LevelError,
			wantTime:  wantTime,
			wantText:  `it broke rev=abc123 err="kaboom kaboom"`,
		},
		{
			name:      "MultilineMessageStaysQuoted",
			line:      `level=INFO msg="first\nsecond" count=2`,
			wantLevel: LevelInfo,
			wantText:  `"first\nsecond" count=2`,
		},
		{
			name:      "MsgContainingEscapedQuotes",
			line:      `time=2026-06-21T20:19:16.749-04:00 level=INFO msg="msg=\"quoted inside\"" rev=abc123`,
			wantLevel: LevelInfo,
			wantTime:  wantTime,
			wantText:  `msg="quoted inside" rev=abc123`,
		},
		{
			name:      "UnparseableFallsBackToVerbatimInfo",
			line:      "this is not a slog line at all",
			wantLevel: LevelInfo,
			wantTime:  time.Time{},
			wantText:  "this is not a slog line at all",
		},
		{
			name:      "MissingLevelFallsBackVerbatim",
			line:      `time=2026-06-21T20:19:16.749-04:00 msg="orphan"`,
			wantLevel: LevelInfo,
			wantTime:  time.Time{},
			wantText:  `time=2026-06-21T20:19:16.749-04:00 msg="orphan"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotLevel, gotTime, gotText := ParseLine(tt.line)
			if gotLevel != tt.wantLevel {
				t.Errorf("level = %v, want %v", gotLevel, tt.wantLevel)
			}
			if !gotTime.Equal(tt.wantTime) {
				t.Errorf("time = %v, want %v", gotTime, tt.wantTime)
			}
			if gotText != tt.wantText {
				t.Errorf("text = %q, want %q", gotText, tt.wantText)
			}
		})
	}
}

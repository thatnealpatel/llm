// Package yogs streams and renders
// slog output from the supermarket log
// aggregator.
package yogs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"golang.org/x/term"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
)

func Follow(ctx context.Context, addr string, w io.Writer) error {
	r := NewRenderer(w, outputFD(w), true)
	client := NewClient("http://"+addr, &http.Client{
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		},
	})
	ch, err := client.Run(ctx)
	if err != nil {
		return err
	}
	for line := range ch {
		r.Print(line)
	}
	return nil
}

func Query(ctx context.Context, addr string, q supermarket.LogQuery, w io.Writer) error {
	return NewClient("http://"+addr, http.DefaultClient).query(ctx, q, w)
}

func (c *Client) query(ctx context.Context, q supermarket.LogQuery, w io.Writer) error {
	body, err := json.Marshal(q)
	if err != nil {
		return fmt.Errorf("marshal query: %w", err)
	}
	endpoint, err := url.JoinPath(c.baseURL, security.PathLogs, "query")
	if err != nil {
		return fmt.Errorf("join query endpoint: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create query request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("query logs: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("query logs: %s", resp.Status)
	}

	r := NewRenderer(w, outputFD(w), false)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		machine, rest := ParseStamp(sc.Text())
		level, ts, text := ParseLine(rest)
		r.Print(Line{
			Machine: machine,
			Level:   level,
			Time:    ts,
			Text:    text,
		})
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan query: %w", err)
	}
	return nil
}

func outputFD(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		return int(f.Fd())
	}
	return -1
}

type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

type Line struct {
	Machine string
	Level   Level
	Time    time.Time
	Text    string
}

type Client struct {
	baseURL    string
	httpClient *http.Client
}

// NewClient connects to baseURL, issuing all requests
// through client.
func NewClient(baseURL string, client *http.Client) *Client {
	return &Client{baseURL: baseURL, httpClient: client}
}

// Run errors if the first connection fails, so an ACL-blocked
// sink surfaces instead of reconnecting silently forever.
func (c *Client) Run(ctx context.Context) (<-chan Line, error) {
	resp, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan Line)
	go func() {
		defer close(out)
		for {
			if resp != nil {
				if err := c.drain(ctx, resp, out); err != nil && ctx.Err() == nil {
					slog.DebugContext(ctx, "watch stream failed", "err", err)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			if resp, err = c.open(ctx); err != nil {
				resp = nil
				if ctx.Err() == nil {
					slog.DebugContext(ctx, "watch stream failed", "err", err)
				}
			}
		}
	}()
	return out, nil
}

func (c *Client) open(ctx context.Context) (*http.Response, error) {
	endpoint, err := url.JoinPath(c.baseURL, security.PathLogs)
	if err != nil {
		return nil, fmt.Errorf("join stream endpoint: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create stream request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("open stream: %w", err)
	}
	return resp, nil
}

func (c *Client) drain(ctx context.Context, resp *http.Response, out chan<- Line) error {
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := line[len("data: "):]
		if data == "" {
			continue
		}
		machine, rest := ParseStamp(data)
		level, ts, text := ParseLine(rest)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case out <- Line{
			Machine: machine,
			Level:   level,
			Time:    ts,
			Text:    text,
		}:
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan stream: %w", err)
	}
	return nil
}

func ParseStamp(line string) (machine, rest string) {
	if !strings.HasPrefix(line, "host=") {
		return "unknown", line
	}
	after := line[len("host="):]
	before, after0, ok := strings.Cut(after, " ")
	if !ok {
		return "unknown", line
	}
	machine = before
	remainder := after0

	if strings.HasPrefix(remainder, "ts=") {
		if sp2 := strings.IndexByte(remainder, ' '); sp2 >= 0 {
			remainder = remainder[sp2+1:]
		}
	}
	return machine, remainder
}

func ParseLine(line string) (Level, time.Time, string) {
	level, ok := LevelInfo, false
	if lv := fieldValue(line, "level="); lv != "" {
		if l, found := ParseLevel(lv); found {
			level, ok = l, true
		}
	}
	if !ok {
		return LevelInfo, time.Time{}, line
	}
	ts, _ := time.Parse(time.RFC3339Nano, fieldValue(line, "time="))
	text := messageWithAttrs(line)
	if text == "" {
		text = line
	}
	return level, ts, text
}

func messageWithAttrs(line string) string {
	_, after, ok := strings.Cut(line, "msg=")
	if !ok {
		return ""
	}
	msg, tail := splitValue(after)
	return msg + tail
}

func splitValue(s string) (value, rest string) {
	if strings.HasPrefix(s, `"`) {
		if end := closingQuote(s); end > 0 {
			if v, err := strconv.Unquote(s[:end+1]); err == nil {
				if strings.ContainsAny(v, "\r\n\u0085\u2028\u2029") {
					return s[:end+1], s[end+1:]
				}
				return v, s[end+1:]
			}
		}
		return s, ""
	}
	if sp := strings.IndexByte(s, ' '); sp >= 0 {
		return s[:sp], s[sp:]
	}
	return s, ""
}

func fieldValue(line, key string) string {
	_, after, ok := strings.Cut(line, key)
	if !ok {
		return ""
	}
	rest := after
	if strings.HasPrefix(rest, `"`) {
		if v, err := strconv.Unquote(rest); err == nil {
			return v
		}
		if end := closingQuote(rest); end > 0 {
			if v, err := strconv.Unquote(rest[:end+1]); err == nil {
				return v
			}
		}
		return rest
	}
	if before, _, ok := strings.Cut(rest, " "); ok {
		return before
	}
	return rest
}

func closingQuote(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

func ParseLevel(s string) (Level, bool) {
	switch s {
	case "DEBUG":
		return LevelDebug, true
	case "INFO":
		return LevelInfo, true
	case "WARN":
		return LevelWarn, true
	case "ERROR":
		return LevelError, true
	}
	return LevelInfo, false
}

const TimeHintWidth = len("HH:MM ")

type Renderer struct {
	w        io.Writer
	fd       int
	namePad  int
	truncate bool
}

func NewRenderer(w io.Writer, fd int, truncate bool) *Renderer {
	return &Renderer{
		w:        w,
		fd:       fd,
		truncate: truncate,
	}
}

func (r *Renderer) Print(line Line) {
	n := utf8.RuneCountInString(DisplayName(line.Machine))
	if n > r.namePad {
		r.namePad = n
	}
	width := 0
	if r.truncate {
		width = r.termWidth()
	}
	styled := StyleRow(line, r.namePad, width)
	fmt.Fprintln(r.w, styled)
}

func (r *Renderer) termWidth() int {
	if r.fd >= 0 {
		if w, _, err := term.GetSize(r.fd); err == nil && w > 0 {
			return w
		}
	}
	return 80
}

func TimeHint(line Line) string {
	if line.Time.IsZero() {
		return strings.Repeat(" ", TimeHintWidth)
	}
	return line.Time.Local().Format("15:04") + " "
}

func LevelGlyph(l Level) string {
	switch l {
	case LevelDebug:
		return "D"
	case LevelInfo:
		return "I"
	case LevelWarn:
		return "W"
	case LevelError:
		return "E"
	default:
		return "?"
	}
}

func TruncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	n := utf8.RuneCountInString(s)
	if n <= max {
		return s
	}
	if max <= 3 {
		return string([]rune(s)[:max])
	}
	return string([]rune(s)[:max-3]) + "..."
}

func StyleRow(line Line, namePad, width int) string {
	name := DisplayName(line.Machine)
	label := fmt.Sprintf("[%-*s]", namePad, name)
	glyph := LevelGlyph(line.Level)
	hint := TimeHint(line)

	styledHint := styleTime.Render(hint)
	styledLabel := StyleMachine(label, name)
	styledGlyph := StyleLevel(glyph, line.Level)

	prefix := styledHint + styledLabel + " " + styledGlyph + "> "

	text := security.SanitizeOutput(line.Text)
	if width > 0 {
		plainPrefixW := TimeHintWidth + utf8.RuneCountInString(label) + 1 + utf8.RuneCountInString(glyph) + 2
		text = TruncateRunes(text, max(width-plainPrefixW, 0))
	}

	return prefix + text
}

var (
	styleTrusted = lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Bold(true)
	styleRemote  = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	styleTime    = lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Italic(true)

	styleDbg = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	styleWrn = lipgloss.NewStyle().Foreground(lipgloss.Color("3")).Bold(true)
	styleErr = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
)

func StyleMachine(label, machine string) string {
	switch machine {
	case "chonkjr", "proxy", "supermarket":
		return styleTrusted.Render(label)
	default:
		return styleRemote.Render(label)
	}
}

var displayHosts = map[string]string{
	"gas-station": "proxy",
}

// DisplayName maps a machine name to
// its display label. Output-boundary
// sanitization ensures the label column
// stays escape-free. See #372.
func DisplayName(machine string) string {
	machine = security.SanitizeOutput(machine)
	if d, ok := displayHosts[machine]; ok {
		return d
	}
	return machine
}

func StyleLevel(glyph string, l Level) string {
	switch l {
	case LevelDebug:
		return styleDbg.Render(glyph)
	case LevelWarn:
		return styleWrn.Render(glyph)
	case LevelError:
		return styleErr.Render(glyph)
	default:
		return glyph
	}
}

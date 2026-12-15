package tui

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"html"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

type rewindState struct {
	replay *store.Replay
	rows   []rewindRow
	cursor int
}

// rewindRow groups the active records in
// seqs. A row is selectable when it ends
// at a rewind cut after the baseline.
type rewindRow struct {
	seqs       string
	before     uint64
	kind       string
	text       string
	selectable bool
}

const (
	rewindPreviewRunes = 60

	rewindWindow = 10

	rewindUsage = "usage: /rewind [first sequence to discard]"
)

type rewindLoadedMsg struct {
	generation uint64
	replay     *store.Replay
	// before is a numeric target; zero opens the picker.
	before uint64
}

type rewoundMsg struct {
	through uint64
	prefill string
	err     error
}

func (m *model) rewindSlash(args []string) tea.Cmd {
	var before uint64
	switch len(args) {
	case 0:
	case 1:
		n, err := strconv.ParseUint(args[0], 10, 64)
		if err != nil || n == 0 {
			return m.printLocalBlock(hintBlock{rewindUsage})
		}
		before = n
	default:
		return m.printLocalBlock(hintBlock{rewindUsage})
	}
	if m.busy {
		return m.printLocalBlock(hintBlock{"rewind: finish the current turn first"})
	}
	m.rewindGeneration++
	generation := m.rewindGeneration
	loader := m.loader
	session := m.session
	m.rw = rewindState{cursor: -1}
	if before == 0 {
		m.overlay = overlayRewind
	} else {
		m.rewinding = true
	}
	return func() tea.Msg {
		return rewindLoadedMsg{
			generation: generation,
			replay:     loader.replay(security.Root, session),
			before:     before,
		}
	}
}

func (m *model) rewindLoaded(msg rewindLoadedMsg) tea.Cmd {
	if msg.generation != m.rewindGeneration || msg.before == 0 && m.overlay != overlayRewind {
		return nil
	}
	m.rewinding = false
	if msg.replay == nil {
		m.overlay = overlayNone
		return m.printLocalBlock(errorBlock{"rewind: cannot read the session journal"})
	}
	if msg.before != 0 {
		return m.rewindTo(msg.replay, msg.before)
	}
	rows := rewindRows(msg.replay, m.tools)
	cursor := -1
	for i, row := range rows {
		if row.selectable {
			cursor = i
		}
	}
	if cursor < 0 {
		m.overlay = overlayNone
		return m.printLocalBlock(hintBlock{"rewind: no earlier point to rewind to"})
	}
	m.rw = rewindState{
		replay: msg.replay,
		rows:   rows,
		cursor: cursor,
	}
	return nil
}

func (m *model) rewindTo(replay *store.Replay, before uint64) tea.Cmd {
	targets := replay.RewindTargets()
	i, found := slices.BinarySearch(targets, before)
	switch {
	case len(targets) == 0:
		return m.printLocalBlock(hintBlock{"rewind: no earlier point to rewind to"})
	case !found && i == 0:
		return m.printLocalBlock(hintBlock{fmt.Sprintf("rewind: first selectable entry is %d", targets[0])})
	case !found && i == len(targets):
		return m.printLocalBlock(hintBlock{fmt.Sprintf("rewind: last selectable entry is %d", targets[i-1])})
	case !found:
		return m.printLocalBlock(hintBlock{fmt.Sprintf("rewind: %d is not an entry start; nearest are %d and %d", before, targets[i-1], targets[i])})
	}
	through := replay.RewindCuts[i]
	prefill := ""
	for _, message := range replay.Messages {
		if message.Seq >= before && message.Role == llm.RoleUser {
			prefill = message.Message.Text
			break
		}
	}
	if m.promptPending != nil || m.modelPickerInFlight || m.modelPickerLatest != nil || m.compactionInFlight {
		return m.printLocalBlock(errorBlock{"rewind: configuration pending"})
	}
	m.rewinding = true
	a, l := m.agent, m.lifecycle
	return l.command(func(ctx context.Context) tea.Msg {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.admitting || l.queued || l.configuring != 0 {
			return rewoundMsg{err: agent.ErrAdmissionBusy}
		}
		return rewoundMsg{
			through: through,
			prefill: prefill,
			err:     a.Rewind(ctx, through),
		}
	})
}

// rewound quits so the caller reopens the session
// from its journal. A draft in the input outlives
// the discarded prompt.
func (m *model) rewound(msg rewoundMsg) tea.Cmd {
	if msg.err != nil {
		m.rewinding = false
		return m.printLocalBlock(errorBlock{"rewind: " + msg.err.Error()})
	}
	prefill := msg.prefill
	if draft := m.input.Value(); strings.TrimSpace(draft) != "" {
		prefill = m.expandPastePayloads(draft)
	}
	m.rewind = &Rewind{Through: msg.through, Prefill: prefill}
	m.overlay = overlayNone
	hint := hintBlock{fmt.Sprintf("Rewound. Last entry kept: %d. Later records stay in the journal but leave the context. Files, commands, and other external effects were not undone.", msg.through)}
	l := m.lifecycle
	return tea.Sequence(
		m.printLocalBlock(hint),
		// Closing admission quits the program,
		// so it must follow the print.
		func() tea.Msg {
			l.closeAdmission()
			return tea.QuitMsg{}
		},
	)
}

func (m *model) restoreQueued() bool {
	texts := make([]string, 0, len(m.queuedMessages))
	kept := m.queuedMessages[:0]
	keptBytes := 0
	for _, item := range m.queuedMessages {
		if item.source == submitBrowser {
			kept = append(kept, item)
			keptBytes += len(item.text)
			continue
		}
		texts = append(texts, item.text)
	}
	m.queuedMessages = kept
	m.queuedMessageBytes = keptBytes
	if m.lifecycle != nil {
		m.lifecycle.setQueued(len(kept) != 0)
	}
	if len(texts) == 0 {
		return false
	}
	m.input.SetValue(strings.Join(texts, "\n"))
	m.input.CursorEnd()
	return true
}

// rewindRows closes a row at each rewind cut and each rewind record, so an
// assistant invocation shares a row with its tool results and a compaction's
// messages share a row with its end.
func rewindRows(replay *store.Replay, displays map[string]tools.Display) []rewindRow {
	cuts := replay.RewindCuts
	var (
		rows  []rewindRow
		start int
	)
	for i, record := range replay.Records {
		_, cut := slices.BinarySearch(cuts, record.Seq)
		if !cut && record.Type != store.RecordRewind {
			continue
		}
		group := replay.Records[start : i+1]
		seqs := strconv.FormatUint(record.Seq, 10)
		if len(group) > 1 {
			seqs = fmt.Sprintf("%d–%d", group[0].Seq, record.Seq)
		}
		kind, text := rewindLabel(group, displays)
		rows = append(rows, rewindRow{
			seqs:       seqs,
			before:     group[0].Seq,
			kind:       kind,
			text:       text,
			selectable: cut && start != 0,
		})
		start = i + 1
	}
	return rows
}

func rewindLabel(group []store.Record, displays map[string]tools.Display) (kind, text string) {
	first, last := group[0], group[len(group)-1]
	switch last.Type {
	case store.RecordCompactionEnd:
		return "compaction", "Context compacted"
	case store.RecordRewind:
		return "rewind", fmt.Sprintf("Rewound. Last entry kept: %d", last.RewindThrough)
	}
	switch first.Type {
	case store.RecordMessage:
		var message llm.Message
		if err := json.Unmarshal(first.Msg, &message); err != nil {
			return string(first.Role), ""
		}
		if len(message.ToolCalls) == 0 {
			return string(first.Role), message.Text
		}
		call := message.ToolCalls[0]
		kind = call.Name
		if n := len(message.ToolCalls); n > 1 {
			kind += fmt.Sprintf(" +%d", n-1)
		}
		if message.Text != "" {
			return kind, message.Text
		}
		if display := displays[call.Name]; display.Formatter != nil && len(group) > 1 {
			var result llm.Message
			if json.Unmarshal(group[1].Msg, &result) == nil {
				return kind, display.Formatter.Summary(call.Input, result.Text)
			}
		}
		return kind, string(call.Input)
	case store.RecordDiagnostic:
		var notice Notice
		if first.Name == NoticeDiagnostic && json.Unmarshal(first.Data, &notice) == nil {
			return notice.Kind, notice.Text
		}
		return "diagnostic", first.Name
	case store.RecordRuntime:
		if first.Announcement != "" {
			return "system", first.Announcement
		}
		return "runtime", first.Runtime.String()
	case store.RecordCompactionStart:
		return "compaction", "Compaction started"
	}
	return string(first.Type), ""
}

const accountingRequestTimeout = 2 * time.Second

type diskLoader struct {
	client         *http.Client
	claudeQuotaURL string
	quotaURL       string
	usageURL       string
}

func newAccountingHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext,
		},
	}
}

func newDiskLoader(client *http.Client, quotaURL, usageURL string) diskLoader {
	return diskLoader{
		client:   client,
		quotaURL: quotaURL,
		usageURL: usageURL,
	}
}

func (diskLoader) replay(dir, session string) *store.Replay {
	conv, err := store.Open(filepath.Join(dir, "sessions"), session)
	if err != nil {
		return nil
	}
	r, err := conv.Replay()
	if err != nil {
		return nil
	}
	return r
}

func (m *model) updateRewind(msg tea.KeyMsg) (tea.Cmd, bool) {
	switch msg.String() {
	case "esc":
		m.rw = rewindState{}
		m.overlay = overlayNone
		return nil, true
	case "up", "k":
		if m.rw.cursor > 0 {
			m.rw.cursor--
		}
		return nil, true
	case "down", "j":
		if m.rw.cursor < len(m.rw.rows)-1 {
			m.rw.cursor++
		}
		return nil, true
	case "enter":
		if m.rw.cursor < 0 || !m.rw.rows[m.rw.cursor].selectable {
			return nil, true
		}
		m.overlay = overlayNone
		cmd := m.rewindTo(m.rw.replay, m.rw.rows[m.rw.cursor].before)
		m.rw = rewindState{}
		return cmd, true
	}
	return nil, true
}

func (m model) rewindView() string {
	rows := m.rw.rows
	start := max(0, m.rw.cursor-rewindWindow+1)
	if start+rewindWindow > len(rows) {
		start = max(0, len(rows)-rewindWindow)
	}
	end := min(len(rows), start+rewindWindow)
	seqWidth, kindWidth := 0, 0
	for _, row := range rows[start:end] {
		seqWidth = max(seqWidth, utf8.RuneCountInString(row.seqs))
		kindWidth = max(kindWidth, utf8.RuneCountInString(row.kind))
	}
	lines := []string{
		styleAgentLabelFocused.Render("rewind — ↑/↓ to choose, enter to discard this row and everything after it, esc to cancel"),
		styleMuted.Render("Files, commands, and other external effects are not undone."),
	}
	for i := start; i < end; i++ {
		row := rows[i]
		marker := "  "
		if i == m.rw.cursor {
			marker = "> "
		}
		line := fmt.Sprintf("%s%-*s  %-*s  %s", marker, seqWidth, row.seqs, kindWidth, row.kind, rewindPreview(row.text))
		switch {
		case i == m.rw.cursor:
			line = styleCursor.Render(line)
		case row.selectable:
			line = stylePrimary.Render(line)
		default:
			line = styleMuted.Render(line)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func rewindTimeHint(t time.Time) string {
	if t.IsZero() {
		return strings.Repeat(" ", len("15:04 "))
	}
	return t.Local().Format("15:04") + " "
}

func rewindPreview(text string) string {
	if strings.HasPrefix(text, "<yah ") {
		if _, body, ok := strings.Cut(text, ">"); ok {
			text = html.UnescapeString(strings.TrimSuffix(body, "</yah>"))
		}
	}
	text = strings.Join(strings.Fields(sanitizePreviewLine(text)), " ")
	runes := []rune(text)
	if len(runes) > rewindPreviewRunes {
		return string(runes[:rewindPreviewRunes]) + "…"
	}
	return text
}

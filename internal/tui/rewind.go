package tui

import (
	"encoding/json/v2"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
)

type rewindState struct {
	items  []rewindItem
	cursor int
}

type rewindItem struct {
	role      llm.Role
	time      time.Time
	text      string
	boundary  uint64
	enterable bool
}

const (
	rewindPreviewRunes = 60

	rewindRows = 10
)

type rewindLoadedMsg struct {
	generation uint64
	items      []rewindItem
}

func (m *model) enterRewind() tea.Cmd {
	m.rewindGeneration++
	generation := m.rewindGeneration
	loader := m.loader
	session := m.session
	m.rw = rewindState{cursor: -1}
	m.overlay = overlayRewind
	return func() tea.Msg {
		replay := loader.replay(security.Root, session)
		return rewindLoadedMsg{generation: generation, items: rewindItems(replay)}
	}
}

func (m *model) applyRewindItems(items []rewindItem) bool {
	cursor := -1
	for i := range items {
		if items[i].enterable {
			cursor = i
		}
	}
	if cursor < 0 {
		return false
	}
	m.rw.items = items
	m.rw.cursor = cursor
	return true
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

func rewindItems(replay *store.Replay) []rewindItem {
	if replay == nil {
		return nil
	}
	items := make([]rewindItem, 0, len(replay.Records))
	for _, rec := range replay.Records {
		var announcement string
		switch rec.Type {
		case store.RecordSystemPrompt:
			announcement = rec.Announcement
		case store.RecordForkRuntime:
			announcement = rec.ForkRuntime.Announcement
		}
		if announcement != "" {
			items = append(items, rewindItem{role: llm.RoleSystem, text: announcement})
			continue
		}
		role := rec.Role
		if role == llm.RoleTool || rec.Type != store.RecordMessage {
			continue
		}
		text := recMsgText(rec.Msg)
		if role == llm.RoleAssistant && text == "" {
			continue
		}
		var boundary uint64
		enterable := role == llm.RoleUser
		if enterable {
			for _, row := range replay.UserRows {
				if row.Seq == rec.Seq {
					boundary = row.Boundary
					break
				}
			}
		}
		items = append(items, rewindItem{
			role:      role,
			time:      rec.Timestamp,
			text:      text,
			boundary:  boundary,
			enterable: enterable,
		})
	}
	return items
}

func recMsgText(raw []byte) string {
	var m llm.Message
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	return m.Text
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
		m.overlay = overlayNone
		return nil, true
	case "up", "k":
		m.rewindCursorUp()
		return nil, true
	case "down", "j":
		m.rewindCursorDown()
		return nil, true
	case "enter":
		return m.rewindSelect(), true
	}
	return nil, true
}

func (m *model) rewindCursorUp() {
	if m.rw.cursor > 0 {
		m.rw.cursor--
	}
}

func (m *model) rewindCursorDown() {
	if m.rw.cursor < len(m.rw.items)-1 {
		m.rw.cursor++
	}
}

func (m *model) rewindSelect() tea.Cmd {
	if m.rw.cursor < 0 || m.rw.cursor >= len(m.rw.items) {
		return nil
	}
	item := m.rw.items[m.rw.cursor]
	if !item.enterable || item.boundary == 0 {
		return nil
	}
	m.forkReq = &ForkRequest{
		SourceSession: m.session,
		ThroughSeq:    item.boundary,
	}
	m.overlay = overlayNone
	return m.quit()
}

func (m model) rewindView() string {
	items := m.rw.items
	start := max(0, m.rw.cursor-rewindRows+1)
	if start+rewindRows > len(items) {
		start = max(0, len(items)-rewindRows)
	}
	lines := []string{styleAgentLabelFocused.Render("rewind — ↑/↓ to choose, enter to fork, esc to cancel")}
	for i := start; i < len(items); i++ {
		lines = append(lines, m.rewindRow(items[i], i == m.rw.cursor))
	}
	return strings.Join(lines, "\n")
}

func (m model) rewindRow(item rewindItem, focused bool) string {
	marker := "  "
	if focused {
		marker = "> "
	}
	tag := "agent"
	style := styleMuted
	if item.role == llm.RoleSystem {
		tag = "system"
	}
	if item.role == llm.RoleUser {
		tag = "user"
		style = stylePrimary
	}
	row := marker + rewindTimeHint(item.time) + tag + ": " + rewindPreview(item.text)
	if focused {
		return styleCursor.Render(row)
	}
	return style.Render(row)
}

func rewindTimeHint(t time.Time) string {
	if t.IsZero() {
		return strings.Repeat(" ", len("15:04 "))
	}
	return t.Local().Format("15:04") + " "
}

func rewindPreview(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	runes := []rune(text)
	if len(runes) > rewindPreviewRunes {
		return string(runes[:rewindPreviewRunes]) + "…"
	}
	return text
}

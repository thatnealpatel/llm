package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

type picker struct {
	title    string
	rows     []string // pre-rendered label per row (no glyph or style)
	cursor   int
	current  int // index of the currently-active item, or -1
	onSelect func(*model, int) tea.Cmd
}

func openPicker[T any](m *model, title string, items []T, current int, label func(T) string, selectItem func(*model, T) tea.Cmd) {
	rows := make([]string, len(items))
	for i, item := range items {
		rows[i] = label(item)
	}
	m.overlay = overlayPicker
	m.picker = &picker{title: title, rows: rows, current: current, cursor: max(0, current),
		onSelect: func(live *model, i int) tea.Cmd { return selectItem(live, items[i]) },
	}
}

func (p *picker) update(m *model, msg tea.KeyMsg) (tea.Cmd, bool) {
	switch msg.String() {
	case "esc":
		return nil, false // caller clears the overlay
	case "up", "k":
		p.cursor = max(0, p.cursor-1)
	case "down", "j":
		p.cursor = min(len(p.rows)-1, p.cursor+1)
	case "enter":
		if p.cursor < 0 || p.cursor >= len(p.rows) {
			return nil, false
		}
		return p.onSelect(m, p.cursor), false
	}
	return nil, true // swallow other keys
}

func (p *picker) view() string {
	lines := make([]string, 0, len(p.rows)+1)
	lines = append(lines, styleAgentLabelFocused.Render(p.title))
	for i, label := range p.rows {
		lines = append(lines, pickerRow(label, i == p.cursor, i == p.current))
	}
	return strings.Join(lines, "\n")
}

func pickerRow(label string, focused, current bool) string {
	marker := "  "
	if focused {
		marker = "> "
	}
	row := marker + label
	if current {
		row += "  (current)"
	}
	if focused {
		return styleCursor.Render(row)
	}
	if current {
		return stylePrimary.Render(row)
	}
	return styleMuted.Render(row)
}

package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// pasteBurstWindow is the inter-key gap that
// marks a CR as part of a paste burst, not user
// submit, preventing premature send. (#120)
const pasteBurstWindow = 10 * time.Millisecond

type pastePayload struct {
	marker  string
	payload string
}

func (m *model) isBurstEnter(prevKey time.Time) bool {
	return time.Since(prevKey) < pasteBurstWindow
}

func pasteMarker(n, seq int) string {
	return fmt.Sprintf("[paste %d: %d lines, TAB to expand]", seq, n)
}

func (m *model) handlePaste(msg tea.KeyMsg) bool {
	text := string(msg.Runes)
	if !strings.Contains(text, "\n") {
		// Single-line paste: insert inline as-is.
		return false
	}
	n := strings.Count(text, "\n") + 1
	m.pasteSeq++
	marker := pasteMarker(n, m.pasteSeq)
	m.pastePending = append(m.pastePending, pastePayload{
		marker:  marker,
		payload: text,
	})
	m.input.InsertString(marker)
	m.resizeInput()
	return true
}

func (m *model) handlePasteBackspace() bool {
	if len(m.pastePending) == 0 {
		return false
	}
	val := m.input.Value()
	pos := cursorOffset(m)
	if pos <= 0 || val[pos-1] != ']' {
		return false
	}
	left := val[:pos]
	// Try each registered marker, newest first so
	// nested/adjacent markers at the same position
	// resolve to the most recent paste.
	for i, pp := range slices.Backward(m.pastePending) {

		if strings.HasSuffix(left, pp.marker) {
			// Remove the marker from the buffer.
			start := pos - len(pp.marker)
			newVal := val[:start] + val[pos:]
			m.input.SetValue(newVal)
			// Restore cursor to marker start.
			setCursorAbsolute(m, start)
			m.resizeInput()
			// Remove registry entry.
			m.pastePending = append(m.pastePending[:i], m.pastePending[i+1:]...)
			return true
		}
	}
	return false
}

func cursorOffset(m *model) int {
	val := m.input.Value()
	row := m.input.Line()
	info := m.input.LineInfo()

	off := 0
	for range row {
		nl := strings.IndexByte(val[off:], '\n')
		if nl < 0 {
			return len(val)
		}
		off += nl + 1
	}
	lineStr := val[off:]
	if nl := strings.IndexByte(lineStr, '\n'); nl >= 0 {
		lineStr = lineStr[:nl]
	}
	runes := []rune(lineStr)
	charOff := min(info.ColumnOffset, len(runes))
	byteLen := len(string(runes[:charOff]))
	return off + byteLen
}

func setCursorAbsolute(m *model, byteOff int) {
	val := m.input.Value()
	before := val[:byteOff]
	row := strings.Count(before, "\n")
	lastNL := strings.LastIndexByte(before, '\n')
	col := len([]rune(before[lastNL+1:]))

	m.input.CursorStart()
	for range row {
		m.input.CursorDown()
	}
	m.input.SetCursor(col)
}

func (m *model) handlePasteTab() bool {
	if len(m.pastePending) == 0 {
		return false
	}
	val := m.input.Value()
	for _, pp := range m.pastePending {
		val = strings.Replace(val, pp.marker, pp.payload, 1)
	}
	m.pastePending = nil
	m.input.SetValue(val)
	m.input.CursorEnd()
	m.resizeInput()
	return true
}

func (m *model) expandPastePayloads(text string) string {
	for _, pp := range m.pastePending {
		text = strings.Replace(text, pp.marker, pp.payload, 1)
	}
	return text
}

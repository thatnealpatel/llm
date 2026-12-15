package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/tools"
)

const mainAgentID = "main"

const (
	activityMax        = 37
	activityPreviewMax = 13
	activityLineBytes  = 256
)

type rowKind int

const (
	kindAgent rowKind = iota
	kindTask
)

type activityKind int

const (
	activitySummary activityKind = iota
	activityProgress
)

type activityEntry struct {
	kind       activityKind
	line       string
	toolHead   string
	toolStatus agentStatus
}

type agentStatus int

const (
	statusIdle agentStatus = iota
	statusWorking
	statusError
	statusDone
)

type agentRow struct {
	key         string
	depth       int
	recursive   bool
	label       string
	kind        rowKind
	status      agentStatus
	activity    []activityEntry
	activityIDs map[string]int

	toolCalls int
	effort    string

	state           agent.SubagentState
	stateElapsedSec float64
	stateAt         time.Time
	terminalReason  agent.SubagentTerminalReason

	agentID     string
	id          string
	modelName   string
	contextPct  float64
	tokPerSec   float64
	elapsedSec  float64
	startedAt   time.Time
	timeout     time.Duration
	compactions int
}

func (m model) cancelFocusedCommand() tea.Cmd {
	if m.panelFocus < 0 || m.panelFocus >= len(m.registry.rows) {
		return nil
	}
	row := m.registry.rows[m.panelFocus]
	if row.kind == kindAgent && row.key == mainAgentID {
		return nil
	}
	root := m.agent
	label := row.label
	agentID := row.agentID
	id := row.id
	kind := row.kind
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		work := agent.NewWorkTree(root)
		cancelled := false
		if kind == kindAgent {
			cancelled = work.CancelID(ctx, agentID)
		} else if kind == kindTask {
			cancelled = work.CancelTask(ctx, agentID, id)
		}
		return focusedCancellationMsg{label: label, cancelled: cancelled}
	})
}

type registry struct {
	rows         []*agentRow
	byID         map[string]*agentRow
	completed    map[string]*agentRow
	lastTerminal *agentRow
}

func newRegistry() registry {
	main := &agentRow{
		key:    mainAgentID,
		label:  mainAgentID,
		status: statusIdle,
	}
	return registry{
		rows:      []*agentRow{main},
		byID:      map[string]*agentRow{mainAgentID: main},
		completed: make(map[string]*agentRow),
	}
}

func (r *registry) insertChild(row *agentRow, parentID string) bool {
	if parentID == "" {
		parentID = mainAgentID
	}
	parent := r.byID[parentID]
	if parent == nil {
		return false
	}
	row.depth = parent.depth + 1
	parentIndex := slices.Index(r.rows, parent)
	insertAt := parentIndex + 1
	for insertAt < len(r.rows) {
		next := r.rows[insertAt]
		if next.depth <= parent.depth {
			break
		}
		insertAt++
	}
	r.rows = slices.Insert(r.rows, insertAt, row)
	r.byID[row.key] = row
	return true
}

func (r *registry) remove(id string) {
	if id == mainAgentID || r.byID[id] == nil {
		return
	}
	delete(r.byID, id)
	for i, row := range r.rows {
		if row.key == id {
			r.rows = append(r.rows[:i], r.rows[i+1:]...)
			return
		}
	}
}

func (r *registry) applySubagent(ev agent.SubagentEvent, now time.Time) {
	id := ev.ID
	switch ev.Phase {
	case agent.SubagentStarted:
		if ev.ID == "" || r.byID[id] != nil {
			return
		}
		startedAt := ev.StartedAt
		if startedAt.IsZero() {
			startedAt = now
		}
		row := r.completed[ev.ID]
		if row == nil {
			row = &agentRow{key: id, kind: kindAgent}
		}
		row.label = ev.Slug
		row.recursive = ev.Recursive
		row.status = statusWorking
		row.activityIDs = make(map[string]int)
		row.agentID = ev.ID
		row.effort = string(ev.EffectiveEffort)
		row.startedAt = startedAt
		row.state = ""
		row.stateElapsedSec = 0
		row.stateAt = time.Time{}
		row.terminalReason = ""
		row.contextPct = 0
		row.tokPerSec = 0
		r.foldStats(row, ev.Stats, now)
		if !r.insertChild(row, ev.ParentID) {
			return
		}
		delete(r.completed, ev.ID)
		r.lastTerminal = nil
	case agent.SubagentCompacted:
		if row := r.byID[id]; row != nil {
			row.compactions = ev.Compactions
		}
	case agent.SubagentUpdated:
		if row := r.byID[id]; row != nil {
			row.recursive = ev.Recursive
			if !ev.StartedAt.IsZero() {
				row.startedAt = ev.StartedAt
			}
			if ev.EffectiveEffort != "" {
				row.effort = string(ev.EffectiveEffort)
			}
			r.foldStats(row, ev.Stats, now)
		}
	case agent.SubagentFinished:
		row := r.byID[id]
		if row == nil {
			return
		}
		r.foldStats(row, ev.Stats, now)
		row.activityIDs = nil
		r.lastTerminal = row
		r.completed[ev.ID] = row
		r.remove(id)
	}
}

func (r *registry) applyTool(ev agent.ToolEvent) {
	if row := r.byID[ev.AgentID]; row != nil {
		r.foldStats(row, ev.Stats, time.Now())
		if ev.Phase == agent.ToolStart {
			row.toolCalls++
		}
	}

	if ev.TaskSlug != "" {
		if ev.Phase == agent.ToolPromoted && ev.AgentID == "" {
			main := r.byID[mainAgentID]
			if index, ok := main.activityIDs[ev.CallID]; ok {
				main.discardActivity(index)
				if len(main.activityIDs) == 0 {
					main.status = statusIdle
				}
			}
		}
		r.applyTask(ev)
		return
	}
	var row *agentRow
	if ev.AgentID == "" {
		row = r.byID[mainAgentID]
	} else {
		row = r.byID[ev.AgentID]
		if row == nil {
			return
		}
	}
	name := strings.TrimPrefix(ev.Name, tools.NamePrefix)
	if ev.Unregistered {
		name = unregisteredToolLabel(ev.Name)
	}
	switch ev.Phase {
	case agent.ToolStart:
		row.status = statusWorking
		row.pushActivityFor(ev.CallID, "→ "+activityLabel(name, ev.Detail))
	case agent.ToolDone:
		glyph := "✓"
		status := statusDone
		if ev.Terminal.Outcome != agent.OutcomeOK {
			glyph = "✗"
			status = statusError
		}
		toolHead := glyph + " " + name
		row.finishActivity(ev.CallID, glyph+" "+activityLabel(name, ev.Detail)+activityDoneSuffix(ev), toolHead, status)
		if ev.AgentID == "" {
			if ev.Terminal.Outcome == agent.OutcomeOK {
				row.status = statusDone
			} else {
				row.status = statusError
			}
		}
	}
}

func (r *registry) applyTask(ev agent.ToolEvent) {
	id := "task:" + ev.CallID
	row := r.byID[id]
	if row == nil && (ev.Phase == agent.ToolStart || ev.Phase == agent.ToolPromoted) {
		startedAt := ev.StartedAt
		if startedAt.IsZero() {
			startedAt = time.Now()
		}
		row = &agentRow{
			key:         id,
			label:       ev.TaskSlug,
			kind:        kindTask,
			status:      statusWorking,
			activityIDs: make(map[string]int),
			agentID:     ev.AgentID,
			id:          ev.CallID,
			startedAt:   startedAt,
			timeout:     ev.Timeout,
		}
		if !r.insertChild(row, ev.AgentID) {
			return
		}
	}
	if row == nil {
		return
	}
	switch ev.Phase {
	case agent.ToolStart, agent.ToolPromoted:
		row.pushActivityFor(ev.CallID, "→ "+activityLabel(strings.TrimPrefix(ev.Name, tools.NamePrefix), ev.Detail))
	case agent.ToolProgress:
		row.pushActivity(activityProgress, ev.Output)
	case agent.ToolDone:
		r.remove(id)
	}
}

func (r *registry) hasLiveTimedRow() bool {
	for _, row := range r.rows {
		if row.key != mainAgentID && (row.kind == kindAgent || row.kind == kindTask) {
			return true
		}
	}
	return false
}

func (r *registry) updateSubagentElapsed(now time.Time) {
	for _, row := range r.rows {
		if row.key == mainAgentID {
			continue
		}
		if !row.startedAt.IsZero() {
			row.elapsedSec = max(row.elapsedSec, now.Sub(row.startedAt).Seconds(), 0)
		}
		if row.kind == kindAgent && !row.stateAt.IsZero() {
			row.stateElapsedSec = max(row.stateElapsedSec, now.Sub(row.stateAt).Seconds(), 0)
		}
	}
}

const subagentTelemetryInterval = time.Second

type subagentTelemetryTickMsg struct{}

func subagentTelemetryTickCmd() tea.Cmd {
	return tea.Tick(subagentTelemetryInterval, func(time.Time) tea.Msg {
		return subagentTelemetryTickMsg{}
	})
}

func (r *registry) foldStats(row *agentRow, s agent.SubagentStats, now time.Time) {
	if s.ModelName != "" {
		row.modelName = s.ModelName
	}
	row.contextPct = s.ContextPct
	row.tokPerSec = s.TokPerSec
	row.elapsedSec = max(s.ElapsedSec, 0)
	row.compactions = s.Compactions
	if s.TerminalReason != "" {
		row.terminalReason = s.TerminalReason
	}
	if s.State != "" {
		row.state = s.State
		row.stateElapsedSec = max(s.StateElapsedSec, 0)
		row.stateAt = now.Add(-time.Duration(row.stateElapsedSec * float64(time.Second)))
	}
}

func (r *agentRow) pushActivity(kind activityKind, line string) {
	r.activity = append(r.activity, activityEntry{kind: kind, line: line})
	if len(r.activity) <= activityMax {
		return
	}
	for i, entry := range r.activity {
		if entry.kind == activityProgress {
			r.discardActivity(i)
			return
		}
	}
	r.discardActivity(0)
}

func (r *agentRow) discardActivity(index int) {
	for id, activityIndex := range r.activityIDs {
		switch {
		case activityIndex == index:
			delete(r.activityIDs, id)
		case activityIndex > index:
			r.activityIDs[id] = activityIndex - 1
		}
	}
	copy(r.activity[index:], r.activity[index+1:])
	r.activity = r.activity[:len(r.activity)-1]
}

func (r *agentRow) pushActivityFor(id string, line string) {
	r.pushActivity(activitySummary, line)
	if id != "" {
		if r.activityIDs == nil {
			r.activityIDs = make(map[string]int)
		}
		r.activityIDs[id] = len(r.activity) - 1
	}
}

func (r *agentRow) finishActivity(id string, line, toolHead string, status agentStatus) {
	entry := activityEntry{
		kind:       activitySummary,
		line:       line,
		toolHead:   toolHead,
		toolStatus: status,
	}
	if index, ok := r.activityIDs[id]; ok && index >= 0 && index < len(r.activity) {
		r.activity[index] = entry
		delete(r.activityIDs, id)
		return
	}
	r.pushActivity(activitySummary, line)
	r.activity[len(r.activity)-1].toolHead = toolHead
	r.activity[len(r.activity)-1].toolStatus = status
}

func activityLabel(name, detail string) string {
	if detail != "" {
		return name + " " + strings.ReplaceAll(detail, "\n", " ")
	}
	return name
}

func activityDoneSuffix(ev agent.ToolEvent) string {
	var parts []string
	if ev.OriginalBytes > 0 {
		parts = append(parts, humanBytes(ev.OriginalBytes))
	}
	if ev.Output != "" {
		n := strings.Count(ev.Output, "\n")
		if !strings.HasSuffix(ev.Output, "\n") {
			n++
		}
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d lines", n))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " · " + strings.Join(parts, " · ")
}

func humanBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.0f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

func rowGlyph(kind rowKind, status agentStatus, focused bool) string {
	switch kind {
	case kindTask:
		return taskGlyph(status, focused)
	default:
		return agentGlyph(status, focused)
	}
}

func agentGlyph(status agentStatus, focused bool) string {
	glyph := "○"
	if focused {
		glyph = "●"
	}
	return dotStyle(status).Render(glyph)
}

func taskGlyph(status agentStatus, focused bool) string {
	glyph := "◇"
	if focused {
		glyph = "◆"
	}
	return dotStyle(status).Render(glyph)
}

func dotStyle(status agentStatus) lipgloss.Style {
	switch status {
	case statusWorking:
		return styleDotWorking
	case statusError:
		return styleDotError
	case statusDone:
		return styleDotDone
	default:
		return styleDotIdle
	}
}

func (m model) subPanel() string {
	labelWidth := 0
	var widths metaWidths
	cells := make([]metaCells, len(m.registry.rows))
	for i, row := range m.registry.rows {
		c := rowCells(row)
		cells[i] = c
		if c == (metaCells{}) {
			continue
		}
		labelWidth = max(labelWidth, row.depth*2+lipgloss.Width(m.rowDisplayLabel(row)))
		widths.grow(c)
	}
	lines := []string{""}
	for i, row := range m.registry.rows {
		focused := m.panelFocus == i
		display := m.rowDisplayLabel(row)
		label := styleAgentLabel.Bold(row.recursive).Render(display)
		if focused {
			label = styleAgentLabelFocused.Render(display)
		}
		line := "  " + strings.Repeat(" ", row.depth*2) + rowGlyph(row.kind, row.status, focused) + " " + label
		if c := cells[i]; c != (metaCells{}) {
			pad := strings.Repeat(" ", labelWidth-row.depth*2-lipgloss.Width(display))
			line += pad + "    " + styleHint.Render(c.render(widths))
		}
		if m.width > 0 {
			line = lipgloss.NewStyle().MaxWidth(m.width).Render(line)
		}
		lines = append(lines, line)
	}
	if row := m.registry.lastTerminal; row != nil {
		notice := row.label
		if row.terminalReason != "" {
			notice += " · terminal " + string(row.terminalReason)
		}
		line := "  " + styleHint.Render(notice)
		if m.width > 0 {
			line = lipgloss.NewStyle().MaxWidth(m.width).Render(line)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func (m model) rowDisplayLabel(row *agentRow) string {
	if row.key == mainAgentID && m.session != "" {
		if m.webURL != "" {
			return fmt.Sprintf("%s (%s)", m.session, m.webURL)
		}
		return m.session
	}
	if row.effort == "" {
		return row.label
	}
	return fmt.Sprintf("%s (%s)", row.label, row.effort)
}

type metaCells struct {
	elapsed, model, ctx, rate string
}

type metaWidths struct {
	elapsed, model, ctx, rate int
}

func (w *metaWidths) grow(c metaCells) {
	w.elapsed = max(w.elapsed, lipgloss.Width(c.elapsed))
	w.model = max(w.model, lipgloss.Width(c.model))
	w.ctx = max(w.ctx, lipgloss.Width(c.ctx))
	w.rate = max(w.rate, lipgloss.Width(c.rate))
}

func rowCells(row *agentRow) metaCells {
	var c metaCells
	if row.elapsedSec > 0 {
		c.elapsed = shortDuration(time.Duration(row.elapsedSec * float64(time.Second)))
	}
	c.model = row.modelName
	if row.state == agent.SubagentPreparing {
		c.model = string(agent.SubagentPreparing)
	}
	if row.contextPct > 0 {
		c.ctx = fmt.Sprintf("ctx %d%%", int(row.contextPct*100+0.5))
	}
	if row.tokPerSec > 0 {
		c.rate = humanRate(row.tokPerSec)
	}
	return c
}

type metaRenderer struct {
	b       strings.Builder
	visible bool
}

func (r *metaRenderer) cell(text string, width int) {
	if width == 0 {
		return
	}
	const separator = " · "
	if text == "" {
		r.b.WriteString(strings.Repeat(" ", lipgloss.Width(separator)+width))
		return
	}
	if r.visible {
		r.b.WriteString(separator)
	} else {
		r.b.WriteString(strings.Repeat(" ", lipgloss.Width(separator)))
	}
	r.b.WriteString(text)
	r.b.WriteString(strings.Repeat(" ", width-lipgloss.Width(text)))
	r.visible = true
}

// render pads by display width, not len: the
// `·` separator and glyphs are multi-byte, and
// absent cells must still hold their column so
// later fields stay put.
func (c metaCells) render(w metaWidths) string {
	r := metaRenderer{visible: c.elapsed != ""}
	r.b.WriteString(strings.Repeat(" ", w.elapsed-lipgloss.Width(c.elapsed)))
	r.b.WriteString(c.elapsed)
	r.b.WriteString("   ")
	r.cell(c.model, w.model)
	r.cell(c.ctx, w.ctx)
	r.cell(c.rate, w.rate)
	return strings.TrimRight(r.b.String(), " ")
}

func (m model) subagentBox() string {
	row := m.previewSubagentRow()
	if row == nil {
		return ""
	}
	return m.renderSubagentBox(row)
}

func (m model) previewSubagentRow() *agentRow {
	return m.hoveredSubagentRow()
}

func (m model) hoveredSubagentRow() *agentRow {
	if m.panelFocus < 1 || m.panelFocus >= len(m.registry.rows) {
		return nil
	}
	return m.registry.rows[m.panelFocus]
}

func clipActivityLine(line string) string {
	if len(line) <= activityLineBytes {
		return line
	}
	n := activityLineBytes
	for n > 0 && !utf8.RuneStart(line[n]) {
		n--
	}
	return line[:n]
}

func (row *agentRow) previewLines(styled bool) []string {
	if row.kind == kindTask && len(row.activity) > 0 {
		// Pin the invocation and reserve two padding lines in
		// the task box.
		command := tailActivityLines(row.activity[:1], 1, styled)
		return append(command, tailActivityLines(row.activity[1:], activityPreviewMax-3, styled)...)
	}
	return tailActivityLines(row.activity, activityPreviewMax, styled)
}

func tailActivityLines(activity []activityEntry, limit int, styled bool) []string {
	var lines []string
	for i := len(activity) - 1; i >= 0 && len(lines) < limit; i-- {
		entry := activity[i]
		text := strings.TrimSuffix(entry.line, "\n")
		for len(lines) < limit {
			j := strings.LastIndexByte(text, '\n')
			line := text[j+1:]
			if !styled {
				line = strings.ToValidUTF8(clipActivityLine(line), "?")
			}
			line = sanitizePreviewLine(line)
			if styled && j < 0 && entry.toolHead != "" && strings.HasPrefix(line, entry.toolHead) {
				style := styleToolHead.Foreground(success)
				if entry.toolStatus == statusError {
					style = styleToolHeadErr
				}
				line = style.Render(entry.toolHead) + strings.TrimPrefix(line, entry.toolHead)
			}
			lines = append(lines, line)
			if j < 0 {
				break
			}
			text = text[:j]
		}
	}
	slices.Reverse(lines)
	return lines
}

func sanitizePreviewLine(line string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.Strip(line))
}

func (m model) renderSubagentBox(row *agentRow) string {
	w := min(m.subagentBoxWidth(), max(m.width, 0))
	inner := w - 4
	label := row.label
	if row.kind == kindTask {
		if row.elapsedSec > 0 {
			label += " · elapsed " + shortDuration(time.Duration(row.elapsedSec*float64(time.Second)))
		}
		if row.timeout > 0 {
			label += " · " + shortDuration(row.timeout) + " timeout"
		}
	}
	title := " " + rowGlyph(row.kind, row.status, false) + " " + label + " "
	footerParts := make([]string, 0, 3)
	if row.terminalReason != "" {
		footerParts = append(footerParts, "terminal "+string(row.terminalReason))
	}
	if row.state != "" {
		footerParts = append(footerParts, fmt.Sprintf("%s %s", row.state, shortDuration(time.Duration(row.stateElapsedSec*float64(time.Second)))))
	}
	activity := row.previewLines(true)
	activityLimit := len(activity)
	taskPadding := row.kind == kindTask
	if m.height > 0 {
		available := max(m.height-2-len(footerParts), 0)
		taskPadding = taskPadding && available >= 3
		if taskPadding {
			available -= 2
		}
		activityLimit = available
	}
	if len(activity) > activityLimit {
		if row.kind == kindTask && activityLimit > 0 {
			activity = append(activity[:1], activity[len(activity)-activityLimit+1:]...)
		} else {
			activity = activity[len(activity)-activityLimit:]
		}
	}
	if taskPadding {
		activity = append([]string{""}, activity...)
		activity = append(activity, "")
	}
	body := strings.Join(activity, "\n")
	var footer string
	if len(footerParts) > 0 {
		footer = " " + strings.Join(footerParts, " · ") + " "
	}
	headerRight := ""
	footerRight := ""
	if row.kind == kindAgent {
		headerRight = fmt.Sprintf(" %d tool calls ", row.toolCalls)
		if row.toolCalls == 1 {
			headerRight = " 1 tool call "
		}
		footerRight = fmt.Sprintf(" %d compacts ", row.compactions)
	}
	return renderStyledBorderedBox(title, headerRight, body, footer, footerRight, inner)
}

// renderStyledBorderedBox trusts body to contain only sanitized text and
// styling generated by this package.
func renderStyledBorderedBox(title, headerRight, body, footer, footerRight string, inner int) string {
	inner = max(inner, 0)
	headerRight = ansi.Truncate(headerRight, inner, "…")
	title = ansi.Truncate(title, max(inner-lipgloss.Width(headerRight), 0), "…")
	footer = ansi.Truncate(footer, inner, "…")
	footerRight = ansi.Truncate(footerRight, inner, "…")
	if lipgloss.Width(footer)+lipgloss.Width(footerRight) > inner {
		footerRight = ""
	}
	topFill := max(inner-lipgloss.Width(title)-lipgloss.Width(headerRight), 0)
	top := styleBorderMuted.Render("╭─") + styleHint.Render(title) + styleBorderMuted.Render(strings.Repeat("─", topFill)) + styleHint.Render(headerRight) + styleBorderMuted.Render("─╮")
	var mid strings.Builder
	for line := range strings.SplitSeq(body, "\n") {
		line = ansi.Truncate(line, max(inner, 0), "…")
		pad := max(inner-lipgloss.Width(line), 0)
		mid.WriteString(styleBorderMuted.Render("│") + " " + line + strings.Repeat(" ", pad) + " " + styleBorderMuted.Render("│") + "\n")
	}
	botFill := max(inner-lipgloss.Width(footer)-lipgloss.Width(footerRight), 0)
	bot := styleBorderMuted.Render("╰─") + styleHint.Render(footer) + styleBorderMuted.Render(strings.Repeat("─", botFill)) + styleHint.Render(footerRight) + styleBorderMuted.Render("─╯")
	return top + "\n" + mid.String() + bot
}

func (m model) subagentBoxWidth() int {
	w := min(
		// border + padding
		max(

			m.width-4, 40), 80)
	return w
}

func shortDuration(d time.Duration) string {
	d = d.Truncate(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

var (
	fgPrimary = lipgloss.AdaptiveColor{Light: "#2d2d2d", Dark: "#e6e6e6"} // primary text
	fgMuted   = lipgloss.AdaptiveColor{Light: "#8a8a8a", Dark: "#8a8a8a"} // hints, placeholders, secondary
	fgDetail  = lipgloss.AdaptiveColor{Light: "#4a4a4a", Dark: "#bdbdbd"} // tool detail text, slightly muted black

	accent = lipgloss.Color("#0e7187")

	brand = lipgloss.Color("#00ADD8")

	success = lipgloss.Color("#457b24") // diff add, written content
	danger  = lipgloss.Color("#b7141e") // errors, diff delete

	working = lipgloss.Color("#b58900")                                 // working / in-progress, amber
	idle    = lipgloss.AdaptiveColor{Light: "#5a5a5a", Dark: "#9a9a9a"} // idle / inactive, muted black
)

var (
	styleHint     = lipgloss.NewStyle().Foreground(fgMuted)
	styleHintBold = lipgloss.NewStyle().Foreground(fgMuted).Bold(true)
	styleErr      = lipgloss.NewStyle().
			Border(lipgloss.Border{Left: "┃"}, false, false, false, true).
			BorderForeground(danger).
			Background(lipgloss.Color("#f6d5d7")).
			Foreground(lipgloss.Color("#000000")).
			Bold(true).
			MarginLeft(2).
			PaddingLeft(1)
	styleBrand = lipgloss.NewStyle().Foreground(brand).Bold(true)

	styleStatus = lipgloss.NewStyle().Foreground(fgMuted)
	styleSpin   = lipgloss.NewStyle().Foreground(accent)

	styleFast = lipgloss.NewStyle().Foreground(fgPrimary).Bold(true)

	styleInput = lipgloss.NewStyle().Border(lipgloss.NormalBorder(), true, false, true, false).BorderForeground(fgMuted).PaddingLeft(1).PaddingRight(1)

	styleToolHead    = lipgloss.NewStyle().Foreground(accent).Bold(true)
	styleToolHeadErr = lipgloss.NewStyle().Foreground(danger).Bold(true)
	styleToolDetail  = lipgloss.NewStyle().Foreground(fgDetail)

	styleDotIdle    = lipgloss.NewStyle().Foreground(idle)
	styleDotWorking = lipgloss.NewStyle().Foreground(working)
	styleDotError   = lipgloss.NewStyle().Foreground(danger)
	styleDotDone    = lipgloss.NewStyle().Foreground(success)

	styleAgentLabel        = lipgloss.NewStyle().Foreground(fgMuted)
	styleAgentLabelFocused = lipgloss.NewStyle().Foreground(fgPrimary).Bold(true)

	styleUser = lipgloss.NewStyle().
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(fgMuted).
			Foreground(fgPrimary).
			Margin(1, 0, 1, 2).
			PaddingLeft(1)

	styleBorderMuted = lipgloss.NewStyle().Foreground(fgMuted)

	stylePrimary     = lipgloss.NewStyle().Foreground(fgPrimary)
	stylePrimaryBold = stylePrimary.Bold(true)
	styleMuted       = lipgloss.NewStyle().Foreground(fgMuted)
	styleCursor      = lipgloss.NewStyle().Foreground(accent).Bold(true)

	styleDiffAdd = lipgloss.NewStyle().Foreground(success)
	styleDiffDel = lipgloss.NewStyle().Foreground(danger)

	styleDiffChange = lipgloss.NewStyle().Foreground(working)
)

func hintKeys(pairs ...string) string {
	var b strings.Builder
	for i := 0; i < len(pairs)-1; i += 2 {
		if i > 0 {
			b.WriteString("  ")
		}
		b.WriteString(styleHintBold.Render(pairs[i]))
		b.WriteString(" ")
		b.WriteString(styleHint.Render(pairs[i+1]))
	}
	return b.String()
}

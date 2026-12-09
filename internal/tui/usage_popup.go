package tui

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/supermarket"
	"patel.codes/llm/internal/yetwork"
)

const (
	usageColWidth        = 14
	usageRefreshInterval = time.Minute
)

type usageMsg struct {
	snapshot *supermarket.UsageResponse
}

func (m model) fetchUsage() tea.Cmd {
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		return usageMsg{snapshot: m.loader.fetchUsage(ctx, m.session)}
	})
}

func (m model) waitForUsage() tea.Cmd {
	if m.lifecycle != nil && !m.lifecycle.acceptsWork() {
		return nil
	}
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		timer := time.NewTimer(usageRefreshInterval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		return usageMsg{snapshot: m.loader.fetchUsage(ctx, m.session)}
	})
}

func (m *model) enterUsage() {
	m.overlay = overlayUsage
}

func (m *model) updateUsage(msg tea.KeyMsg) (tea.Cmd, bool) {
	switch msg.String() {
	case "esc", "q":
		m.overlay = overlayNone
		return nil, true
	}
	return nil, true
}

func (m model) usageView() string {
	lines := m.usageLines()
	lines[0] = styleAgentLabelFocused.Render(lines[0] + ", esc to close")
	return strings.Join(lines, "\n")
}

func (m model) usageLines() []string {
	title := "usage — token totals"
	if m.usageStale {
		title += " (stale)"
	}
	lines := []string{
		title,
		usageRow(styleMuted, "tokens", "input", "cached", "output"),
		usageTotalsRow("session", m.usageSession()),
		usageTotalsRow("lifetime", m.usageLifetime()),
	}
	if usageIsPartial(m.usageSession()) || usageIsPartial(m.usageLifetime()) {
		lines = append(lines, styleMuted.Render("  * partial provider reporting"))
	}
	return append(lines, m.codexQuotaLines()...)
}

func usageRow(style interface{ Render(...string) string }, values ...string) string {
	var row strings.Builder
	row.WriteString("  ")
	for _, value := range values {
		row.WriteString(usageCell(value))
	}
	return style.Render(row.String())
}

func usageCell(value string) string {
	return fmt.Sprintf("%-*s", usageColWidth, value)
}

func usageTotalsRow(label string, totals *supermarket.UsageTotals) string {
	if totals == nil {
		return usageRow(stylePrimary, label, "—", "—", "—")
	}
	return usageRow(stylePrimary,
		label,
		usageTokenValue(totals.InputTokens, totals.Partial, "input_tokens"),
		usageTokenValue(totals.CachedInputTokens, totals.Partial, "cached_input_tokens"),
		usageTokenValue(totals.OutputTokens, totals.Partial, "output_tokens"),
	)
}

func usageTokenValue(value *int64, partial []string, field string) string {
	if value == nil {
		return "—"
	}
	formatted := strings.ReplaceAll(humanCount(*value), ".0", "")
	if slices.Contains(partial, field) {
		formatted += "*"
	}
	return formatted
}

func usageIsPartial(totals *supermarket.UsageTotals) bool {
	if totals == nil {
		return false
	}
	for _, field := range totals.Partial {
		if field == "input_tokens" || field == "cached_input_tokens" || field == "output_tokens" {
			return true
		}
	}
	return false
}

func (m model) usageSession() *supermarket.UsageTotals {
	return m.sessionUsage
}

func (m model) usageLifetime() *supermarket.UsageTotals {
	return m.lifetimeUsage
}

func (m model) usageStatus() string {
	totals := m.usageSession()
	input, cached, output := "—", "—", "—"
	cachedStyle := stylePrimary
	if totals != nil {
		input = usageTokenValue(totals.InputTokens, totals.Partial, "input_tokens")
		cached = usageTokenValue(totals.CachedInputTokens, totals.Partial, "cached_input_tokens")
		if totals.InputTokens != nil && totals.CachedInputTokens != nil && *totals.InputTokens > 0 &&
			float64(*totals.CachedInputTokens)/float64(*totals.InputTokens) < 0.80 {
			cachedStyle = cachedStyle.Foreground(working)
		}
		output = usageTokenValue(totals.OutputTokens, totals.Partial, "output_tokens")
	}
	status := statusField("in", input) + styleMuted.Render(" / cache ") + cachedStyle.Render(cached) + styleMuted.Render(" / ") + statusField("out", output)
	if m.usageStale {
		status += styleStatus.Render(" stale")
	}
	return status
}

func (d diskLoader) fetchUsage(ctx context.Context, session string) *supermarket.UsageResponse {
	u, err := url.Parse(d.usageURL)
	if err != nil {
		return nil
	}
	query := u.Query()
	query.Set("session", session)
	u.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(ctx, accountingRequestTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var result *supermarket.UsageResponse
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil
	}
	return result
}

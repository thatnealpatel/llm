package tui

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/proxy"
	"patel.codes/llm/internal/yetwork"
)

const claudeQuotaRefreshInterval = 10 * time.Second

type claudeQuotaMsg struct {
	quota *float64
}

func (m model) pollClaudeQuota(delay time.Duration) tea.Cmd {
	if m.loader.claudeQuotaURL == "" || (m.lifecycle != nil && !m.lifecycle.acceptsWork()) {
		return nil
	}
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		return claudeQuotaMsg{quota: m.loader.fetchClaudeQuota(ctx)}
	})
}

func (d diskLoader) fetchClaudeQuota(ctx context.Context) *float64 {
	ctx, cancel := context.WithTimeout(ctx, accountingRequestTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(ctx, http.MethodGet, d.claudeQuotaURL, nil)
	if err != nil {
		slog.Error("build Claude quota request", "err", err)
		return nil
	}
	resp, err := d.client.Do(req)
	if err != nil {
		slog.Error("fetch Claude quota", "err", err)
		return nil
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusOK:
		var quota *float64
		if json.UnmarshalRead(resp.Body, &quota) != nil || quota == nil {
			slog.Error("expected a JSON number from Claude quota endpoint")
			return nil
		}
		return quota
	default:
		slog.Error("fetch Claude quota", "status", resp.StatusCode)
		return nil
	}
}

func formatClaudeQuota(quota float64) string {
	return fmt.Sprintf("%d%%", int(math.Ceil(quota)))
}

const codexQuotaRefreshInterval = time.Minute

type codexQuotaMsg struct {
	response *proxy.CodexQuotasResponse
}

func (m model) fetchCodexQuotas() tea.Cmd {
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		return codexQuotaMsg{response: m.loader.fetchCodexQuotas(ctx)}
	})
}

func (m model) waitForCodexQuotas() tea.Cmd {
	if m.lifecycle != nil && !m.lifecycle.acceptsWork() {
		return nil
	}
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		timer := time.NewTimer(codexQuotaRefreshInterval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		return codexQuotaMsg{response: m.loader.fetchCodexQuotas(ctx)}
	})
}

func renderCodexQuotaStatus(snapshot *proxy.CodexQuotaSnapshot, pollStale bool) string {
	status, used, ok := codexQuotaStatusValue(snapshot, pollStale)
	if !ok {
		return ""
	}
	style := stylePrimary
	if used >= 95 {
		style = style.Foreground(danger)
	} else if used > 80 {
		style = style.Foreground(working)
	}
	return style.Render(status)
}

func codexQuotaStatusValue(snapshot *proxy.CodexQuotaSnapshot, pollStale bool) (string, int, bool) {
	if snapshot == nil || snapshot.ObservedAt == nil {
		return "", 0, false
	}
	var selected *proxy.CodexQuotaWindow
	for _, window := range []*proxy.CodexQuotaWindow{snapshot.Primary, snapshot.Secondary} {
		if window == nil || window.UsedPercent == nil || window.WindowMinutes == nil {
			continue
		}
		if selected == nil || *window.WindowMinutes > *selected.WindowMinutes {
			selected = window
		}
	}
	if selected == nil {
		return "", 0, false
	}
	used := *selected.UsedPercent
	status := fmt.Sprintf("%d%%", used)
	if snapshot.LastError != nil || pollStale {
		status += " (stale)"
	}
	return status, used, true
}

func (m model) selectedCodexQuota() *proxy.CodexQuotaSnapshot {
	snapshot, ok := m.codexQuotas[m.codexSelectedAccount]
	if !ok {
		return nil
	}
	return &snapshot
}

func (m model) codexQuotaLines() []string {
	now := time.Now()
	showSecondary := codexQuotasHaveSecondary(m.codexQuotas)
	lines := []string{
		styleMuted.Render("  " + strings.Repeat("─", usageColWidth*4)),
		usageRow(styleMuted, "codex", "quota window"),
	}
	if m.codexQuotas == nil {
		return append(lines, codexQuotaRow("—", "—", "", false, showSecondary))
	}
	names := make([]string, 0, len(m.codexQuotas))
	for name := range m.codexQuotas {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		snapshot := m.codexQuotas[name]
		stale := m.codexQuotasStale || snapshot.LastError != nil || snapshot.ObservedAt == nil
		primary, secondary := "—", "—"
		if snapshot.ObservedAt != nil {
			primary = formatCodexQuotaWindow(snapshot.Primary, stale, now)
			secondary = formatCodexQuotaWindow(snapshot.Secondary, stale, now)
		}
		lines = append(lines, codexQuotaRow(name, primary, secondary, name == m.codexSelectedAccount, showSecondary))
	}
	if len(names) == 0 {
		lines = append(lines, codexQuotaRow("—", "—", "", false, showSecondary))
	}
	if m.codexQuotasStale || codexQuotasContainStale(m.codexQuotas) {
		lines = append(lines, styleMuted.Render("  * stale quota observation"))
	}
	return lines
}

func codexQuotaRow(name, primary, secondary string, selected, showSecondary bool) string {
	nameStyle := stylePrimary
	if selected {
		nameStyle = stylePrimaryBold
	}
	row := "  " + nameStyle.Render(usageCell(name)) + stylePrimary.Render(primary)
	if showSecondary {
		row += "\n  " + usageCell("") + stylePrimary.Render(secondary)
	}
	return row
}

func codexQuotasHaveSecondary(snapshots map[string]proxy.CodexQuotaSnapshot) bool {
	for _, snapshot := range snapshots {
		if snapshot.ObservedAt != nil && codexQuotaWindowDisplayable(snapshot.Secondary) {
			return true
		}
	}
	return false
}

func codexQuotasContainStale(snapshots map[string]proxy.CodexQuotaSnapshot) bool {
	for _, snapshot := range snapshots {
		if snapshot.LastError != nil || snapshot.ObservedAt == nil {
			return true
		}
	}
	return false
}

func formatCodexQuotaWindow(window *proxy.CodexQuotaWindow, stale bool, now time.Time) string {
	if !codexQuotaWindowDisplayable(window) {
		return "—"
	}
	value := fmt.Sprintf("%d%%", *window.UsedPercent)
	if stale {
		value += "*"
	}
	reset := "—"
	if window.ResetsAt != nil {
		minutes := max(time.Unix(*window.ResetsAt, 0).Sub(now), 0) / time.Minute
		reset = fmt.Sprintf("in %dd %dh %dm", minutes/(24*60), minutes/60%24, minutes%60)
	}
	return fmt.Sprintf("%-5s resets %s", value, reset)
}

func codexQuotaWindowDisplayable(window *proxy.CodexQuotaWindow) bool {
	return window != nil && window.UsedPercent != nil && window.WindowMinutes != nil
}

func (d diskLoader) fetchCodexQuotas(ctx context.Context) *proxy.CodexQuotasResponse {
	ctx, cancel := context.WithTimeout(ctx, accountingRequestTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(ctx, http.MethodGet, d.quotaURL, nil)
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
	var response proxy.CodexQuotasResponse
	if err := json.UnmarshalRead(resp.Body, &response); err != nil {
		return nil
	}
	return &response
}

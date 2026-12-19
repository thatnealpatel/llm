package proxy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"time"

	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/yetwork"
)

const (
	CodexQuotasPath          = "/codex/quotas"
	codexQuotaUpstream       = "https://chatgpt.com/backend-api/wham/usage"
	codexQuotaInterval       = time.Minute
	codexQuotaRefreshTimeout = 20 * time.Second
	codexQuotaMaxBodyLen     = 1 << 20
)

var errCodexQuotaRefresh = errors.New("codex quota refresh failed")

// CodexQuotaWindow is one server-reported
// rolling quota window.
type CodexQuotaWindow struct {
	UsedPercent   *int   `json:"used_percent"`
	WindowMinutes *int64 `json:"window_minutes"`
	ResetsAt      *int64 `json:"resets_at"`
}

// CodexQuotaSnapshot is the memory-only
// quota view exposed to clients.
type CodexQuotaSnapshot struct {
	ObservedAt *time.Time        `json:"observed_at"`
	LastError  *string           `json:"last_error"`
	Primary    *CodexQuotaWindow `json:"primary"`
	Secondary  *CodexQuotaWindow `json:"secondary"`
}

// CodexQuotasResponse contains all
// account snapshots and the account
// selected from the verified peer
// identity.
type CodexQuotasResponse struct {
	SelectedAccount string                        `json:"selected_account"`
	Accounts        map[string]CodexQuotaSnapshot `json:"accounts"`
}

// pollCodexQuotas refreshes every account's quota
// into [proxy.codexQuotas] immediately and then every
// [codexQuotaInterval] until ctx is done. Accounts
// registered meanwhile are polled on the next tick.
func (p *proxy) pollCodexQuotas(ctx context.Context) {
	ticker := time.NewTicker(codexQuotaInterval)
	defer ticker.Stop()
	for {
		p.codexMu.Lock()
		accounts := maps.Clone(p.codexAccounts)
		p.codexMu.Unlock()
		for name, auth := range accounts {
			p.refreshCodexQuota(ctx, name, auth)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *proxy) refreshCodexQuota(ctx context.Context, name string, auth *codex.Auth) {
	fetchCtx, cancel := context.WithTimeout(ctx, codexQuotaRefreshTimeout)
	defer cancel()
	primary, secondary, err := fetchCodexQuota(fetchCtx, auth, p.client)
	observed := time.Now().UTC()
	p.codexMu.Lock()
	previous := p.codexQuotas[name]
	if p.codexQuotas == nil {
		p.codexQuotas = make(map[string]CodexQuotaSnapshot)
	}
	if err != nil {
		message := err.Error()
		previous.LastError = &message
		p.codexQuotas[name] = previous
		p.codexMu.Unlock()
		return
	}
	p.codexQuotas[name] = CodexQuotaSnapshot{
		ObservedAt: &observed,
		Primary:    primary,
		Secondary:  secondary,
	}
	p.codexMu.Unlock()

	if p.telegramToken == "" || p.telegramChatID == 0 {
		return
	}
	var windows string
	primaryReset := quotaReset(previous.Primary, primary)
	secondaryReset := quotaReset(previous.Secondary, secondary)
	switch {
	case primaryReset && secondaryReset:
		windows = "both quotas"
	case primaryReset:
		windows = "primary quota"
	case secondaryReset:
		windows = "secondary quota"
	default:
		return
	}
	if !p.sendTelegram(ctx, "Codex "+name+": "+windows+" reset to 0%.") {
		p.logger.Warn("Codex quota reset notification failed", "account", name)
	}
}

// quotaReset reports a transition from positive
// usage to zero.
func quotaReset(before, after *CodexQuotaWindow) bool {
	return before != nil && before.UsedPercent != nil && *before.UsedPercent > 0 &&
		after != nil && after.UsedPercent != nil && *after.UsedPercent == 0
}

func fetchCodexQuota(ctx context.Context, auth *codex.Auth, client *http.Client) (*CodexQuotaWindow, *CodexQuotaWindow, error) {
	token, err := auth.AccessToken(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: authenticate", errCodexQuotaRefresh)
	}
	req, err := yetwork.NewRequest(ctx, http.MethodGet, codexQuotaUpstream, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: build request: %w", errCodexQuotaRefresh, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if accountID := auth.AccountID(); accountID != "" {
		req.Header.Set("ChatGPT-Account-ID", accountID)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "yah")

	// Use the transport directly so credentialed
	// quota requests never follow redirects.
	resp, err := client.Transport.RoundTrip(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: transport", errCodexQuotaRefresh)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("%w: HTTP status %d", errCodexQuotaRefresh, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, codexQuotaMaxBodyLen+1))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: read response: %w", errCodexQuotaRefresh, err)
	}
	if len(body) > codexQuotaMaxBodyLen {
		return nil, nil, fmt.Errorf("%w: response too large", errCodexQuotaRefresh)
	}
	var wire codexQuotaWire
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, nil, fmt.Errorf("%w: decode response: %w", errCodexQuotaRefresh, err)
	}
	if wire.RateLimit == nil {
		return nil, nil, nil
	}
	return normalizeCodexQuotaWindow(wire.RateLimit.Primary), normalizeCodexQuotaWindow(wire.RateLimit.Secondary), nil
}

type codexQuotaWire struct {
	RateLimit *struct {
		Primary   *codexQuotaWireWindow `json:"primary_window"`
		Secondary *codexQuotaWireWindow `json:"secondary_window"`
	} `json:"rate_limit"`
}

type codexQuotaWireWindow struct {
	UsedPercent        *int   `json:"used_percent"`
	LimitWindowSeconds *int64 `json:"limit_window_seconds"`
	ResetAt            *int64 `json:"reset_at"`
}

func normalizeCodexQuotaWindow(window *codexQuotaWireWindow) *CodexQuotaWindow {
	if window == nil {
		return nil
	}
	var minutes *int64
	if window.LimitWindowSeconds != nil && *window.LimitWindowSeconds > 0 {
		value := 1 + (*window.LimitWindowSeconds-1)/60
		minutes = &value
	}
	return &CodexQuotaWindow{
		UsedPercent:   window.UsedPercent,
		WindowMinutes: minutes,
		ResetsAt:      window.ResetAt,
	}
}

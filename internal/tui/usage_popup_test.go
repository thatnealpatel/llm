package tui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"patel.codes/llm/internal/proxy"
	"patel.codes/llm/internal/supermarket"
)

func usageInt64(value int64) *int64 { return &value }

func newUsageModel(t *testing.T, usage *supermarket.UsageResponse) model {
	t.Helper()
	ta := textarea.New()
	ta.SetWidth(80)
	ta.Focus()
	m := model{
		input:      ta,
		historyIdx: -1,
		scrollback: &[]string{},
		registry:   newRegistry(),
		panelFocus: -1,
		width:      80,
		session:    "test-session",
	}
	if usage != nil {
		sessionUsage := usage.Session
		lifetimeUsage := usage.Lifetime
		m.sessionUsage = &sessionUsage
		m.lifetimeUsage = &lifetimeUsage
	}
	return m
}

func TestFetchUsageUsesSupermarketEndpoint(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			u := *r.URL
			u.Path = "/usage"
			http.Redirect(w, r, u.String(), http.StatusFound)
			return
		}
		if got, want := r.Method, http.MethodGet; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.URL.Path, "/usage"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		if got, want := r.URL.Query().Get("session"), "session with space"; got != want {
			t.Errorf("session = %q, want %q", got, want)
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"session":{"input_tokens":9007199254740993,"output_tokens":0},"lifetime":{},"lifetime_start_millis":1}`)); err != nil {
			t.Errorf("write usage response: %v", err)
		}
	}))
	loader := newDiskLoader(accountingTestClient(srv), "", "https://accounting.test/redirect")
	usage := loader.fetchUsage(t.Context(), "session with space")
	if usage == nil || usage.Session.InputTokens == nil {
		t.Fatalf("usage = %+v, want session input", usage)
	}
	if got, want := *usage.Session.InputTokens, int64(9007199254740993); got != want {
		t.Errorf("input tokens = %d, want %d", got, want)
	}
	if usage.Session.OutputTokens == nil {
		t.Errorf("output tokens = nil, want reported zero")
	} else if got := *usage.Session.OutputTokens; got != 0 {
		t.Errorf("output tokens = %d, want 0", got)
	}
	if got := usage.Session.CachedInputTokens; got != nil {
		t.Errorf("cached input tokens = %v, want unreported", *got)
	}
}

func TestUsageViewSessionLifetimeMissingAndPartial(t *testing.T) {
	usage := &supermarket.UsageResponse{
		Session: supermarket.UsageTotals{
			InputTokens:       usageInt64(1_200_000),
			CachedInputTokens: usageInt64(800_000),
			OutputTokens:      usageInt64(24_000),
		},
		Lifetime: supermarket.UsageTotals{
			InputTokens:  usageInt64(2_500_000),
			OutputTokens: usageInt64(50_000),
			Partial:      []string{"input_tokens"},
		},
	}
	m := newUsageModel(t, usage)
	view := ansi.Strip(m.usageView())
	for _, want := range []string{
		"tokens        input         cached        output",
		"session       1.2m          800k          24k",
		"lifetime      2.5m*         —             50k",
		"* partial provider reporting",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("usageView() = %q, want substring %q", view, want)
		}
	}
}

func TestUsageStatusUsesSharedSessionSnapshot(t *testing.T) {
	m := newUsageModel(t, &supermarket.UsageResponse{Session: supermarket.UsageTotals{
		InputTokens:       usageInt64(1_200_000),
		CachedInputTokens: usageInt64(800_000),
		OutputTokens:      usageInt64(24_000),
	}})
	if got, want := ansi.Strip(m.usageStatus()), "in 1.2m / cache 800k / out 24k"; got != want {
		t.Errorf("usageStatus() = %q, want %q", got, want)
	}
	m.usageStale = true
	if got, want := ansi.Strip(m.usageStatus()), "in 1.2m / cache 800k / out 24k stale"; got != want {
		t.Errorf("stale usageStatus() = %q, want %q", got, want)
	}
}

func TestUsagePollRetainsLastGoodAsStale(t *testing.T) {
	good := &supermarket.UsageResponse{
		Session:  supermarket.UsageTotals{InputTokens: usageInt64(10)},
		Lifetime: supermarket.UsageTotals{OutputTokens: usageInt64(20)},
	}
	m := newUsageModel(t, nil)
	m.lifecycle = newTestSessionLifecycle(t)
	m, _ = updateModel(m, usageMsg{snapshot: good})
	m, cmd := updateModel(m, usageMsg{})
	if got := m.usageSession(); got == nil || got.InputTokens == nil || *got.InputTokens != 10 {
		t.Errorf("session usage = %+v, want retained input 10", got)
	}
	if got := m.usageLifetime(); got == nil || got.OutputTokens == nil || *got.OutputTokens != 20 {
		t.Errorf("lifetime usage = %+v, want retained output 20", got)
	}
	if !m.usageStale {
		t.Errorf("usage stale = false, want true")
	}
	if cmd == nil {
		t.Errorf("next poll command = nil, want scheduled poll")
	}
}

func TestUsageSlashCommandUsesPolledSnapshot(t *testing.T) {
	usage := &supermarket.UsageResponse{Session: supermarket.UsageTotals{InputTokens: usageInt64(10)}}
	m := newUsageModel(t, usage)
	m.loader = newDiskLoader(httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected usage request: %s", r.URL)
	})).Client(), "", "https://accounting.test/usage")
	m.input.SetValue("/usage")
	next, _ := m.submit()
	m = next.(model)
	if m.overlay != overlayUsage {
		t.Fatalf("overlay = %v, want %v", m.overlay, overlayUsage)
	}
	if !strings.Contains(ansi.Strip(m.usageView()), "session       10") {
		t.Errorf("usageView() = %q, want cached session value", ansi.Strip(m.usageView()))
	}
}

func TestUsageEscClosesAndSwallows(t *testing.T) {
	m := newUsageModel(t, nil)
	m.enterUsage()
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'z'}})
	if m.overlay != overlayUsage {
		t.Fatalf("overlay = %v, want %v", m.overlay, overlayUsage)
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("input = %q, want empty", got)
	}
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.overlay == overlayUsage {
		t.Errorf("overlay = %v, want closed", m.overlay)
	}
}

func TestUsageUnavailableRendersUnknown(t *testing.T) {
	view := ansi.Strip(newUsageModel(t, nil).usageView())
	for _, want := range []string{"session       —             —             —", "lifetime      —             —             —"} {
		if !strings.Contains(view, want) {
			t.Errorf("usageView() = %q, want substring %q", view, want)
		}
	}
	if strings.Contains(view, " 0") {
		t.Errorf("usageView() = %q, want no manufactured zero", view)
	}
}

type accountingPollHandler struct {
	t          *testing.T
	usage      *supermarket.UsageResponse
	quotas     *proxy.CodexQuotasResponse
	usageCalls atomic.Int32
	quotaCalls atomic.Int32
}

func (l *accountingPollHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/usage":
		l.usageCalls.Add(1)
		if err := json.MarshalWrite(w, l.usage); err != nil {
			l.t.Errorf("encode usage: %v", err)
		}
	case proxy.CodexQuotasPath:
		l.quotaCalls.Add(1)
		if err := json.MarshalWrite(w, l.quotas); err != nil {
			l.t.Errorf("encode quotas: %v", err)
		}
	default:
		http.NotFound(w, r)
	}
}
func TestAccountingPollsStartFromInitCommands(t *testing.T) {
	usage := &supermarket.UsageResponse{Session: supermarket.UsageTotals{InputTokens: usageInt64(10)}}
	loader := &accountingPollHandler{t: t, usage: usage, quotas: &proxy.CodexQuotasResponse{
		SelectedAccount: "primary",
		Accounts:        map[string]proxy.CodexQuotaSnapshot{"primary": {}},
	}}
	m := newTestModel(t)
	m.session = "startup-session"
	m.loader = newDiskLoader(httptest.NewTestServer(t, loader).Client(), "https://accounting.test/codex/quotas", "https://accounting.test/usage")

	cmd := m.Init()
	if got := loader.usageCalls.Load(); got != 0 {
		t.Errorf("usage calls before command execution = %d, want 0", got)
	}
	if got := loader.quotaCalls.Load(); got != 0 {
		t.Errorf("quota calls before command execution = %d, want 0", got)
	}
	msgs := collectMsgs(t, cmd)
	var usageMessages, quotaMessages int
	for _, msg := range msgs {
		switch msg.(type) {
		case usageMsg:
			usageMessages++
		case codexQuotaMsg:
			quotaMessages++
		}
	}
	if got, want := loader.usageCalls.Load(), int32(1); got != want {
		t.Errorf("startup usage calls = %d, want %d", got, want)
	}
	if got, want := loader.quotaCalls.Load(), int32(1); got != want {
		t.Errorf("startup quota calls = %d, want %d", got, want)
	}
	if got, want := usageMessages, 1; got != want {
		t.Errorf("startup usage messages = %d, want %d", got, want)
	}
	if got, want := quotaMessages, 1; got != want {
		t.Errorf("startup quota messages = %d, want %d", got, want)
	}
}

func TestAccountingSchedulesRefreshAfterCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		loader := &accountingPollHandler{t: t,
			usage: &supermarket.UsageResponse{},
			quotas: &proxy.CodexQuotasResponse{
				SelectedAccount: "primary",
				Accounts:        map[string]proxy.CodexQuotaSnapshot{"primary": {}},
			},
		}
		m := newTestModel(t)
		m.loader = newDiskLoader(httptest.NewTestServer(t, loader).Client(), "https://accounting.test/codex/quotas", "https://accounting.test/usage")

		started := time.Now()
		_, usageCmd := updateModel(m, usageMsg{snapshot: loader.usage})
		usageRefresh := usageCmd()
		if _, ok := usageRefresh.(usageMsg); !ok {
			t.Errorf("usage refresh message type = %T, want usageMsg", usageRefresh)
		}
		if got, want := time.Since(started), usageRefreshInterval; got != want {
			t.Errorf("usage refresh delay = %v, want %v", got, want)
		}

		started = time.Now()
		_, quotaCmd := updateModel(m, codexQuotaMsg{response: loader.quotas})
		quotaRefresh := quotaCmd()
		if _, ok := quotaRefresh.(codexQuotaMsg); !ok {
			t.Errorf("quota refresh message type = %T, want codexQuotaMsg", quotaRefresh)
		}
		if got, want := time.Since(started), codexQuotaRefreshInterval; got != want {
			t.Errorf("quota refresh delay = %v, want %v", got, want)
		}
		close(m.lifecycle.done)
	})
}

func TestSessionFinishLeavesBoundedAccountingRequestsAndStopsPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSession(t)
		m := newModel(nil, nil, "session", "", Params{})
		startedRequests := make(chan context.Context, 2)
		exited := make(chan struct{}, 2)
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startedRequests <- r.Context()
			<-r.Context().Done()
			exited <- struct{}{}
		}))
		m.loader = newDiskLoader(server.Client(), "https://accounting.test/codex/quotas", "https://accounting.test/usage")
		m.lifecycle = &s.lifecycle

		results := make(chan tea.Msg, 2)
		go func() { results <- m.fetchUsage()() }()
		go func() { results <- m.fetchCodexQuotas()() }()
		requestContexts := []context.Context{<-startedRequests, <-startedRequests}

		started := time.Now()
		s.lifecycle.closeAdmission()
		<-s.lifecycle.done
		synctest.Wait()
		for i, requestContext := range requestContexts {
			if got, want := context.Cause(requestContext), context.Canceled; !errors.Is(got, want) {
				t.Errorf("request %d cause = %v, want %v", i, got, want)
			}
			select {
			case <-exited:
			default:
				t.Errorf("request %d had not exited before finish returned", i)
			}
		}

		for range 2 {
			msg := <-results
			_, cmd := updateModel(m, msg)
			if cmd != nil {
				t.Errorf("poll command after finish = %T, want nil", cmd)
			}
		}
		if got, want := time.Since(started), time.Duration(0); got != want {
			t.Errorf("fetch duration after finish = %v, want %v", got, want)
		}
		if got := m.fetchUsage()(); got != nil {
			t.Errorf("usage poll started after finish = %T, want nil", got)
		}
		if got := m.fetchCodexQuotas()(); got != nil {
			t.Errorf("quota poll started after finish = %T, want nil", got)
		}
	})
}

func TestUsageStatusPartialAndUnavailable(t *testing.T) {
	m := newUsageModel(t, &supermarket.UsageResponse{Session: supermarket.UsageTotals{
		InputTokens: usageInt64(120_000), OutputTokens: usageInt64(8_000), Partial: []string{"input_tokens", "cached_input_tokens"},
	}})
	m.usageStale = true
	if got, want := ansi.Strip(m.usageStatus()), "in 120k* / cache — / out 8k stale"; got != want {
		t.Errorf("usage status = %q, want %q", got, want)
	}
}

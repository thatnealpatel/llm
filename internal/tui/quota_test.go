package tui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"patel.codes/llm/internal/proxy"
)

func quotaInt(value int) *int              { return &value }
func quotaInt64(value int64) *int64        { return &value }
func quotaString(value string) *string     { return &value }
func quotaTime(value time.Time) *time.Time { return &value }

func TestCodexQuotaStatusSelectsLargestWindow(t *testing.T) {
	observed := time.Unix(1_700_000_000, 0).UTC()
	tests := []struct {
		name      string
		snapshot  *proxy.CodexQuotaSnapshot
		pollStale bool
		want      string
	}{
		{
			name: "SecondaryLargest",
			snapshot: &proxy.CodexQuotaSnapshot{
				ObservedAt: quotaTime(observed),
				Primary:    &proxy.CodexQuotaWindow{UsedPercent: quotaInt(99), WindowMinutes: quotaInt64(60)},
				Secondary:  &proxy.CodexQuotaWindow{UsedPercent: quotaInt(87), WindowMinutes: quotaInt64(10_080)},
			},
			want: "87%",
		},
		{
			name: "PrimaryLargest",
			snapshot: &proxy.CodexQuotaSnapshot{
				ObservedAt: quotaTime(observed),
				Primary:    &proxy.CodexQuotaWindow{UsedPercent: quotaInt(25), WindowMinutes: quotaInt64(1440)},
				Secondary:  &proxy.CodexQuotaWindow{UsedPercent: quotaInt(80), WindowMinutes: quotaInt64(60)},
			},
			want: "25%",
		},
		{
			name: "BackendStale",
			snapshot: &proxy.CodexQuotaSnapshot{
				ObservedAt: quotaTime(observed),
				LastError:  quotaString("refresh failed"),
				Primary:    &proxy.CodexQuotaWindow{UsedPercent: quotaInt(87), WindowMinutes: quotaInt64(60)},
			},
			want: "87% (stale)",
		},
		{
			name: "PollStale",
			snapshot: &proxy.CodexQuotaSnapshot{
				ObservedAt: quotaTime(observed),
				Primary:    &proxy.CodexQuotaWindow{UsedPercent: quotaInt(87), WindowMinutes: quotaInt64(60)},
			},
			pollStale: true,
			want:      "87% (stale)",
		},
		{name: "Unobserved", snapshot: &proxy.CodexQuotaSnapshot{Primary: &proxy.CodexQuotaWindow{UsedPercent: quotaInt(87), WindowMinutes: quotaInt64(60)}}},
		{name: "Unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, _, _ := codexQuotaStatusValue(tt.snapshot, tt.pollStale); got != tt.want {
				t.Errorf("codexQuotaStatusValue() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCodexQuotaStatusColor(t *testing.T) {
	observed := time.Unix(1_700_000_000, 0).UTC()
	tests := []struct {
		name string
		used *int
		want string
	}{
		{
			name: "At80",
			used: quotaInt(80),
			want: stylePrimary.Render("80%"),
		},
		{
			name: "Above80",
			used: quotaInt(81),
			want: stylePrimary.Foreground(working).Render("81%"),
		},
		{
			name: "At95",
			used: quotaInt(95),
			want: stylePrimary.Foreground(danger).Render("95%"),
		},
		{name: "Unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snapshot := &proxy.CodexQuotaSnapshot{ObservedAt: &observed, Primary: &proxy.CodexQuotaWindow{UsedPercent: tt.used, WindowMinutes: quotaInt64(60)}}
			if got := renderCodexQuotaStatus(snapshot, false); got != tt.want {
				t.Errorf("renderCodexQuotaStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUsageOverlayRendersAllCodexAccounts(t *testing.T) {
	profile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(profile) })
	observed := time.Unix(1_700_000_000, 0).UTC()
	m := newUsageModel(t, nil)
	m.codexSelectedAccount = "alpha"
	m.codexQuotas = map[string]proxy.CodexQuotaSnapshot{
		"zed": {
			ObservedAt: &observed,
			Primary:    &proxy.CodexQuotaWindow{UsedPercent: quotaInt(20), WindowMinutes: quotaInt64(300)},
			Secondary:  &proxy.CodexQuotaWindow{UsedPercent: quotaInt(40), WindowMinutes: quotaInt64(10_080)},
		},
		"alpha": {
			ObservedAt: &observed,
			LastError:  quotaString("old observation"),
			Primary:    &proxy.CodexQuotaWindow{UsedPercent: quotaInt(10), WindowMinutes: quotaInt64(60)},
		},
		"unobserved": {Primary: &proxy.CodexQuotaWindow{UsedPercent: quotaInt(99), WindowMinutes: quotaInt64(60)}},
	}
	styled := m.usageView()
	view := ansi.Strip(styled)
	for _, want := range []string{"alpha", "10%*", "zed", "20%", "40%", "unobserved", "* stale quota observation"} {
		if !strings.Contains(view, want) {
			t.Errorf("usageView() = %q, want substring %q", view, want)
		}
	}
	boldName := lipgloss.NewStyle().Foreground(fgPrimary).Bold(true).Render(usageCell("alpha"))
	if !strings.Contains(styled, boldName) {
		t.Errorf("usageView() = %q, want bold selected account name", styled)
	}
	boldUnselected := lipgloss.NewStyle().Foreground(fgPrimary).Bold(true).Render(usageCell("zed"))
	if strings.Contains(styled, boldUnselected) {
		t.Errorf("usageView() = %q, want unselected account name not bold", styled)
	}
	selectedRow := ""
	for _, line := range strings.Split(styled, "\n") {
		if strings.HasPrefix(ansi.Strip(line), "  alpha") {
			selectedRow = line
			break
		}
	}
	wantSelectedRow := "  " + boldName + stylePrimary.Render("10%*  resets —")
	if got, want := selectedRow, wantSelectedRow; got != want {
		t.Errorf("selected account row = %q, want %q", got, want)
	}
	if strings.Contains(view, "(selected)") {
		t.Errorf("usageView() = %q, want no (selected) marker", view)
	}
	if strings.Index(view, "alpha") > strings.Index(view, "zed") {
		t.Errorf("account order in usageView() = %q, want alphabetical", view)
	}
	unobservedIndex := strings.Index(view, "unobserved")
	if unobservedIndex < 0 {
		t.Fatalf("usageView() = %q, want unobserved account", view)
	}
	unobserved := view[unobservedIndex:]
	if strings.Contains(strings.SplitN(unobserved, "\n", 2)[0], "99%") {
		t.Errorf("unobserved account row = %q, want unknown quota", strings.SplitN(unobserved, "\n", 2)[0])
	}
}

func TestCodexQuotaBlockStacksWindows(t *testing.T) {
	observed := time.Unix(1_700_000_000, 0).UTC()
	primaryReset := observed.Add(-time.Hour)
	secondaryReset := observed.Add(-2 * time.Hour)
	m := newUsageModel(t, nil)
	m.codexSelectedAccount = "alpha"
	m.codexQuotas = map[string]proxy.CodexQuotaSnapshot{
		"alpha": {
			ObservedAt: &observed,
			Primary: &proxy.CodexQuotaWindow{
				UsedPercent:   quotaInt(10),
				WindowMinutes: quotaInt64(60),
				ResetsAt:      quotaInt64(primaryReset.Unix()),
			},
			Secondary: &proxy.CodexQuotaWindow{
				UsedPercent:   quotaInt(40),
				WindowMinutes: quotaInt64(10_080),
				ResetsAt:      quotaInt64(secondaryReset.Unix()),
			},
		},
	}
	view := ansi.Strip(m.usageView())
	want := "  alpha         10%   resets in 0d 0h 0m" +
		"\n                40%   resets in 0d 0h 0m"
	if !strings.Contains(view, want) {
		t.Errorf("usageView() = %q, want substring %q", view, want)
	}
	m.codexQuotasStale = true
	stale := ansi.Strip(m.usageView())
	for _, want := range []string{"10%*  resets in 0d 0h 0m", "40%*  resets in 0d 0h 0m", "* stale quota observation"} {
		if !strings.Contains(stale, want) {
			t.Errorf("stale usageView() = %q, want substring %q", stale, want)
		}
	}
}

func TestFormatCodexQuotaWindow(t *testing.T) {
	now := time.Date(2026, time.November, 8, 10, 36, 0, 0, time.UTC)
	reset := time.Date(2026, time.November, 13, 14, 30, 0, 0, time.UTC)
	tests := []struct {
		name   string
		window *proxy.CodexQuotaWindow
		stale  bool
		want   string
	}{
		{name: "MissingWindow", want: "—"},
		{
			name:   "PartialWindow",
			window: &proxy.CodexQuotaWindow{ResetsAt: quotaInt64(reset.Unix())},
			want:   "—",
		},
		{
			name:   "MissingReset",
			window: &proxy.CodexQuotaWindow{UsedPercent: quotaInt(0), WindowMinutes: quotaInt64(300)},
			want:   "0%    resets —",
		},
		{
			name: "KnownReset",
			window: &proxy.CodexQuotaWindow{
				UsedPercent:   quotaInt(75),
				WindowMinutes: quotaInt64(10_080),
				ResetsAt:      quotaInt64(reset.Unix()),
			},
			want: "75%   resets in 5d 3h 54m",
		},
		{
			name:   "StaleMissingReset",
			window: &proxy.CodexQuotaWindow{UsedPercent: quotaInt(75), WindowMinutes: quotaInt64(300)},
			stale:  true,
			want:   "75%*  resets —",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatCodexQuotaWindow(tt.window, tt.stale, now); got != tt.want {
				t.Errorf("formatCodexQuotaWindow() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatCodexQuotaWindowDuration(t *testing.T) {
	reset := time.Date(2026, time.November, 13, 14, 30, 0, 0, time.UTC)
	window := &proxy.CodexQuotaWindow{
		UsedPercent:   quotaInt(75),
		WindowMinutes: quotaInt64(10_080),
		ResetsAt:      quotaInt64(reset.Unix()),
	}
	for _, tt := range []struct {
		name      string
		remaining time.Duration
		want      string
	}{
		{
			name:      "MultiDay",
			remaining: 5*24*time.Hour + 3*time.Hour + 54*time.Minute + 59*time.Second,
			want:      "75%   resets in 5d 3h 54m",
		},
		{
			name:      "ExactDay",
			remaining: 24 * time.Hour,
			want:      "75%   resets in 1d 0h 0m",
		},
		{
			name:      "BelowDay",
			remaining: 24*time.Hour - time.Nanosecond,
			want:      "75%   resets in 0d 23h 59m",
		},
		{
			name:      "ZeroDay",
			remaining: 3*time.Hour + 54*time.Minute,
			want:      "75%   resets in 0d 3h 54m",
		},
		{
			name:      "ExactHour",
			remaining: time.Hour,
			want:      "75%   resets in 0d 1h 0m",
		},
		{
			name:      "BelowHour",
			remaining: time.Hour - time.Nanosecond,
			want:      "75%   resets in 0d 0h 59m",
		},
		{
			name:      "ExactMinute",
			remaining: time.Minute,
			want:      "75%   resets in 0d 0h 1m",
		},
		{
			name:      "SubMinute",
			remaining: time.Minute - time.Nanosecond,
			want:      "75%   resets in 0d 0h 0m",
		},
		{
			name:      "Expired",
			remaining: -25 * time.Hour,
			want:      "75%   resets in 0d 0h 0m",
		},
		{
			name:      "JustExpired",
			remaining: -time.Nanosecond,
			want:      "75%   resets in 0d 0h 0m",
		},
		{name: "ExactReset", want: "75%   resets in 0d 0h 0m"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatCodexQuotaWindow(window, false, reset.Add(-tt.remaining)); got != tt.want {
				t.Errorf("formatCodexQuotaWindow() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCodexQuotaRowPadding(t *testing.T) {
	now := time.Date(2026, time.November, 11, 15, 6, 0, 0, time.UTC)
	reset := time.Date(2026, time.November, 16, 19, 0, 0, 0, time.UTC).Unix()
	for _, tt := range []struct {
		name  string
		used  int
		stale bool
		want  string
	}{
		{
			name: "One",
			used: 1,
			want: "  One           1%    resets in 5d 3h 54m",
		},
		{
			name: "ThirtyOne",
			used: 31,
			want: "  ThirtyOne     31%   resets in 5d 3h 54m",
		},
		{
			name: "Hundred",
			used: 100,
			want: "  Hundred       100%  resets in 5d 3h 54m",
		},
		{
			name:  "OneStale",
			used:  1,
			stale: true,
			want:  "  OneStale      1%*   resets in 5d 3h 54m",
		},
		{
			name:  "ThirtyOneStale",
			used:  31,
			stale: true,
			want:  "  ThirtyOneStale31%*  resets in 5d 3h 54m",
		},
		{
			name:  "HundredStale",
			used:  100,
			stale: true,
			want:  "  HundredStale  100%* resets in 5d 3h 54m",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			window := &proxy.CodexQuotaWindow{
				UsedPercent:   quotaInt(tt.used),
				WindowMinutes: quotaInt64(10_080),
				ResetsAt:      &reset,
			}
			value := formatCodexQuotaWindow(window, tt.stale, now)
			if got := ansi.Strip(codexQuotaRow(tt.name, value, "", false, false)); got != tt.want {
				t.Errorf("quota row = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCodexQuotaSecondaryColumnVisibility(t *testing.T) {
	observed := time.Unix(1_700_000_000, 0).UTC()
	complete := func(used int) *proxy.CodexQuotaWindow {
		return &proxy.CodexQuotaWindow{UsedPercent: quotaInt(used), WindowMinutes: quotaInt64(10_080)}
	}
	partial := &proxy.CodexQuotaWindow{UsedPercent: quotaInt(30)}
	tests := []struct {
		name          string
		quotas        map[string]proxy.CodexQuotaSnapshot
		wantHeaders   int
		wantDashes    int
		wantSecondary []string
	}{
		{
			name:        "NilMap",
			wantHeaders: 1,
			wantDashes:  2,
		},
		{
			name:        "EmptyMap",
			quotas:      map[string]proxy.CodexQuotaSnapshot{},
			wantHeaders: 1,
			wantDashes:  2,
		},
		{
			name: "AllMissing",
			quotas: map[string]proxy.CodexQuotaSnapshot{
				"alpha": {ObservedAt: &observed, Primary: complete(10)},
				"zed":   {ObservedAt: &observed, Primary: complete(20)},
			},
			wantHeaders: 1,
			wantDashes:  0,
		},
		{
			name: "Mixed",
			quotas: map[string]proxy.CodexQuotaSnapshot{
				"alpha": {ObservedAt: &observed, Primary: complete(10)},
				"zed": {
					ObservedAt: &observed,
					Primary:    complete(20),
					Secondary:  complete(40),
				},
			},
			wantHeaders:   1,
			wantDashes:    1,
			wantSecondary: []string{"40%", "alpha         10%   resets —\n                —"},
		},
		{
			name: "AllPresent",
			quotas: map[string]proxy.CodexQuotaSnapshot{
				"alpha": {ObservedAt: &observed, Secondary: complete(40)},
				"zed":   {ObservedAt: &observed, Secondary: complete(50)},
			},
			wantHeaders:   1,
			wantDashes:    2,
			wantSecondary: []string{"40%", "50%"},
		},
		{
			name: "ZeroPercent",
			quotas: map[string]proxy.CodexQuotaSnapshot{
				"alpha": {ObservedAt: &observed, Secondary: complete(0)},
			},
			wantHeaders:   1,
			wantDashes:    1,
			wantSecondary: []string{"0%"},
		},
		{
			name: "StaleDisplayable",
			quotas: map[string]proxy.CodexQuotaSnapshot{
				"alpha": {
					ObservedAt: &observed,
					LastError:  quotaString("failed"),
					Secondary:  complete(40),
				},
			},
			wantHeaders:   1,
			wantDashes:    1,
			wantSecondary: []string{"40%*"},
		},
		{
			name: "UnavailableAndPartial",
			quotas: map[string]proxy.CodexQuotaSnapshot{
				"unavailable": {Secondary: complete(40)},
				"partial":     {ObservedAt: &observed, Secondary: partial},
			},
			wantHeaders: 1,
			wantDashes:  2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newUsageModel(t, nil)
			m.codexQuotas = tt.quotas
			view := ansi.Strip(strings.Join(m.codexQuotaLines(), "\n"))
			if got := strings.Count(strings.Split(view, "\n")[1], "quota window"); got != tt.wantHeaders {
				t.Errorf("quota window headers = %d, want %d; view %q", got, tt.wantHeaders, view)
			}
			if got := strings.Count(strings.ReplaceAll(view, "resets —", ""), "—"); got != tt.wantDashes {
				t.Errorf("unknown quota cells = %d, want %d; view %q", got, tt.wantDashes, view)
			}
			for _, want := range tt.wantSecondary {
				if !strings.Contains(view, want) {
					t.Errorf("quota block = %q, want substring %q", view, want)
				}
			}
		})
	}
}

func TestStatusBarUsesSelectedCodexAccount(t *testing.T) {
	observed := time.Unix(1_700_000_000, 0).UTC()
	m := accountingModel(t, nil)
	m.cwd = "/tmp/work"
	m.codexSelectedAccount = "other"
	m.codexQuotas = map[string]proxy.CodexQuotaSnapshot{
		"other":   {ObservedAt: &observed, Secondary: &proxy.CodexQuotaWindow{UsedPercent: quotaInt(99), WindowMinutes: quotaInt64(10_080)}},
		"primary": {ObservedAt: &observed, Secondary: &proxy.CodexQuotaWindow{UsedPercent: quotaInt(87), WindowMinutes: quotaInt64(10_080)}},
	}
	lines := strings.Split(ansi.Strip(m.statusBar()), "\n")
	if got, want := len(lines), 3; got != want {
		t.Fatalf("status rows = %d, want %d", got, want)
	}
	if !strings.Contains(lines[2], "99%") || strings.Contains(lines[2], "87%") {
		t.Errorf("status row = %q, want selected account quota only", lines[2])
	}
}

func TestFetchCodexQuotasUsesAllAccountEndpoint(t *testing.T) {
	observed := time.Unix(1_700_000_000, 0).UTC()
	var calls atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/codex/quotas", http.StatusFound)
			return
		}
		calls.Add(1)
		if got, want := r.Method, http.MethodGet; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.URL.Path, "/codex/quotas"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"selected_account":"research","accounts":{"primary":{"observed_at":"` + observed.Format(time.RFC3339) + `","secondary":{"used_percent":87,"window_minutes":10080}},"research":{}}}`)); err != nil {
			t.Errorf("write quota response: %v", err)
		}
	}))
	loader := newDiskLoader(accountingTestClient(srv), "https://quota.test/redirect", "")
	response := loader.fetchCodexQuotas(t.Context())
	if response == nil {
		t.Fatalf("response = nil, want quota response")
	}
	if got, want := response.SelectedAccount, "research"; got != want {
		t.Errorf("selected account = %q, want %q", got, want)
	}
	got := response.Accounts["primary"].Secondary
	if got == nil || got.UsedPercent == nil {
		t.Fatalf("primary secondary = %+v, want populated", got)
	}
	if want := 87; *got.UsedPercent != want {
		t.Errorf("primary secondary used percent = %d, want %d", *got.UsedPercent, want)
	}
	if got, want := calls.Load(), int32(1); got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
}

func TestAccountingRequestsRespectTimeout(t *testing.T) {
	testTimeout := func(t *testing.T, path, bodyPrefix string, newFetch func(*http.Client) func(context.Context) bool) {
		t.Helper()
		for _, tc := range []struct {
			name     string
			body     bool
			deadline time.Duration
			cancel   bool
		}{
			{name: "Headers"},
			{name: "Body", body: true},
			{
				name:     "CallerDeadline",
				body:     true,
				deadline: 100 * time.Millisecond,
			},
			{
				name:   "CallerCancellation",
				body:   true,
				cancel: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					started := make(chan struct{})
					exited := make(chan struct{})
					server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						defer close(exited)
						if got, want := r.URL.Path, path; got != want {
							t.Errorf("path = %q, want %q", got, want)
						}
						if path == "/usage" {
							if got, want := r.URL.Query().Get("session"), "session with space"; got != want {
								t.Errorf("session = %q, want %q", got, want)
							}
						}
						if tc.body {
							w.Header().Set("Content-Type", "application/json")
							if _, err := w.Write([]byte(bodyPrefix)); err != nil {
								t.Errorf("write body: %v", err)
							}
							if err := http.NewResponseController(w).Flush(); err != nil {
								t.Errorf("flush body: %v", err)
							}
						}
						close(started)
						<-r.Context().Done()
					}))
					client := accountingTestClient(server)
					fetch := newFetch(client)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					want := 2 * time.Second
					if tc.deadline != 0 {
						var stop context.CancelFunc
						ctx, stop = context.WithTimeout(ctx, tc.deadline)
						defer stop()
						want = tc.deadline
					}
					type result struct {
						populated bool
						duration  time.Duration
					}
					results := make(chan result, 1)
					go func() {
						start := time.Now()
						populated := fetch(ctx)
						results <- result{populated: populated, duration: time.Since(start)}
					}()
					<-started
					synctest.Wait()
					if tc.cancel {
						cancel()
						want = 0
						synctest.Wait()
					} else {
						time.Sleep(want + 100*time.Millisecond)
					}
					var got result
					select {
					case got = <-results:
					default:
						t.Errorf("fetch completed = false, want true after %v", want)
						cancel()
						got = <-results
					}
					if got.populated {
						t.Errorf("response populated = %v, want false", got.populated)
					}
					if got.duration != want {
						t.Errorf("fetch duration = %v, want %v", got.duration, want)
					}
					<-exited
				})
			})
		}
	}
	for _, tc := range []struct {
		name       string
		path       string
		bodyPrefix string
		newFetch   func(*http.Client) func(context.Context) bool
	}{
		{name: "CodexQuotas", path: "/codex/quotas", bodyPrefix: `{"selected_account":"research","accounts":`, newFetch: func(client *http.Client) func(context.Context) bool {
			loader := newDiskLoader(client, "https://accounting.test/codex/quotas", "")
			return func(ctx context.Context) bool { return loader.fetchCodexQuotas(ctx) != nil }
		}},
		{name: "Usage", path: "/usage", bodyPrefix: `{"session":`, newFetch: func(client *http.Client) func(context.Context) bool {
			loader := newDiskLoader(client, "", "https://accounting.test/usage")
			return func(ctx context.Context) bool { return loader.fetchUsage(ctx, "session with space") != nil }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testTimeout(t, tc.path, tc.bodyPrefix, tc.newFetch)
		})
	}
}

func TestCodexQuotaPollRetainsLastGoodOnFailure(t *testing.T) {
	observed := time.Unix(1_700_000_000, 0).UTC()
	m := newTestModel(t)
	m.codexSelectedAccount = "research"
	m.codexQuotas = map[string]proxy.CodexQuotaSnapshot{"research": {
		ObservedAt: &observed,
		Secondary:  &proxy.CodexQuotaWindow{UsedPercent: quotaInt(87), WindowMinutes: quotaInt64(10_080)},
	}}
	m, cmd := updateModel(m, codexQuotaMsg{})
	got := m.codexQuotas["research"].Secondary
	if got == nil || got.UsedPercent == nil {
		t.Fatalf("retained research secondary = %+v, want populated", got)
	}
	if want := 87; *got.UsedPercent != want {
		t.Errorf("retained research secondary used percent = %d, want %d", *got.UsedPercent, want)
	}
	if got, want := m.codexSelectedAccount, "research"; got != want {
		t.Errorf("selected account = %q, want %q", got, want)
	}
	if !m.codexQuotasStale {
		t.Errorf("quota stale = false, want true")
	}
	if cmd == nil {
		t.Errorf("next poll command = nil, want scheduled poll")
	}
}

func TestCodexQuotaPollingContinuesDuringRewind(t *testing.T) {
	m := newTestModel(t)
	m.overlay = overlayRewind
	observed := time.Unix(1_700_000_000, 0).UTC()
	response := &proxy.CodexQuotasResponse{
		SelectedAccount: "primary",
		Accounts:        map[string]proxy.CodexQuotaSnapshot{"primary": {ObservedAt: &observed}},
	}
	m, cmd := updateModel(m, codexQuotaMsg{response: response})
	if cmd == nil {
		t.Fatalf("poll command = nil, want scheduled refresh")
	}
	if got, want := m.overlay, overlayRewind; got != want {
		t.Errorf("overlay = %v, want %v", got, want)
	}
	if _, ok := m.codexQuotas["primary"]; !ok {
		t.Errorf("primary snapshot present = false, want true")
	}
}

func TestClaudeQuotaPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		steps := []struct {
			status int
			body   string
			label  string
		}{
			{http.StatusOK, "12.1", "ant 13%"},
			{http.StatusOK, `"invalid"`, ""},
			{http.StatusNoContent, "", ""},
		}
		var calls atomic.Int32
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/claude/quota" {
				t.Errorf("request = %s %s, want GET /claude/quota", r.Method, r.URL.Path)
			}
			i := int(calls.Add(1)) - 1
			if i >= len(steps) {
				t.Errorf("unexpected quota request %d", i+1)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(steps[i].status)
			if steps[i].body != "" {
				if _, err := w.Write([]byte(steps[i].body)); err != nil {
					t.Errorf("write quota response: %v", err)
				}
			}
		}))
		m := newTestModel(t)
		m.loader.client = server.Client()
		m.loader.claudeQuotaURL = "http://supermarket.test/claude/quota"
		start := time.Now()
		var refresh tea.Cmd
		for _, msg := range collectMsgs(t, m.Init()) {
			if poll, ok := msg.(claudeQuotaMsg); ok {
				m, refresh = updateModel(m, poll)
			}
		}
		for i, step := range steps {
			if i > 0 {
				if refresh == nil {
					t.Fatal("missing next Claude quota poll")
				}
				m, refresh = updateModel(m, refresh())
			}
			if got, want := time.Since(start), time.Duration(i)*10*time.Second; got != want {
				t.Errorf("poll %d completed at %v, want %v", i+1, got, want)
			}
			if got, want := int(calls.Load()), i+1; got != want {
				t.Errorf("request count = %d, want %d", got, want)
			}
			var label string
			for _, field := range m.statusFields() {
				if strings.HasPrefix(field, "ant ") {
					label = field
				}
			}
			if label != step.label {
				t.Errorf("display after poll %d = %q, want %q", i+1, label, step.label)
			}
		}
	})
}

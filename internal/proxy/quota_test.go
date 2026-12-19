package proxy

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func quotaFixture(t *testing.T) []byte {
	t.Helper()
	fixture, err := os.ReadFile("testdata/codex_quota.json")
	if err != nil {
		t.Fatalf("read quota fixture: %v", err)
	}
	return fixture
}

func serveQuotaFixture(t *testing.T) http.HandlerFunc {
	fixture := quotaFixture(t)
	return func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write(fixture); err != nil {
			t.Errorf("write fixture: %v", err)
		}
	}
}

// newQuotaTestProxy returns a proxy whose quota upstream is
// served by upstream.
func newQuotaTestProxy(t *testing.T, upstream http.Handler) *proxy {
	t.Helper()
	srv := httptest.NewTestServer(t, upstream)
	p, err := testProxy(t, "", srv.Client())
	if err != nil {
		t.Fatalf("new quota proxy: %v", err)
	}
	return p
}

func writeCodexCredentials(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex.json")
	if err := os.WriteFile(path, []byte(`{"access_token":"access-secret","refresh_token":"refresh","account_id":"account-123","expires_at":"2099-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatalf("write credentials: %v", err)
	}
	return path
}

func servedCodexQuotas(t *testing.T, p *proxy) CodexQuotasResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	p.servePeer(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, CodexQuotasPath, nil), "sandbox-1")
	if got, want := rec.Code, http.StatusOK; got != want {
		t.Fatalf("GET %s status = %d, want %d", CodexQuotasPath, got, want)
	}
	var response CodexQuotasResponse
	if err := json.UnmarshalRead(rec.Body, &response); err != nil {
		t.Fatalf("decode quotas: %v", err)
	}
	return response
}

func TestCodexQuotaVerifiedWire(t *testing.T) {
	fixture := quotaFixture(t)
	p := newQuotaTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Method, http.MethodGet; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if r.TLS == nil {
			t.Errorf("request TLS = nil, want HTTPS")
		}
		if got, want := "https://"+r.Host+r.URL.RequestURI(), "https://chatgpt.com/backend-api/wham/usage"; got != want {
			t.Errorf("url = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("Authorization"), "Bearer access-secret"; got != want {
			t.Errorf("authorization = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("ChatGPT-Account-ID"), "account-123"; got != want {
			t.Errorf("account header = %q, want %q", got, want)
		}
		if _, err := w.Write(fixture); err != nil {
			t.Errorf("write fixture: %v", err)
		}
	}))
	p.registerCodexAccount("primary", writeCodexCredentials(t))

	p.refreshCodexQuota(t.Context(), "primary", p.codexAuthForPeer(""))
	snap := servedCodexQuotas(t, p).Accounts["primary"]
	if snap.ObservedAt == nil {
		t.Fatalf("observed_at = nil, want timestamp")
	}
	if snap.LastError != nil {
		t.Errorf("last_error = %q, want nil", *snap.LastError)
	}
	if snap.Primary == nil || snap.Secondary == nil {
		t.Fatalf("windows = %+v/%+v, want both", snap.Primary, snap.Secondary)
	}
	if got, want := *snap.Primary.UsedPercent, 42; got != want {
		t.Errorf("primary used_percent = %d, want %d", got, want)
	}
	if got, want := *snap.Primary.WindowMinutes, int64(60); got != want {
		t.Errorf("primary window_minutes = %d, want %d", got, want)
	}
	if got, want := *snap.Primary.ResetsAt, int64(2_000_000_000); got != want {
		t.Errorf("primary resets_at = %d, want %d", got, want)
	}
	if got, want := *snap.Secondary.UsedPercent, 5; got != want {
		t.Errorf("secondary used_percent = %d, want %d", got, want)
	}
	if got, want := *snap.Secondary.WindowMinutes, int64(1440); got != want {
		t.Errorf("secondary window_minutes = %d, want %d", got, want)
	}
}

func TestCodexQuotaMissingDataIsNull(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "MissingRateLimit",
			body: `{"plan_type":"pro"}`,
			want: `{"observed_at":null,"last_error":null,"primary":null,"secondary":null}`,
		},
		{
			name: "NullRateLimit",
			body: `{"plan_type":"pro","rate_limit":null}`,
			want: `{"observed_at":null,"last_error":null,"primary":null,"secondary":null}`,
		},
		{
			name: "NullWindows",
			body: `{"plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":null}}`,
			want: `{"observed_at":null,"last_error":null,"primary":null,"secondary":null}`,
		},
		{
			name: "MissingFields",
			body: `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":0}}}`,
			want: `{"observed_at":null,"last_error":null,"primary":{"used_percent":0,"window_minutes":null,"resets_at":null},"secondary":null}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newQuotaTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if _, err := io.WriteString(w, tt.body); err != nil {
					t.Errorf("write body: %v", err)
				}
			}))
			p.registerCodexAccount("primary", writeCodexCredentials(t))

			p.refreshCodexQuota(t.Context(), "primary", p.codexAuthForPeer(""))
			snap := servedCodexQuotas(t, p).Accounts["primary"]
			if snap.ObservedAt == nil {
				t.Fatalf("observed_at = nil, want timestamp")
			}
			snap.ObservedAt = nil
			body, err := json.Marshal(snap)
			if err != nil {
				t.Fatalf("marshal snapshot: %v", err)
			}
			if got := string(body); got != tt.want {
				t.Errorf("snapshot = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestCodexQuotaRefreshDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newQuotaTestProxy(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		p.registerCodexAccount("primary", writeCodexCredentials(t))
		start := time.Now()

		p.refreshCodexQuota(t.Context(), "primary", p.codexAuthForPeer(""))

		if got, want := time.Since(start), codexQuotaRefreshTimeout; got != want {
			t.Errorf("refresh duration = %v, want %v", got, want)
		}
		if got := servedCodexQuotas(t, p).Accounts["primary"].LastError; got == nil {
			t.Errorf("last_error = nil, want deadline error")
		}
	})
}

func TestCodexQuotaRefreshDoesNotExposeToken(t *testing.T) {
	secret := "access-secret-never-expose"
	tests := []struct {
		name                  string
		authenticationFailure bool
		upstream              http.HandlerFunc
	}{
		{
			name:                  "Authentication",
			authenticationFailure: true,
			upstream: func(http.ResponseWriter, *http.Request) {
				t.Errorf("upstream called after authentication failure")
			},
		},
		{
			name: "UpstreamEcho",

			upstream: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, r.Header.Get("Authorization"), http.StatusUnauthorized)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newQuotaTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/oauth/token" {
					http.Error(w, secret, http.StatusUnauthorized)
					return
				}
				tt.upstream(w, r)
			}))
			p.registerCodexAccount("primary", writeCodexCredentials(t))

			path := writeCodexCredentials(t)
			credentials := `{"access_token":"` + secret + `","refresh_token":"` + secret + `","expires_at":"2099-01-01T00:00:00Z"}`
			if tt.authenticationFailure {
				credentials = `{"access_token":"expired","refresh_token":"` + secret + `","expires_at":"2000-01-01T00:00:00Z"}`
			}
			if err := os.WriteFile(path, []byte(credentials), 0o600); err != nil {
				t.Fatalf("write credentials: %v", err)
			}
			p.registerCodexAccount("primary", path)
			p.refreshCodexQuota(t.Context(), "primary", p.codexAuthForPeer(""))
			got := servedCodexQuotas(t, p).Accounts["primary"].LastError
			if got == nil {
				t.Fatalf("last_error = nil, want error")
			}
			if strings.Contains(*got, secret) {
				t.Errorf("last_error contains access token")
			}
		})
	}
}

func TestPollCodexQuotas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := quotaFixture(t)
		arrivals := make(chan time.Time, 4)
		statuses := make(chan int)
		p := newQuotaTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			arrivals <- time.Now()
			select {
			case status := <-statuses:
				w.WriteHeader(status)
				if _, err := w.Write(fixture); err != nil {
					t.Errorf("write fixture: %v", err)
				}
			case <-r.Context().Done():
			}
		}))
		p.registerCodexAccount("primary", writeCodexCredentials(t))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		start := time.Now()
		go func() {
			p.pollCodexQuotas(ctx)
			close(done)
		}()

		statuses <- http.StatusOK
		synctest.Wait()
		good := servedCodexQuotas(t, p).Accounts["primary"]
		if good.ObservedAt == nil || !good.ObservedAt.Equal(start) {
			t.Fatalf("observed_at = %v, want %v", good.ObservedAt, start)
		}

		if got := <-arrivals; !got.Equal(start) {
			t.Errorf("first request at %v, want %v", got, start)
		}
		time.Sleep(codexQuotaInterval - time.Nanosecond)
		synctest.Wait()
		select {
		case got := <-arrivals:
			t.Errorf("request at %v, want none before %v", got, start.Add(codexQuotaInterval))
		default:
		}

		time.Sleep(time.Nanosecond)
		statuses <- http.StatusServiceUnavailable
		if got, want := <-arrivals, start.Add(codexQuotaInterval); !got.Equal(want) {
			t.Errorf("second request at %v, want %v", got, want)
		}
		synctest.Wait()
		stale := servedCodexQuotas(t, p).Accounts["primary"]
		if stale.LastError == nil {
			t.Errorf("last_error = nil, want refresh error")
		}
		if stale.ObservedAt == nil || !stale.ObservedAt.Equal(start) {
			t.Errorf("observed_at = %v, want %v", stale.ObservedAt, start)
		}
		if stale.Primary == nil || stale.Primary.UsedPercent == nil || *stale.Primary.UsedPercent != 42 {
			t.Errorf("primary = %+v, want retained 42%%", stale.Primary)
		}

		time.Sleep(codexQuotaInterval)
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Errorf("poll loop still running after cancellation")
		}
	})
}

func TestPollCodexQuotasRegisteredAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newQuotaTestProxy(t, serveQuotaFixture(t))
		p.registerCodexAccount("primary", writeCodexCredentials(t))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go p.pollCodexQuotas(ctx)

		synctest.Wait()
		p.registerCodexAccount("spare", writeCodexCredentials(t))
		if got := servedCodexQuotas(t, p).Accounts["spare"].ObservedAt; got != nil {
			t.Errorf("spare observed_at before next tick = %v, want nil", got)
		}
		time.Sleep(codexQuotaInterval)
		synctest.Wait()
		if got := servedCodexQuotas(t, p).Accounts["spare"].ObservedAt; got == nil {
			t.Errorf("spare observed_at after next tick = nil, want timestamp")
		}
	})
}

func TestServeCodexQuotas(t *testing.T) {
	p := newQuotaTestProxy(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Errorf("upstream called while serving quotas")
	}))
	p.codexHosts = map[string]string{"sandbox-1": "spare"}
	for _, name := range []string{"primary", "spare", "pending"} {
		p.registerCodexAccount(name, writeCodexCredentials(t))
	}
	observed := time.Unix(1_700_000_000, 0).UTC()
	primaryUsed, spareUsed := 87, 12
	p.codexQuotas = map[string]CodexQuotaSnapshot{
		"primary": {ObservedAt: &observed, Secondary: &CodexQuotaWindow{UsedPercent: &primaryUsed}},
		"spare":   {ObservedAt: &observed, Primary: &CodexQuotaWindow{UsedPercent: &spareUsed}},
	}

	response := servedCodexQuotas(t, p)
	if got, want := response.SelectedAccount, "spare"; got != want {
		t.Errorf("selected account = %q, want %q", got, want)
	}
	primary := response.Accounts["primary"].Secondary
	if primary == nil || primary.UsedPercent == nil {
		t.Fatalf("primary secondary = %+v, want populated", primary)
	}
	if got, want := *primary.UsedPercent, primaryUsed; got != want {
		t.Errorf("primary secondary used percent = %d, want %d", got, want)
	}
	spare := response.Accounts["spare"].Primary
	if spare == nil || spare.UsedPercent == nil {
		t.Fatalf("spare primary = %+v, want populated", spare)
	}
	if got, want := *spare.UsedPercent, spareUsed; got != want {
		t.Errorf("spare primary used percent = %d, want %d", got, want)
	}
	pending, ok := response.Accounts["pending"]
	if !ok {
		t.Fatalf("pending account listed = false, want true")
	}
	if pending.ObservedAt != nil {
		t.Errorf("pending observed_at = %v, want nil", pending.ObservedAt)
	}
}

func TestServeCodexQuotasRejectsPost(t *testing.T) {
	p := newTestProxy(t)
	rec := httptest.NewRecorder()
	p.servePeer(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, CodexQuotasPath, nil), "ordinary.tailnet")
	if got, want := rec.Code, http.StatusMethodNotAllowed; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
}

func TestCodexEnrollmentServesQuota(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newQuotaTestProxy(t, serveQuotaFixture(t))
		h, _ := newEnrollmentHandler(t, httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveDeviceAuthorization(w, r, time.Now())
		})).Client())
		h.owner = p
		enrollment := httptest.NewRecorder()
		h.ServeHTTP(enrollment, enrollmentRequest(t, http.MethodPost, ""))
		if got, want := enrollment.Result().Trailer.Get(CodexAuthStatusHeader), CodexAuthStatusAuthorized; got != want {
			t.Fatalf("trailer = %q, want %q", got, want)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go p.pollCodexQuotas(ctx)
		synctest.Wait()

		primary := servedCodexQuotas(t, p).Accounts["primary"].Primary
		if primary == nil || primary.UsedPercent == nil {
			t.Fatalf("primary window = %+v, want populated", primary)
		}
		if got, want := *primary.UsedPercent, 42; got != want {
			t.Errorf("primary used_percent = %d, want %d", got, want)
		}
	})
}

func TestCodexQuotaResetNotification(t *testing.T) {
	usage := make(chan string, 1)
	messages := make(chan string, 8)
	p := newQuotaTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "chatgpt.com" {
			io.WriteString(w, <-usage)
			return
		}
		var payload struct {
			Message struct {
				Markdown string `json:"markdown"`
			} `json:"rich_message"`
		}
		if err := json.UnmarshalRead(r.Body, &payload); err != nil {
			t.Error(err)
		}
		messages <- payload.Message.Markdown
		io.WriteString(w, `{"ok":true}`)
	}))
	p.telegramToken, p.telegramChatID = "token", 123
	p.registerCodexAccount("primary", writeCodexCredentials(t))
	auth := p.codexAuthForPeer("")
	const (
		used = `{"rate_limit":{"primary_window":{"used_percent":20},"secondary_window":{"used_percent":5}}}`
		zero = `{"rate_limit":{"primary_window":{"used_percent":0},"secondary_window":{"used_percent":0}}}`
	)
	for _, step := range []struct{ account, body, want string }{
		{"a", used, ""},
		{"b", zero, ""},
		{"a", `{"rate_limit":{"primary_window":{"used_percent":0},"secondary_window":{"used_percent":5}}}`, "Codex a: primary quota reset to 0%."},
		{"a", zero, "Codex a: secondary quota reset to 0%."},
		{"a", zero, ""},
		{"b", used, ""},
		{"b", zero, "Codex b: both quotas reset to 0%."},
	} {
		usage <- step.body
		p.refreshCodexQuota(t.Context(), step.account, auth)
		var got string
		select {
		case got = <-messages:
		default:
		}
		if got != step.want || len(messages) != 0 {
			t.Fatalf("account %s: got %q and %d extra messages, want %q", step.account, got, len(messages), step.want)
		}
	}
}

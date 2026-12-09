package supermarket

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestClaudeLogsMixedBatchAndRetry(t *testing.T) {
	h, mux, _ := testHandlers(t)
	h.routeClaude(mux)
	body := strings.Replace(claudeFixture(t), "claude_code.assistant_response", "claude_code.api_request", 1)
	for range 2 {
		w := postClaudeLogs(t, mux, "100.64.0.1:1234", body)
		if w.Code != http.StatusOK || w.Body.String() != "{}" {
			t.Fatalf("POST got (%d, %q), want (200, {})", w.Code, w.Body.String())
		}
	}

	want := []any{
		"sandbox-1", "00000000-0000-4000-8000-000000000001", "req_test", int64(978307200123),
		"00000000-0000-4000-8000-000000000002", "claude-haiku-5-5", "normal", "medium", "sdk",
		int64(2), int64(4), int64(11138), int64(9290),
		int64(0), int64(9290), int64(1972), int64(1365), int64(1378),
	}
	got := make([]any, len(want))
	dests := make([]any, len(got))
	for i := range got {
		dests[i] = &got[i]
	}
	if err := h.store.reader.QueryRowContext(t.Context(), `SELECT * FROM claude_requests WHERE requesting_host = 'sandbox-1'`).Scan(dests...); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stored row = %#v, want %#v", got, want)
	}
	var requests int
	if err := h.store.reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM claude_requests`).Scan(&requests); err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Errorf("stored requests = %d, want 1", requests)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/claude/usage", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET usage status = %d, want 200", w.Code)
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	checkClaudeUsageJSON(t, w.Body.Bytes(), `{
		"usd":{"1d":"0.000000","7d":"0.000000","30d":"0.000000","all":"0.001972"},
		"tokens":{
			"1d":{"input":0,"output":0,"uncached_input":0,"cached_input":0,"cache_write":0,"cache_write_5m":0,"cache_write_1h":0},
			"7d":{"input":0,"output":0,"uncached_input":0,"cached_input":0,"cache_write":0,"cache_write_5m":0,"cache_write_1h":0},
			"30d":{"input":0,"output":0,"uncached_input":0,"cached_input":0,"cache_write":0,"cache_write_5m":0,"cache_write_1h":0},
			"all":{"input":20430,"output":4,"uncached_input":2,"cached_input":11138,"cache_write":9290,"cache_write_5m":0,"cache_write_1h":9290}
		}
	}`)
}

func claudeFixture(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("testdata/claude_otlp.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func postClaudeLogs(t *testing.T, mux *http.ServeMux, addr, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/claude/logs", strings.NewReader(body))
	r.RemoteAddr = addr
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func checkClaudeUsageJSON(t *testing.T, body []byte, wantJSON string) {
	t.Helper()
	var got, want map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("usage JSON = %s, want %s", body, wantJSON)
	}
}

func TestClaudeUsageRollingBoundaries(t *testing.T) {
	h, _, _ := testHandlers(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	rows := []struct {
		age    time.Duration
		counts [6]any
	}{
		{24 * time.Hour, [6]any{2, 3, 5, 7, 11, 13}},
		{24*time.Hour + time.Millisecond, [6]any{nil, 17, 19, nil, 23, nil}},
		{7 * 24 * time.Hour, [6]any{29, nil, nil, 31, nil, 37}},
		{7*24*time.Hour + time.Millisecond, [6]any{41, 43, 47, 53, 59, 61}},
		{30 * 24 * time.Hour, [6]any{nil, 67, 71, 73, nil, 79}},
		{30*24*time.Hour + time.Millisecond, [6]any{83, 89, 97, 101, 103, 107}},
	}
	for i, row := range rows {
		_, err := h.store.writer.ExecContext(t.Context(), `INSERT INTO claude_requests
			(requesting_host, session_id, request_id, created_at_millis, cost_usd_micros,
			uncached_input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, cache_write_5m_tokens, cache_write_1h_tokens)
			VALUES ('host', 'session', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			i, now.Add(-row.age).UnixMilli(), i+1,
			row.counts[0], row.counts[1], row.counts[2], row.counts[3], row.counts[4], row.counts[5])
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := h.store.claudeUsage(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	checkClaudeUsageJSON(t, body, `{
		"usd":{"1d":"0.000001","7d":"0.000006","30d":"0.000015","all":"0.000021"},
		"tokens":{
			"1d":{"input":14,"output":3,"uncached_input":2,"cached_input":5,"cache_write":7,"cache_write_5m":11,"cache_write_1h":13},
			"7d":{"input":93,"output":20,"uncached_input":31,"cached_input":24,"cache_write":38,"cache_write_5m":34,"cache_write_1h":50},
			"30d":{"input":378,"output":130,"uncached_input":72,"cached_input":142,"cache_write":164,"cache_write_5m":93,"cache_write_1h":190},
			"all":{"input":659,"output":219,"uncached_input":155,"cached_input":239,"cache_write":265,"cache_write_5m":196,"cache_write_1h":297}
		}
	}`)
}

func TestClaudeQuotaSnapshot(t *testing.T) {
	h, mux, _ := testHandlers(t)
	h.routeClaude(mux)
	check := func(method, body string, status int, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(t.Context(), method, "/claude/quota", strings.NewReader(body))
		mux.ServeHTTP(w, r)
		if w.Code != status || (status < 400 && w.Body.String() != want) {
			t.Errorf("%s %q: got (%d, %q), want status %d, body %q on success", method, body, w.Code, w.Body.String(), status, want)
		}
	}
	check(http.MethodGet, "", http.StatusNoContent, "")
	check(http.MethodPost, "23.1", http.StatusNoContent, "")
	check(http.MethodPost, "101", http.StatusBadRequest, "")
	check(http.MethodGet, "", http.StatusOK, "23.1")
}

func TestClaudeUsageCostCorrection(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "claude-pre-otel-usd")
	if err := os.WriteFile(path, []byte("12.34\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := newStore(t.Context(), root, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	if _, err := s.writer.ExecContext(t.Context(), `INSERT INTO claude_requests
        (requesting_host, session_id, request_id, created_at_millis, cost_usd_micros, output_tokens, cached_input_tokens)
        VALUES ('host','session','request',?,123456,9,10)`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	got, err := s.claudeUsage(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	counts := claudeTokenUsage{
		Input:       10,
		Output:      9,
		CachedInput: 10,
	}
	want := claudeUsage{
		USD: claudeUSDWindows{
			OneDay:     "0.123456",
			SevenDays:  "0.123456",
			ThirtyDays: "0.123456",
			All:        "12.463456",
		},
		Tokens: claudeTokenWindows{
			OneDay:     counts,
			SevenDays:  counts,
			ThirtyDays: counts,
			All:        counts,
		},
	}
	if got != want {
		t.Errorf("usage = %+v, want %+v", got, want)
	}
}

func TestClaudeUsageEmpty(t *testing.T) {
	h, mux, _ := testHandlers(t)
	h.routeClaude(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/claude/usage", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET usage status = %d, want 200", w.Code)
	}
	checkClaudeUsageJSON(t, w.Body.Bytes(), `{
		"usd":{"1d":"0.000000","7d":"0.000000","30d":"0.000000","all":"0.000000"},
		"tokens":{
			"1d":{"input":0,"output":0,"uncached_input":0,"cached_input":0,"cache_write":0,"cache_write_5m":0,"cache_write_1h":0},
			"7d":{"input":0,"output":0,"uncached_input":0,"cached_input":0,"cache_write":0,"cache_write_5m":0,"cache_write_1h":0},
			"30d":{"input":0,"output":0,"uncached_input":0,"cached_input":0,"cache_write":0,"cache_write_5m":0,"cache_write_1h":0},
			"all":{"input":0,"output":0,"uncached_input":0,"cached_input":0,"cache_write":0,"cache_write_5m":0,"cache_write_1h":0}
		}
	}`)
}

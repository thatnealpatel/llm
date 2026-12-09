package claude

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReadOutputPublishesWeeklyQuota(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/claude/quota" {
			t.Errorf("request = %s %s, want POST /claude/quota", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read publication: %v", err)
			return
		}
		var percent float64
		if err := json.Unmarshal(body, &percent); err != nil || percent != 23.1 {
			t.Errorf("publication = %q, want the JSON number 23.1", body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	output, err := readOutput(t.Context(), strings.NewReader(`{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"seven_day":{"utilization":1.1}}}}
{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"seven_day":{"utilization":0.231}}}}
{"type":"result","subtype":"success","is_error":false,"result":"Complete"}`), Input{
		QuotaURL:   "http://supermarket.test/claude/quota",
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("read stream after quota events: %v", err)
	}
	if got, want := output.Text, "Complete"; got != want {
		t.Errorf("result text = %q, want %q", got, want)
	}
	if got, want := posts.Load(), int32(1); got != want {
		t.Errorf("POST count = %d, want %d", got, want)
	}
}

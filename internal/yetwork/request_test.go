package yetwork

import (
	"net/http"
	"testing"
)

func TestNewRequestUserAgent(t *testing.T) {
	req, err := NewRequest(t.Context(), http.MethodGet, "https://example.com/resource", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if got, want := req.Header.Get("User-Agent"), "Yah/0.0.0 (+https://patel.codes; bots@patel.codes)"; got != want {
		t.Errorf("User-Agent = %q, want %q", got, want)
	}
}

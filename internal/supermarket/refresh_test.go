package supermarket

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestChangedGoHeads(t *testing.T) {
	const (
		base = "1111111111111111111111111111111111111111\t"
		next = "2222222222222222222222222222222222222222\t"
	)
	private := parseGoHeads(base + "refs/heads/release-branch.go1.27\n" +
		base + "refs/heads/private-only\n" +
		base + "refs/heads/unchanged\n" +
		base + "refs/heads/master\n" +
		base + "refs/tags/v1\n" +
		base + "refs/changes/01/1/1\n" +
		base + "refs/meta/config\n")
	upstream := parseGoHeads(next + "refs/heads/upstream-only\n" +
		base + "refs/heads/unchanged\n" +
		next + "refs/heads/release-branch.go1.27\n" +
		next + "refs/heads/master\n" +
		next + "refs/tags/v1\n" +
		next + "refs/changes/01/1/1\n" +
		next + "refs/meta/config\n")
	if got, want := changedGoHeads(private, upstream), []string{"refs/heads/master", "refs/heads/release-branch.go1.27"}; !slices.Equal(got, want) {
		t.Errorf("changed heads = %v, want %v", got, want)
	}
}

func TestChangedGoHeadsWithoutMaster(t *testing.T) {
	const ref, master = "refs/heads/feature/compat", "refs/heads/master"
	private := map[string]string{ref: "previous", master: "local"}
	upstream := map[string]string{ref: "current"}
	if got, want := changedGoHeads(private, upstream), []string{ref}; !slices.Equal(got, want) {
		t.Errorf("changed heads = %v, want %v", got, want)
	}
}

func TestGoHumanTransport(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if got, want := req.Header.Get("X-Gerrit-User"), gerritHuman; got != want {
			t.Errorf("identity = %q, want %q", got, want)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	client := server.Client()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	transport := &gerritHumanTransport{base: client.Transport}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("send Human request: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Errorf("close response: %v", err)
	}
	if got, want := resp.StatusCode, http.StatusNoContent; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	if got, want := req.Header.Get("X-Gerrit-User"), ""; got != want {
		t.Errorf("original identity = %q, want %q", got, want)
	}
}

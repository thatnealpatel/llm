package mirror

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUploadHandlerPublishesModuleArtifacts(t *testing.T) {
	root := t.TempDir()
	const body = `{"version":"v1.2.3","info":"aW5mbwo=","mod":"bW9kdWxlIHBhdGVsLmNvZGVzL3lhaAo=","zip":"emlw"}`
	server := httptest.NewTestServer(t, UploadHandler(root))
	client := server.Client()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build upload request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	if got, want := resp.StatusCode, http.StatusNoContent; got != want {
		t.Errorf("status = %d, want %d", got, want)
	}
	for suffix, want := range map[string]string{".info": "info\n", ".mod": "module patel.codes/llm\n", ".zip": "zip"} {
		got, err := os.ReadFile(filepath.Join(root, "patel.codes", "yah", "@v", "v1.2.3"+suffix))
		if err != nil {
			t.Fatalf("read %s: %v", suffix, err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", suffix, got, want)
		}
	}
}

func TestUploadHandlerRejectsAmbiguousDocuments(t *testing.T) {
	const artifacts = `"info":"aW5mbwo=","mod":"bW9k","zip":"emlw"}`
	for _, test := range []struct {
		name, body string
		status     int
	}{
		{"DuplicateVersion", `{"version":"v1.2.3","version":"v1.2.3",` + artifacts, http.StatusBadRequest},
		{"TrailingValue", `{"version":"v1.2.3",` + artifacts + ` {}`, http.StatusBadRequest},
		{"WrongCase", `{"Version":"v1.2.3",` + artifacts, http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(test.body))
			UploadHandler(t.TempDir()).ServeHTTP(w, r)
			if got, want := w.Code, test.status; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
		})
	}
}

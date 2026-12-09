package mirror

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestHandlerServesModuleProtocol(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "patel.codes", "yah", "@v")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatalf("create module directory: %v", err)
	}
	files := map[string]string{
		"list":        "v1.2.3\n",
		"v1.2.3.info": `{"Version":"v1.2.3"}`,
		"v1.2.3.mod":  "module patel.codes/llm\n",
		"v1.2.3.zip":  "zip",
	}
	for name, body := range files {
		path := filepath.Join(base, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	latest := filepath.Join(root, "patel.codes", "yah", "@latest")
	if err := os.WriteFile(latest, []byte(`{"Version":"v1.2.3"}`), 0o644); err != nil {
		t.Fatalf("write @latest: %v", err)
	}
	srv := httptest.NewTestServer(t, New(root))
	client := srv.Client()

	for _, test := range []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{
			name:   "ZipHead",
			method: http.MethodHead,
			path:   "/patel.codes/llm/@v/v1.2.3.zip",
			want:   http.StatusOK,
		},
		{
			name:   "List",
			method: http.MethodGet,
			path:   "/patel.codes/llm/@v/list",
			want:   http.StatusOK,
		},
		{
			name:   "Info",
			method: http.MethodGet,
			path:   "/patel.codes/llm/@v/v1.2.3.info",
			want:   http.StatusOK,
		},
		{
			name:   "Mod",
			method: http.MethodGet,
			path:   "/patel.codes/llm/@v/v1.2.3.mod",
			want:   http.StatusOK,
		},
		{
			name:   "Zip",
			method: http.MethodGet,
			path:   "/patel.codes/llm/@v/v1.2.3.zip",
			want:   http.StatusOK,
		},
		{
			name:   "Latest",
			method: http.MethodGet,
			path:   "/patel.codes/llm/@latest",
			want:   http.StatusOK,
		},
		{
			name:   "MissingVersion",
			method: http.MethodGet,
			path:   "/patel.codes/llm/@v/v9.9.9.mod",
			want:   http.StatusNotFound,
		},
		{
			name:   "InvalidVersionWord",
			method: http.MethodGet,
			path:   "/patel.codes/llm/@v/version.mod",
			want:   http.StatusNotFound,
		},
		{
			name:   "InvalidShortVersion",
			method: http.MethodGet,
			path:   "/patel.codes/llm/@v/v1.mod",
			want:   http.StatusNotFound,
		},
		{
			name:   "NestedModule",
			method: http.MethodGet,
			path:   "/patel.codes/llm/cmd/yetup/@v/v0.0.1.info",
			want:   http.StatusNotFound,
		},
		{
			name:   "Traversal",
			method: http.MethodGet,
			path:   "/patel.codes/llm/cmd/%2e%2e/@v/v1.2.3.mod",
			want:   http.StatusNotFound,
		},
		{
			name:   "OtherModule",
			method: http.MethodGet,
			path:   "/patel.codes/other/@v/list",
			want:   http.StatusNotFound,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), test.method, "http://mirror.test"+test.path, nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			resp.Body.Close()
			if got, want := resp.StatusCode, test.want; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
		})
	}
}

package yahd

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Dir(dir))
	for _, path := range []string{dir, filepath.Base(dir), "~/" + filepath.Base(dir)} {
		if got, err := sessionDirectory(path); err != nil || got != dir {
			t.Errorf("sessionDirectory(%q) = %q, %v; want %q, nil", path, got, err, dir)
		}
	}
}

func TestSessionAdmission(t *testing.T) {
	for _, tc := range []struct {
		role string
		want int
	}{
		{"proxy", http.StatusNotFound},
		{"sandbox", http.StatusBadRequest},
	} {
		s := New(&Executor{Config: &Config{Roles: []string{tc.role}}}, "test")
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/session", strings.NewReader(`{}`))
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		s.Close()
		if w.Code != tc.want {
			t.Errorf("POST /session with role %q = %d, want %d", tc.role, w.Code, tc.want)
		}
	}
}

package mirror

import (
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/semver"
)

const modulePrefix = "/" + modulePath + "/"

type Handler struct {
	root string
}

func New(root string) *Handler {
	return &Handler{root: root}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !strings.HasPrefix(r.URL.Path, modulePrefix) {
		http.NotFound(w, r)
		return
	}
	if !validModulePath(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	file, err := os.Open(filepath.Join(h.root, filepath.FromSlash(name)))
	if errors.Is(err, fs.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "private module unavailable", http.StatusForbidden)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		http.Error(w, "private module unavailable", http.StatusForbidden)
		return
	}
	if !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	if typ := mime.TypeByExtension(filepath.Ext(name)); typ != "" {
		w.Header().Set("Content-Type", typ)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, filepath.Base(name), info.ModTime(), file)
}

func validModulePath(path string) bool {
	if path == modulePrefix+"@latest" || path == modulePrefix+"@v/list" {
		return true
	}
	name := strings.TrimPrefix(path, modulePrefix+"@v/")
	if name == path || strings.ContainsAny(name, `/\\`) {
		return false
	}
	for _, suffix := range []string{".info", ".mod", ".zip"} {
		version, found := strings.CutSuffix(name, suffix)
		if found && semver.IsValid(version) && semver.Canonical(version) == version {
			return true
		}
	}
	return false
}

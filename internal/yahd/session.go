package yahd

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type SessionRequest struct {
	UUID      string `json:"uuid"`
	Directory string `json:"directory"`
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	var request SessionRequest
	if err := json.UnmarshalRead(r.Body, &request); err != nil {
		http.Error(w, "invalid session request", http.StatusBadRequest)
		return
	}
	directory, err := sessionDirectory(request.Directory)
	if err != nil {
		http.Error(w, "expected an existing directory", http.StatusBadRequest)
		return
	}
	cmd := exec.CommandContext(r.Context(), "tmux", "-N", "split-window", "-d", "-c", "#{client_cwd}", "--", filepath.Join(s.executor.BinDir, "yah"), "-uuid", request.UUID)
	cmd.Dir = directory
	cmd.Env = append(cmd.Environ(), "PATH="+s.executor.BinDir+":"+os.Getenv("PATH"))
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		http.Error(w, "tmux split failed", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func sessionDirectory(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty directory")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch {
	case path == "~":
		path = home
	case strings.HasPrefix(path, "~/"):
		path = filepath.Join(home, path[2:])
	case strings.HasPrefix(path, "~"):
		return "", errors.New("unsupported home expansion")
	case !filepath.IsAbs(path):
		path = filepath.Join(home, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("not a directory")
	}
	return path, nil
}

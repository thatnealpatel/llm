package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/security"
	"tailscale.com/client/local"
)

const (
	// CodexAuthPath is the
	// controller-authorized Codex enrollment
	// endpoint.
	CodexAuthPath = "/auth/codex"
	// CodexAuthStatusHeader is the response
	// trailer that completes enrollment.
	CodexAuthStatusHeader = "X-Yah-Auth-Status"
	// CodexAuthStatusAuthorized indicates
	// that credentials are persisted,
	// configured, and registered in the
	// live proxy.
	CodexAuthStatusAuthorized = "authorized"
	// CodexAuthStatusFailed indicates that a
	// streamed enrollment did not complete
	// successfully.
	CodexAuthStatusFailed = "failed"
)

var ErrControllerAuthorization = errors.New("controller authorization required")

// CodexAuthStatus is the nonsecret
// enrollment status returned to
// controllers.
type CodexAuthStatus struct {
	CredentialsExist bool `json:"credentials_exist"`
}

type codexInstructionWriter struct {
	response http.ResponseWriter
}

func (w codexInstructionWriter) Write(data []byte) (int, error) {
	n, err := w.response.Write(data)
	if err != nil {
		return n, err
	}
	if err := http.NewResponseController(w.response).Flush(); err != nil {
		return n, fmt.Errorf("flush Codex authorization instructions: %w", err)
	}
	return n, nil
}

const codexEnrollmentTimeout = 5 * time.Minute

type codexEnrollmentHandler struct {
	mu         sync.Mutex
	configPath string
	secretsDir string
	client     *http.Client
	owner      *proxy
}

func (h *codexEnrollmentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()

	config, err := loadConfig(h.configPath)
	if err != nil {
		http.Error(w, "load proxy configuration", http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodGet {
		exists := false
		for _, relativePath := range config.Codex {
			if _, err := privateSecretPath(h.secretsDir, relativePath); err == nil {
				exists = true
				break
			}
		}
		writeJSON(w, http.StatusOK, CodexAuthStatus{CredentialsExist: exists})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	nameBytes, err := io.ReadAll(io.LimitReader(r.Body, 65))
	if err != nil || len(nameBytes) > 64 {
		http.Error(w, "invalid account name", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(string(nameBytes))
	key, err := config.NextCodexEnrollment(name)
	if err != nil {
		http.Error(w, "account name is unavailable", http.StatusConflict)
		return
	}

	w.Header().Add("Trailer", CodexAuthStatusHeader)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	ctx, cancel := context.WithTimeout(r.Context(), codexEnrollmentTimeout)
	defer cancel()
	credentials, err := codex.AuthorizeDevice(ctx, h.client, codexInstructionWriter{response: w})
	if err != nil {
		w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusFailed)
		return
	}
	relativePath := security.CodexCredentialFilename(credentials)
	credentialPath := filepath.Join(h.secretsDir, relativePath)

	configLock, err := lockProxyConfig(h.configPath)
	if err != nil {
		w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusFailed)
		return
	}
	defer configLock.Close()
	latest, err := loadConfig(h.configPath)
	if err != nil {
		w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusFailed)
		return
	}
	latestKey, err := latest.NextCodexEnrollment(name)
	if err != nil || latestKey != key {
		w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusFailed)
		return
	}
	for _, existing := range latest.Codex {
		if filepath.Clean(existing) == relativePath {
			w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusFailed)
			return
		}
	}
	if _, err := os.Lstat(credentialPath); err == nil {
		w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusFailed)
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusFailed)
		return
	}
	if err := writeNewSecret(credentialPath, credentials); err != nil {
		w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusFailed)
		return
	}
	latest.Codex[key] = relativePath
	if err := saveConfig(latest, h.configPath); err != nil {
		w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusFailed)
		_, _ = io.WriteString(w, "Configuration persistence failed; credential preserved for operator attention.\n")
		return
	}
	h.owner.registerCodexAccount(key, credentialPath)
	w.Header().Set(CodexAuthStatusHeader, CodexAuthStatusAuthorized)
	_, _ = io.WriteString(w, "Authorization complete.\n")
}

func lockProxyConfig(path string) (*os.File, error) {
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("open proxy config directory: %w", err)
	}
	if err := unix.Flock(int(directory.Fd()), unix.LOCK_EX); err != nil {
		return nil, fmt.Errorf("lock proxy config directory: %w", errors.Join(err, directory.Close()))
	}
	return directory, nil
}

func writeNewSecret(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create secrets directory: %w", err)
	}
	file, err := os.CreateTemp(dir, ".codex-*")
	if err != nil {
		return fmt.Errorf("create credential temporary file: %w", err)
	}
	temporaryPath := file.Name()
	cleanup := func() { _ = os.Remove(temporaryPath) }
	defer cleanup()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return fmt.Errorf("secure credential temporary file: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write credential temporary file: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync credential temporary file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close credential temporary file: %w", err)
	}
	if err := os.Link(temporaryPath, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: %q", security.ErrCodexNameCollision, filepath.Base(path))
		}
		return fmt.Errorf("install credential: %w", err)
	}
	directory, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open secrets directory: %w", err)
	}
	if err := errors.Join(directory.Sync(), directory.Close()); err != nil {
		return fmt.Errorf("sync secrets directory: %w", err)
	}
	return nil
}

func requireController(client *local.Client, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, err := client.WhoIs(r.Context(), r.RemoteAddr)
		if err != nil || identity == nil || identity.Node == nil {
			http.Error(w, ErrControllerAuthorization.Error(), http.StatusForbidden)
			return
		}
		for _, tag := range identity.Node.Tags {
			if tag == security.TagPrivileged {
				next.ServeHTTP(w, r)
				return
			}
		}
		http.Error(w, ErrControllerAuthorization.Error(), http.StatusForbidden)
	})
}

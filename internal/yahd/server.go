package yahd

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"patel.codes/llm/internal/machine"
	"patel.codes/llm/internal/security"
)

const UpgradeTimeout = 30 * time.Minute

type UpgradeRequest struct {
	Version string `json:"version"`
}

type Operation struct {
	ID         string     `json:"id"`
	State      string     `json:"state"`
	Target     string     `json:"target"`
	Error      string     `json:"error,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type Binary struct {
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

type Status struct {
	Version   string              `json:"version"`
	Roles     []string            `json:"roles"`
	Installed map[string]Binary   `json:"installed"`
	Util      machine.Utilization `json:"util"`
	Operation *Operation          `json:"operation,omitempty"`
}

type Server struct {
	*http.ServeMux
	executor       *Executor
	runningVersion string
	mu             sync.Mutex
	latest         *Operation
	cancel         context.CancelFunc
	done           chan struct{}
	stopped        bool
}

func New(executor *Executor, runningVersion string) *Server {
	s := &Server{
		ServeMux:       http.NewServeMux(),
		executor:       executor,
		runningVersion: runningVersion,
	}
	s.HandleFunc("GET /status", s.status)
	s.HandleFunc("POST /upgrade", s.upgrade)
	if slices.Contains(executor.Config.Roles, "sandbox") {
		s.HandleFunc("POST /session", s.session)
	}
	return s
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	utilization, err := machine.Snapshot()
	if err != nil {
		http.Error(w, "read system utilization", http.StatusInternalServerError)
		return
	}
	var operation *Operation
	s.mu.Lock()
	if s.latest != nil {
		snapshot := *s.latest
		operation = &snapshot
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, Status{
		Version:   s.runningVersion,
		Roles:     s.executor.Config.Roles,
		Installed: s.executor.Installed(),
		Util:      utilization,
		Operation: operation,
	})
}

func (s *Server) upgrade(w http.ResponseWriter, r *http.Request) {
	var request UpgradeRequest
	if err := json.UnmarshalRead(r.Body, &request); err != nil || !security.CanonicalStableVersion(request.Version) {
		http.Error(w, "expected a canonical stable version", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		http.Error(w, "daemon shutting down", http.StatusServiceUnavailable)
		return
	}
	if s.latest != nil && s.latest.State == "running" && s.latest.Target != request.Version {
		s.mu.Unlock()
		http.Error(w, "another version is running", http.StatusConflict)
		return
	}
	if s.latest == nil || s.latest.State != "running" {
		s.latest = &Operation{
			ID:        uuid.NewString(),
			State:     "running",
			Target:    request.Version,
			StartedAt: time.Now().UTC(),
		}
		ctx, cancel := context.WithTimeout(context.Background(), UpgradeTimeout)
		s.cancel = cancel
		s.done = make(chan struct{})
		go s.run(ctx, cancel, s.latest, s.done)
	}
	operation := *s.latest
	s.mu.Unlock()
	writeJSON(w, http.StatusAccepted, operation)
}

func (s *Server) run(ctx context.Context, cancel context.CancelFunc, op *Operation, done chan struct{}) {
	defer cancel()
	err := s.executor.Upgrade(ctx, op.Target)
	if err == nil {
		err = context.Cause(ctx)
	}
	s.mu.Lock()
	op.State = "succeeded"
	if err != nil {
		op.State = "failed"
		op.Error = err.Error()
	}
	finished := time.Now().UTC()
	op.FinishedAt = &finished
	close(done)
	s.mu.Unlock()
}

func (s *Server) Close() {
	s.mu.Lock()
	s.stopped = true
	done := s.done
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.MarshalWrite(w, value)
}

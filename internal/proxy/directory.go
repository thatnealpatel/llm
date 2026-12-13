package proxy

import (
	"cmp"
	"context"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"patel.codes/llm/internal/chat/templates"
	"patel.codes/llm/internal/yetwork"
)

type directorySession struct {
	UUID      string
	URL       string
	Directory string
	Status    string
}

func (entry sessionEntry) chatURL() string {
	return "http://" + net.JoinHostPort(entry.Address, strconv.Itoa(entry.Port)) + "/yah/chat"
}

func (s *sessionRouter) describeSession(ctx context.Context, session *directorySession) {
	req, err := yetwork.NewRequest(ctx, http.MethodHead, session.URL, nil)
	if err != nil {
		return
	}
	resp, err := s.client.Transport.RoundTrip(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Yah-Session") != session.UUID {
		return
	}
	session.Directory = resp.Header.Get("Yah-Directory")
	switch resp.Header.Get("Yah-Working") {
	case "true":
		session.Status = "working"
	case "false":
		session.Status = "idle"
	}
}

func (p *proxy) serveDirectory(w http.ResponseWriter, r *http.Request) {
	entries := p.sessions.registry.snapshot()
	slices.SortFunc(entries, func(a, b sessionEntry) int {
		return cmp.Compare(b.UUID, a.UUID)
	})
	name := "directory"
	if r.URL.Path == "/cc/sessions" {
		name = "sessions"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	hosts := make(map[string][]*directorySession)
	for _, entry := range entries {
		session := &directorySession{
			UUID: entry.UUID,
			URL:  entry.chatURL(),
		}
		hosts[entry.Machine] = append(hosts[entry.Machine], session)
		if name == "sessions" && r.Method == http.MethodGet {
			wg.Go(func() { p.sessions.describeSession(ctx, session) })
		}
	}
	wg.Wait()
	body, err := templates.Render(name, struct {
		Hosts     map[string][]*directorySession
		Inference inferencePanel
	}{
		Hosts:     hosts,
		Inference: p.inferencePanel(),
	})
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(body)
}

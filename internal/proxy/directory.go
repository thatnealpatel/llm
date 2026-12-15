package proxy

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"patel.codes/llm/internal/chat/templates"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yahd"
	"patel.codes/llm/internal/yetwork"
)

type directoryHost struct {
	Sessions []*directorySession
	Util     *hostUsage
}

type hostUsage struct {
	Disk, CPU, Memory *reading
}

type reading struct {
	Value, Level string
}

func utilization(used, total uint64) *reading {
	if total == 0 || used > total {
		return nil
	}
	percent := 100 * float64(used) / float64(total)
	r := &reading{Value: fmt.Sprintf("%.0f%%", percent)}
	switch {
	case percent > 85:
		r.Level = "critical"
	case percent > 50:
		r.Level = "warning"
	}
	return r
}

func (s *sessionRouter) hostUtil(ctx context.Context, address string) *hostUsage {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	target := "http://" + net.JoinHostPort(address, strconv.Itoa(security.YahdPort)) + "/status"
	req, err := yetwork.NewRequest(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil
	}
	resp, err := s.client.Transport.RoundTrip(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var status yahd.Status
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 64<<10), &status); err != nil {
		return nil
	}
	u := status.Util
	usage := hostUsage{
		Disk:   utilization(u.DiskTotalBytes-u.DiskFreeBytes, u.DiskTotalBytes),
		CPU:    utilization(u.CPUBusyTicks, u.CPUTotalTicks),
		Memory: utilization(u.MemTotalBytes-u.MemAvailableBytes, u.MemTotalBytes),
	}
	if usage == (hostUsage{}) {
		return nil
	}
	return &usage
}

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
	hosts := make(map[string]*directoryHost)
	refresh := name == "sessions" && r.Method == http.MethodGet
	for _, entry := range entries {
		host := hosts[entry.Machine]
		if host == nil {
			host = &directoryHost{}
			hosts[entry.Machine] = host
			if refresh {
				wg.Go(func() { host.Util = p.sessions.hostUtil(ctx, entry.Address) })
			}
		}
		session := &directorySession{
			UUID: entry.UUID,
			URL:  entry.chatURL(),
		}
		host.Sessions = append(host.Sessions, session)
		if refresh {
			wg.Go(func() { p.sessions.describeSession(ctx, session) })
		}
	}
	wg.Wait()
	body, err := templates.Render(name, struct {
		Hosts     map[string]*directoryHost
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

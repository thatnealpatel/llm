package proxy

import (
	"context"
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"patel.codes/llm/internal/gomote"
	"patel.codes/llm/internal/security"
)

func (p *proxy) serveGomote(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	method := http.MethodPost
	if r.URL.Path == security.PathGomoteBuilders {
		method = http.MethodGet
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	caller, err := p.localClient.WhoIs(ctx, r.RemoteAddr)
	if err != nil || !security.IsSandbox(caller) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.Error(w, "unexpected query", http.StatusBadRequest)
		return
	}
	if method == http.MethodGet {
		names, err := gomote.Builders(ctx)
		if err != nil {
			http.Error(w, "cannot list builders", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		for _, name := range names {
			fmt.Fprintln(w, name)
		}
		return
	}
	data, err := security.ReadAllLimited(r.Body, 1024)
	if errors.Is(err, security.ErrBodyExceedsLimit) {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var request struct {
		Builder string `json:"builder"`
	}
	if err != nil || json.Unmarshal(data, &request, json.RejectUnknownMembers(true)) != nil || !security.ValidGomoteName(request.Builder) {
		http.Error(w, "invalid create request", http.StatusBadRequest)
		return
	}
	select {
	case p.gomotes <- struct{}{}:
	default:
		http.Error(w, "gomote quota exhausted", http.StatusTooManyRequests)
		return
	}
	hostname := strings.ToLower(rand.Text())
	started, err := gomote.Provision(ctx, p.client, p.secretsDir, request.Builder, hostname)
	release := func() { <-p.gomotes }
	if started {
		defer time.AfterFunc(30*time.Minute, release)
	} else {
		release()
	}
	if err != nil {
		p.logger.Error("gomote provisioning failed", "builder", request.Builder, "started", started, "err", err)
		http.Error(w, "provisioning failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "tailscaled://"+hostname)
}

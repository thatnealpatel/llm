package proxy

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"uuid"

	"patel.codes/llm/internal/chat/templates"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yahd"
	"patel.codes/llm/internal/yetwork"
)

func (p *proxy) launchHosts(ctx context.Context) (map[string]string, error) {
	status, err := p.localClient.Status(ctx)
	if err != nil {
		return nil, err
	}
	hosts := make(map[string]string)
	for _, peer := range status.Peer {
		if peer == nil || !peer.Online || peer.Tags == nil || !slices.Contains(peer.Tags.AsSlice(), security.TagSandbox) {
			continue
		}
		name, _, _ := strings.Cut(peer.DNSName, ".")
		if name != "" && len(peer.TailscaleIPs) != 0 {
			hosts[name] = peer.TailscaleIPs[0].String()
		}
	}
	return hosts, nil
}

func (p *proxy) serveLaunchHosts(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	hosts, err := p.launchHosts(ctx)
	if err != nil {
		http.Error(w, "Cannot list hosts.", http.StatusServiceUnavailable)
		return
	}
	body, err := templates.Render("hosts", hosts)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(body)
}

func (p *proxy) serveLaunch(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Host      string `json:"host"`
		Directory string `json:"directory"`
	}
	if err := json.UnmarshalRead(r.Body, &request); err != nil || request.Host == "" || request.Directory == "" {
		http.Error(w, "Choose a host and directory.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	hosts, err := p.launchHosts(ctx)
	if err != nil {
		http.Error(w, "Cannot list hosts.", http.StatusServiceUnavailable)
		return
	}
	ip, ok := hosts[request.Host]
	if !ok {
		http.Error(w, "Host unavailable.", http.StatusNotFound)
		return
	}
	id := uuid.NewV7().String()
	body, err := json.Marshal(yahd.SessionRequest{UUID: id, Directory: request.Directory})
	if err != nil {
		http.Error(w, "Invalid directory.", http.StatusBadRequest)
		return
	}
	target := "http://" + net.JoinHostPort(ip, strconv.Itoa(security.YahdPort)) + "/session"
	req, err := yetwork.NewRequest(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "Invalid host.", http.StatusBadGateway)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Transport.RoundTrip(req)
	if err != nil {
		http.Error(w, "Could not confirm launch. Check sessions.", http.StatusBadGateway)
		return
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusBadRequest:
		http.Error(w, "Invalid directory.", http.StatusBadRequest)
		return
	case http.StatusAccepted:
	default:
		http.Error(w, "Cannot open a tmux pane on this host.", http.StatusBadGateway)
		return
	}
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if entry, ok := p.sessions.registry.lookup(id); ok && entry.Machine == request.Host {
			writeJSON(w, http.StatusCreated, map[string]string{"url": entry.chatURL() + "?session=" + id})
			return
		}
		select {
		case <-ctx.Done():
			http.Error(w, "Session not registered yet. Check sessions.", http.StatusGatewayTimeout)
			return
		case <-tick.C:
		}
	}
}

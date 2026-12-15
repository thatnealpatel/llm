package proxy

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"patel.codes/llm/internal/yetwork"
)

func (p *proxy) serveNotify(w http.ResponseWriter, r *http.Request, peer, fqdn string) {
	var request struct {
		Session string `json:"session"`
		Text    string `json:"text"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil || json.Unmarshal(body, &request) != nil || strings.TrimSpace(request.Text) == "" {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	markdown := request.Text
	if request.Session != "" {
		link, status := p.sessionLink(peer, fqdn, request.Session)
		switch status {
		case http.StatusNotFound:
			http.NotFound(w, r)
			return
		case http.StatusForbidden:
			http.Error(w, "session belongs to another peer", status)
			return
		case http.StatusServiceUnavailable:
			http.Error(w, "peer DNS name unavailable", status)
			return
		}
		markdown += "\n\n" + link
	}
	if p.telegramToken == "" || p.telegramChatID == 0 {
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}

	if !p.sendTelegram(r.Context(), markdown) {
		http.Error(w, "notification delivery failed", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (p *proxy) sessionLink(peer, fqdn, session string) (string, int) {
	entry, ok := p.sessions.registry.lookup(session)
	if !ok {
		return "", http.StatusNotFound
	}
	if peer != entry.Machine {
		return "", http.StatusForbidden
	}
	if !strings.Contains(fqdn, ".") {
		return "", http.StatusServiceUnavailable
	}
	port := strconv.Itoa(entry.Port)
	label := "http://" + net.JoinHostPort(entry.Machine, port) + "/yah/chat"
	link := "http://" + net.JoinHostPort(fqdn, port) + "/yah/chat"
	return "[" + label + "](" + link + ")", http.StatusOK
}

func (p *proxy) notifyCodexBlock(meta relayMeta, reason string) {
	if p.telegramToken == "" || p.telegramChatID == 0 {
		return
	}
	link, status := p.sessionLink(meta.peer, meta.fqdn, meta.session)
	if status != http.StatusOK {
		return
	}
	// The client can disconnect
	// immediately after receiving the
	// error.
	go func() {
		if !p.sendTelegram(context.Background(), "Codex: "+reason+"\n"+link) {
			p.logger.Warn("Codex block notification failed", "session", meta.session)
		}
	}()
}

// Never return Telegram errors or response bodies: They may contain
// the bot token.
func (p *proxy) sendTelegram(ctx context.Context, markdown string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	payload, err := json.Marshal(map[string]any{
		"chat_id": p.telegramChatID,
		"rich_message": map[string]string{
			"markdown": markdown,
		},
	})
	if err != nil {
		return false
	}
	target := "https://api.telegram.org/bot" + url.PathEscape(p.telegramToken) + "/sendRichMessage"
	// Use a one-shot body so the transport can't replay a send with an unknown
	// outcome.
	req, err := yetwork.NewRequest(ctx, http.MethodPost, target, io.NopCloser(bytes.NewReader(payload)))
	if err != nil {
		return false
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", "application/json")
	if resp, err := p.client.Do(req); err == nil {
		defer resp.Body.Close()
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			var result struct {
				OK bool `json:"ok"`
			}
			if json.UnmarshalRead(http.MaxBytesReader(nil, resp.Body, 64<<10), &result) == nil && result.OK {
				return true
			}
		}
	}
	return false
}

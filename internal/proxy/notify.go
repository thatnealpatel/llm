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
		entry, ok := p.sessions.registry.lookup(request.Session)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if peer != entry.Machine {
			http.Error(w, "session belongs to another peer", http.StatusForbidden)
			return
		}
		if !strings.Contains(fqdn, ".") {
			http.Error(w, "peer DNS name unavailable", http.StatusServiceUnavailable)
			return
		}
		port := strconv.Itoa(entry.Port)
		label := "http://" + net.JoinHostPort(entry.Machine, port) + "/yah/chat"
		link := "http://" + net.JoinHostPort(fqdn, port) + "/yah/chat"
		markdown += "\n\n[" + label + "](" + link + ")"
	}
	if p.telegramToken == "" || p.telegramChatID == 0 {
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	payload, err := json.Marshal(map[string]any{
		"chat_id": p.telegramChatID,
		"rich_message": map[string]string{
			"markdown": markdown,
		},
	})
	if err != nil {
		http.Error(w, "notification delivery failed", http.StatusBadGateway)
		return
	}
	target := "https://api.telegram.org/bot" + url.PathEscape(p.telegramToken) + "/sendRichMessage"
	// Use a one-shot body so the transport can't replay a send with an unknown
	// outcome.
	req, err := yetwork.NewRequest(ctx, http.MethodPost, target, io.NopCloser(bytes.NewReader(payload)))
	if err != nil {
		http.Error(w, "notification delivery failed", http.StatusBadGateway)
		return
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
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
	}
	// The upstream response or error may contain the bot token.
	http.Error(w, "notification delivery failed", http.StatusBadGateway)
}

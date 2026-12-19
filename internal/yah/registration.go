package yah

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
	"tailscale.com/client/local"
)

type sessionRegistrationParams struct {
	Session   string
	ProxyAddr string
	Worker    yetwork.Worker
	Chat      http.Handler
}

func setupSessionRegistration(ctx context.Context, params *sessionRegistrationParams) (func() error, string, error) {
	runtime.SetBlockProfileRate(1_000_000)
	runtime.SetMutexProfileFraction(100)

	ip, hostname, err := security.WaitSelf(ctx, new(local.Client))
	if err != nil {
		return nil, "", fmt.Errorf("session registration: resolve tailscale self: %w", err)
	}

	starter := yetwork.NewSessionStarter(yetwork.NewSessionHTTPClient(), params.ProxyAddr)
	server, err := starter.Start(ctx, ip, params.Session, params.Worker, params.Chat)
	if err != nil {
		return nil, "", fmt.Errorf("session registration: start probe server: %w", err)
	}
	profileURL := (&url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(hostname, strconv.Itoa(server.Port())),
		Path:   "/debug/pprof/",
	}).String()
	slog.Info("session pprof listening", "url", profileURL)
	webURL := (&url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(hostname, strconv.Itoa(server.Port())),
		Path:   "/yah/chat",
	}).String()
	return server.Stop, webURL, nil
}

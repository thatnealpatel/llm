package yahd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yetwork"
)

const corpusSweepInterval = time.Hour

func RunCorpusSweeps(ctx context.Context, peers yetwork.StatusClient, paths debug.CorpusPaths) {
	client := debug.NewReportingHTTPClient()
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(corpusSweepInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		addr, err := yetwork.ResolveService(ctx, peers, security.TagSupermarket, security.UntrustedPort)
		if err == nil {
			base := url.URL{
				Scheme: "http",
				Host:   addr,
				Path:   "/debug",
			}
			err = sweepCorpora(ctx, client, base.String(), paths)
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("session corpus sweep failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func sweepCorpora(ctx context.Context, client *http.Client, base string, paths debug.CorpusPaths) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	entries, err := os.ReadDir(paths.Sessions)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read sessions: %w", err)
	}
	var failures []error
	for _, entry := range entries {
		if err := context.Cause(ctx); err != nil {
			return errors.Join(append(failures, err)...)
		}
		id := entry.Name()
		if !entry.IsDir() || store.ValidateSessionID(id) != nil {
			continue
		}
		if err := sweepCorpus(ctx, client, base, id, paths); err != nil {
			failures = append(failures, fmt.Errorf("session %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func sweepCorpus(ctx context.Context, client *http.Client, base, id string, paths debug.CorpusPaths) error {
	dir := filepath.Join(paths.Sessions, id)
	return store.WithIdleSession(dir, func() error {
		info, err := os.Lstat(filepath.Join(dir, "main.jsonl"))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("main.jsonl is not a regular file")
		}
		return debug.PostCorpusIfChanged(ctx, client, base, id, paths)
	})
}

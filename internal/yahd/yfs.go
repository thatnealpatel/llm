package yahd

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yfs"
)

// RunYFS is an in-process daemon worker, not a service installation
// or an implicit enrollment. No marker means no network traffic or
// filesystem work.
func RunYFS(ctx context.Context, home string, peers yetwork.StatusClient) {
	if _, err := os.Lstat(filepath.Join(home, ".yfs", "state.json")); errors.Is(err, os.ErrNotExist) {
		return
	} else if err != nil {
		slog.Warn("YFS enrollment unavailable", "err", err)
		return
	}
	client := yfs.NewHTTPClient()
	defer client.CloseIdleConnections()
	var logURL string
	address, err := yetwork.ResolveService(ctx, peers, security.TagSupermarket, security.UntrustedPort)
	if err != nil {
		slog.Warn("YFS log sink unavailable", "err", err)
	} else {
		logURL = "http://" + address + security.PathLogs
	}
	logger, stopLogs := supermarket.NewLogger(ctx, os.Stderr, "yfs", supermarket.LoggerOptions{
		RemoteURL: logURL,
		Client:    client,
	})
	defer stopLogs()
	replica, err := yfs.Open(home, peers, client, logger)
	if err != nil {
		logger.Warn("YFS open failed", "outcome", "error", "err", err)
		return
	}
	defer replica.Close()
	replica.Run(ctx)
}

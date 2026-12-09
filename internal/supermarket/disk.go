package supermarket

import (
	"context"
	"fmt"
	"log/slog"
	"syscall"
	"time"
)

const (
	diskCheckInterval = 15 * time.Minute
	diskAlertCooldown = 4 * time.Hour
	diskThreshold     = 0.80
)

func WatchDisk(ctx context.Context, path string, logger *slog.Logger) {
	w := &diskWatcher{
		path:   path,
		logger: logger,
	}

	w.check()
	ticker := time.NewTicker(diskCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.check()
		}
	}
}

type diskWatcher struct {
	path      string
	logger    *slog.Logger
	lastAlert time.Time
}

func (w *diskWatcher) check() {
	usage, err := diskUsage(w.path)
	if err != nil {
		w.logger.Error("disk usage check failed", "err", err)
		return
	}
	if usage < diskThreshold {
		return
	}
	if time.Since(w.lastAlert) < diskAlertCooldown {
		return
	}
	msg := fmt.Sprintf("supermarket disk at %.0f%% capacity", usage*100)
	w.logger.Warn(msg)
	w.lastAlert = time.Now()
}

func diskUsage(path string) (float64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	total := stat.Blocks * uint64(stat.Bsize)
	free := stat.Bavail * uint64(stat.Bsize)
	if total == 0 {
		return 0, fmt.Errorf("statfs %s: zero total blocks", path)
	}
	return float64(total-free) / float64(total), nil
}

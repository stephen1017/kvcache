package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"github.com/embark/kvcache/internal/cache"
)

// restoreSnapshot loads path into c and returns how many entries were loaded.
// A missing or unreadable snapshot is logged and the cache starts empty: a
// cache must never fail to start because of its own warm-up data. A successful
// restore retains the last checkpoint for recovery after another crash.
func restoreSnapshot(path string, c *cache.Cache, logger *slog.Logger) int {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		logger.Info("no snapshot to restore", slog.String("path", path))
		return 0
	}
	if err != nil {
		logger.Error("snapshot open failed; starting empty", slog.String("path", path), slog.Any("error", err))
		return 0
	}

	start := time.Now()
	n, err := c.Restore(f)
	f.Close()
	if err != nil {
		logger.Error("snapshot restore failed; starting empty", slog.String("path", path), slog.Any("error", err))
		return 0
	}
	logger.Info("snapshot restored",
		slog.String("path", path),
		slog.Int("entries", n),
		slog.String("duration", time.Since(start).String()),
		slog.String("checkpoint", "retained"))
	return n
}

// checkpointSnapshots periodically replaces the on-disk checkpoint until ctx ends.
func checkpointSnapshots(ctx context.Context, path string, c *cache.Cache, logger *slog.Logger, interval time.Duration, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			saveSnapshot(path, c, logger)
		}
	}
}

// saveSnapshot writes c to path atomically: temp file, fsync, then rename.
func saveSnapshot(path string, c *cache.Cache, logger *slog.Logger) {
	start := time.Now()
	tmp := path + ".tmp"

	n, err := writeSnapshot(tmp, c)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		logger.Error("snapshot save failed", slog.String("path", path), slog.Any("error", err))
		return
	}
	logger.Info("snapshot saved",
		slog.String("path", path),
		slog.Int("entries", n),
		slog.String("duration", time.Since(start).String()))
}

// writeSnapshot writes c to a new file at path and syncs it to disk.
func writeSnapshot(path string, c *cache.Cache) (int, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := c.Snapshot(f)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

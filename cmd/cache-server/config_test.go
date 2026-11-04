package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/embark/kvcache/internal/cache"
)

func TestParseConfigEnvAndFlags(t *testing.T) {
	t.Setenv("CACHE_TTL", "10m")
	t.Setenv("CACHE_METRICS_PREFIXES", " orders , users ,")

	cfg, err := parseConfig([]string{"-ttl", "20m"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TTL != 20*time.Minute {
		t.Errorf("TTL = %s; flags must override env", cfg.TTL)
	}
	if cfg.SnapshotInterval != 5*time.Minute {
		t.Errorf("SnapshotInterval = %s, want 5m", cfg.SnapshotInterval)
	}
	if got := cfg.metricsPrefixes(); len(got) != 2 || got[0] != "orders" || got[1] != "users" {
		t.Errorf("metricsPrefixes = %q", got)
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string // substring of the error; empty means valid
	}{
		{"defaults", nil, ""},
		{"ttl above max-ttl", []string{"-ttl", "2h", "-max-ttl", "1h"}, "must not exceed max-ttl"},
		{"negative snapshot interval", []string{"-snapshot-interval", "-1s"}, "snapshot-interval must not be negative"},
		{"prefix with slash", []string{"-metrics-prefixes", "a/b"}, "must not contain"},
		{"reserved prefix", []string{"-metrics-prefixes", "orders,other"}, "must not contain"},
		{"max-bytes too small", []string{"-max-bytes", "1000"}, "max-bytes per shard"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfig(tc.args)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestSnapshotFileRoundTrip(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	path := filepath.Join(t.TempDir(), "kvcache.snap")

	src, err := cache.New(cache.Options{TTL: time.Hour, CleanupInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	src.Set("a", []byte("1"))
	src.Set("b", []byte("2"))
	saveSnapshot(path, src, logger)

	dst, err := cache.New(cache.Options{TTL: time.Hour, CleanupInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	if n := restoreSnapshot(path, dst, logger); n != 2 {
		t.Fatalf("restored %d entries, want 2", n)
	}
	if v, ok := dst.Get("b"); !ok || string(v) != "2" {
		t.Fatalf("Get(b) = %q, %v", v, ok)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("checkpoint was not retained after restore: %v", err)
	}

	dst.Set("c", []byte("3"))
	saveSnapshot(path, dst, logger)
	restarted, err := cache.New(cache.Options{TTL: time.Hour, CleanupInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	if n := restoreSnapshot(path, restarted, logger); n != 3 {
		t.Fatalf("restored updated checkpoint with %d entries, want 3", n)
	}
	if v, ok := restarted.Get("c"); !ok || string(v) != "3" {
		t.Fatalf("Get(c) = %q, %v", v, ok)
	}
}

func TestCheckpointSnapshotsPeriodically(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	path := filepath.Join(t.TempDir(), "kvcache.snap")
	c, err := cache.New(cache.Options{TTL: time.Hour, CleanupInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Set("checkpointed", []byte("value"))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go checkpointSnapshots(ctx, path, c, logger, 10*time.Millisecond, done)

	deadline := time.NewTimer(2 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer deadline.Stop()
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if info, err := os.Stat(path); err == nil && info.Size() > 0 {
				cancel()
				<-done
				restored, err := cache.New(cache.Options{TTL: time.Hour, CleanupInterval: -1})
				if err != nil {
					t.Fatal(err)
				}
				defer restored.Close()
				if n := restoreSnapshot(path, restored, logger); n != 1 {
					t.Fatalf("restored %d entries, want 1", n)
				}
				if value, ok := restored.Get("checkpointed"); !ok || string(value) != "value" {
					t.Fatalf("Get(checkpointed) = %q, %v", value, ok)
				}
				return
			}
		case <-deadline.C:
			cancel()
			<-done
			t.Fatal("periodic snapshot was not written")
		}
	}
}

func TestRestoreSnapshotToleratesBadFiles(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	dir := t.TempDir()
	c, err := cache.New(cache.Options{TTL: time.Hour, CleanupInterval: -1})
	if err != nil {
		t.Fatal(err)
	}

	if n := restoreSnapshot(filepath.Join(dir, "missing"), c, logger); n != 0 {
		t.Fatalf("missing file restored %d entries", n)
	}

	corrupt := filepath.Join(dir, "corrupt")
	if err := os.WriteFile(corrupt, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := restoreSnapshot(corrupt, c, logger); n != 0 {
		t.Fatalf("corrupt file restored %d entries", n)
	}
}

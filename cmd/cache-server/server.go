package main

import (
	"context"
	"errors"
	"expvar"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/embark/kvcache/internal/cache"
	"github.com/embark/kvcache/internal/httpapi"
)

// run starts the API and admin servers and blocks until a signal or a server error,
// then drains and shuts down.
func run(cfg config) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	c, err := cache.New(cache.Options{
		TTL:             cfg.TTL,
		Shards:          cfg.Shards,
		MaxEntries:      cfg.MaxEntries,
		MaxBytes:        cfg.MaxBytes,
		CleanupInterval: cfg.CleanupInterval,
	})
	if err != nil {
		return err
	}
	defer c.Close()

	restored := 0
	if cfg.SnapshotPath != "" {
		restored = restoreSnapshot(cfg.SnapshotPath, c, logger)
		saveSnapshot(cfg.SnapshotPath, c, logger)
	}

	metrics := httpapi.NewMetrics(cfg.metricsPrefixes()...)
	publishExpvars(cfg, c, metrics)

	var ready atomic.Bool
	servers, listeners, err := listen(cfg, logger, c, metrics, &ready, restored)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var checkpointDone chan struct{}
	if cfg.SnapshotPath != "" && cfg.SnapshotInterval > 0 {
		checkpointDone = make(chan struct{})
		go checkpointSnapshots(ctx, cfg.SnapshotPath, c, logger, cfg.SnapshotInterval, checkpointDone)
	}

	errC := make(chan error, len(servers))
	for i, srv := range servers {
		go func() {
			if err := srv.Serve(listeners[i]); !errors.Is(err, http.ErrServerClosed) {
				errC <- err
			}
		}()
	}
	ready.Store(true)

	logger.Info("cache server started",
		slog.String("version", version),
		slog.String("addr", listeners[0].Addr().String()),
		slog.String("admin_addr", cfg.AdminAddr),
		slog.String("ttl", cfg.TTL.String()),
		slog.Int("shards", cfg.Shards),
		slog.Int("max_entries", cfg.MaxEntries),
		slog.Int64("max_bytes", cfg.MaxBytes),
		slog.String("max_ttl", cfg.MaxTTL.String()),
		slog.String("snapshot_path", cfg.SnapshotPath),
		slog.String("snapshot_interval", cfg.SnapshotInterval.String()),
		slog.Int("gomaxprocs", runtime.GOMAXPROCS(0)))

	if cfg.StatsInterval > 0 {
		go logStats(ctx, logger, c, cfg.StatsInterval)
	}

	var serveErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case serveErr = <-errC:
		logger.Error("server failed", slog.Any("error", serveErr))
	}
	stop() // a second signal now terminates immediately

	shutdown(cfg, logger, servers, &ready, serveErr == nil)
	if checkpointDone != nil {
		<-checkpointDone
	}
	if cfg.SnapshotPath != "" {
		saveSnapshot(cfg.SnapshotPath, c, logger)
	}
	return serveErr
}

// listen binds the API listener and, if configured, the admin listener, and
// builds their servers. Binding up front makes port conflicts fail fast.
func listen(cfg config, logger *slog.Logger, c *cache.Cache, metrics *httpapi.Metrics, ready *atomic.Bool, restored int) ([]*http.Server, []net.Listener, error) {
	errorLog := slog.NewLogLogger(logger.Handler(), slog.LevelWarn)

	api := &http.Server{
		Handler: httpapi.NewHandler(c, httpapi.Config{
			MaxKeyBytes:   cfg.MaxKeyBytes,
			MaxValueBytes: cfg.MaxValueBytes,
			MaxTTL:        cfg.MaxTTL,
			AccessLog:     cfg.AccessLog,
			Logger:        logger,
			Metrics:       metrics,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          errorLog,
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen on %s: %w", cfg.Addr, err)
	}
	if cfg.AdminAddr == "" {
		return []*http.Server{api}, []net.Listener{ln}, nil
	}

	admin := &http.Server{
		Handler:           adminHandler(ready, cfg.Pprof, metricsHandler(c, metrics, restored)),
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          errorLog,
	}
	aln, err := net.Listen("tcp", cfg.AdminAddr)
	if err != nil {
		ln.Close()
		return nil, nil, fmt.Errorf("listen on %s: %w", cfg.AdminAddr, err)
	}
	return []*http.Server{api, admin}, []net.Listener{ln, aln}, nil
}

// shutdown fails readiness, optionally waits DrainDelay so load balancers stop
// routing here, then gracefully stops all servers within ShutdownTimeout.
func shutdown(cfg config, logger *slog.Logger, servers []*http.Server, ready *atomic.Bool, drain bool) {
	ready.Store(false)
	if drain && cfg.DrainDelay > 0 {
		logger.Info("draining", slog.String("delay", cfg.DrainDelay.String()))
		time.Sleep(cfg.DrainDelay)
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(ctx); err != nil {
			logger.Error("graceful shutdown failed", slog.Any("error", err))
		}
	}
	logger.Info("cache server stopped")
}

// publishExpvars exposes build info, config, cache stats and HTTP metrics on /debug/vars.
func publishExpvars(cfg config, c *cache.Cache, metrics *httpapi.Metrics) {
	expvar.Publish("build", expvar.Func(func() any {
		return map[string]string{"version": version, "go": runtime.Version()}
	}))
	expvar.Publish("config", expvar.Func(func() any { return cfg }))
	expvar.Publish("cache", expvar.Func(func() any { return c.Stats() }))
	expvar.Publish("http", expvar.Func(func() any { return metrics.Snapshot() }))
}

// logStats logs a cache stats line every interval until ctx is done.
func logStats(ctx context.Context, logger *slog.Logger, c *cache.Cache, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			st := c.Stats()
			logger.Info("cache stats",
				slog.Int("entries", st.Entries),
				slog.Int64("bytes", st.Bytes),
				slog.Uint64("hits", st.Hits),
				slog.Uint64("misses", st.Misses),
				slog.Uint64("sets", st.Sets),
				slog.Uint64("expired", st.Expired),
				slog.Uint64("evicted", st.Evicted))
		}
	}
}

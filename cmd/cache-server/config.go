package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math/bits"
	"os"
	"strings"
	"time"

	"github.com/embark/kvcache/internal/cache"
	"github.com/embark/kvcache/internal/httpapi"
)

// config holds every runtime setting. It is published on /debug/vars, so it
// must never hold secrets.
type config struct {
	Addr             string        `json:"addr"`
	AdminAddr        string        `json:"admin_addr"`
	TTL              time.Duration `json:"ttl"`
	MaxTTL           time.Duration `json:"max_ttl"`
	Shards           int           `json:"shards"`
	MaxEntries       int           `json:"max_entries"`
	MaxBytes         int64         `json:"max_bytes"`
	CleanupInterval  time.Duration `json:"cleanup_interval"`
	MaxKeyBytes      int           `json:"max_key_bytes"`
	MaxValueBytes    int64         `json:"max_value_bytes"`
	SnapshotPath     string        `json:"snapshot_path"`
	SnapshotInterval time.Duration `json:"snapshot_interval"`
	MetricsPrefixes  string        `json:"metrics_prefixes"`
	AccessLog        bool          `json:"access_log"`
	StatsInterval    time.Duration `json:"stats_interval"`
	DrainDelay       time.Duration `json:"drain_delay"`
	ShutdownTimeout  time.Duration `json:"shutdown_timeout"`
	Pprof            bool          `json:"pprof"`
	LogLevel         slog.Level    `json:"log_level"`
}

// maxMetricPrefixes keeps metrics cardinality low.
const maxMetricPrefixes = 50

// parseConfig builds the config from defaults, then CACHE_* env vars, then flags.
func parseConfig(args []string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("cache-server", flag.ContinueOnError)
	fs.StringVar(&cfg.Addr, "addr", ":8080", "address of the public cache API")
	fs.StringVar(&cfg.AdminAddr, "admin-addr", "127.0.0.1:9090", "address of the admin endpoints (/healthz, /readyz, /metrics, /debug/...); empty disables")
	fs.DurationVar(&cfg.TTL, "ttl", 30*time.Minute, "time an entry lives after it was last written")
	fs.DurationVar(&cfg.MaxTTL, "max-ttl", 24*time.Hour, "largest per-write TTL clients may request with the Cache-TTL header; 0 disables the header")
	fs.IntVar(&cfg.Shards, "shards", cache.DefaultShards, "number of cache shards (rounded up to a power of two)")
	fs.IntVar(&cfg.MaxEntries, "max-entries", 0, "approximate maximum number of entries; 0 means unbounded")
	fs.Int64Var(&cfg.MaxBytes, "max-bytes", 0, "approximate budget for stored keys and values in bytes; 0 means unbounded")
	fs.DurationVar(&cfg.CleanupInterval, "cleanup-interval", cache.DefaultCleanupInterval, "how often expired entries are purged")
	fs.IntVar(&cfg.MaxKeyBytes, "max-key-bytes", httpapi.DefaultMaxKeyBytes, "maximum key length in bytes")
	fs.Int64Var(&cfg.MaxValueBytes, "max-value-bytes", httpapi.DefaultMaxValueBytes, "maximum value size in bytes")
	fs.StringVar(&cfg.SnapshotPath, "snapshot-path", "", "file to save the cache to on shutdown and restore from on startup; empty disables")
	fs.DurationVar(&cfg.SnapshotInterval, "snapshot-interval", 5*time.Minute, "how often to checkpoint the cache while running; 0 disables periodic checkpoints")
	fs.StringVar(&cfg.MetricsPrefixes, "metrics-prefixes", "", "comma-separated key prefixes (text before the first /) to count separately in metrics")
	fs.BoolVar(&cfg.AccessLog, "access-log", false, "log every request (costly under high load)")
	fs.DurationVar(&cfg.StatsInterval, "stats-interval", time.Minute, "how often cache statistics are logged; 0 disables")
	fs.DurationVar(&cfg.DrainDelay, "drain-delay", 5*time.Second, "how long /readyz fails before shutdown starts, so load balancers stop routing to this instance")
	fs.DurationVar(&cfg.ShutdownTimeout, "shutdown-timeout", 15*time.Second, "time allowed for in-flight requests on shutdown")
	fs.BoolVar(&cfg.Pprof, "pprof", true, "serve /debug/pprof on the admin address")
	fs.TextVar(&cfg.LogLevel, "log-level", slog.LevelInfo, "log level: DEBUG, INFO, WARN or ERROR")

	if err := applyEnv(fs); err != nil {
		return cfg, err
	}
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	return cfg, cfg.validate()
}

// applyEnv sets each flag from CACHE_<FLAG> when that variable is present.
func applyEnv(fs *flag.FlagSet) error {
	var errs []error
	fs.VisitAll(func(f *flag.Flag) {
		name := "CACHE_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v, ok := os.LookupEnv(name); ok {
			if err := f.Value.Set(v); err != nil {
				errs = append(errs, fmt.Errorf("invalid %s: %w", name, err))
			}
		}
	})
	return errors.Join(errs...)
}

// validate catches settings that would make the service fail late or silently misbehave.
func (cfg config) validate() error {
	var errs []error

	if cfg.MaxTTL > 0 && cfg.TTL > cfg.MaxTTL {
		errs = append(errs, fmt.Errorf("ttl (%s) must not exceed max-ttl (%s)", cfg.TTL, cfg.MaxTTL))
	}
	if cfg.SnapshotInterval < 0 {
		errs = append(errs, errors.New("snapshot-interval must not be negative"))
	}

	prefixes := cfg.metricsPrefixes()
	if len(prefixes) > maxMetricPrefixes {
		errs = append(errs, fmt.Errorf("metrics-prefixes lists %d prefixes; the limit is %d", len(prefixes), maxMetricPrefixes))
	}
	for _, p := range prefixes {
		if strings.Contains(p, "/") || p == "other" {
			errs = append(errs, fmt.Errorf("metrics prefix %q must not contain / or be \"other\"", p))
		}
	}

	if cfg.MaxBytes > 0 {
		shards := cfg.Shards
		if shards <= 0 {
			shards = cache.DefaultShards
		}
		perShard := cfg.MaxBytes >> bits.Len(uint(shards-1))
		if largest := int64(cfg.MaxKeyBytes) + cfg.MaxValueBytes; perShard < largest {
			errs = append(errs, fmt.Errorf("max-bytes per shard (%d) is smaller than the largest allowed entry (%d): raise -max-bytes or lower -shards or -max-value-bytes", perShard, largest))
		}
	}
	return errors.Join(errs...)
}

// metricsPrefixes returns the key prefixes that get their own metrics.
func (cfg config) metricsPrefixes() []string { return splitList(cfg.MetricsPrefixes) }

// splitList splits a comma-separated list, trimming spaces and dropping empty items.
func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

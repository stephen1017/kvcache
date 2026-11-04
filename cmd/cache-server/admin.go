package main

import (
	"bytes"
	"expvar"
	"fmt"
	"io"
	"net/http"
	"net/http/pprof"
	"runtime"
	"runtime/metrics"
	"sync/atomic"

	"github.com/embark/kvcache/internal/cache"
	"github.com/embark/kvcache/internal/httpapi"
)

// runtimeMetrics maps exported Prometheus names to Go runtime/metrics samples.
var runtimeMetrics = []struct{ name, metric, typ, help string }{
	{"go_goroutines", "/sched/goroutines:goroutines", "gauge", "Live goroutines."},
	{"go_memory_total_bytes", "/memory/classes/total:bytes", "gauge", "Memory mapped by the Go runtime."},
	{"go_memory_released_bytes", "/memory/classes/heap/released:bytes", "gauge", "Mapped memory returned to the OS; total minus released is what GOMEMLIMIT governs."},
	{"go_heap_objects_bytes", "/memory/classes/heap/objects:bytes", "gauge", "Memory occupied by live and not-yet-swept heap objects."},
	{"go_gc_cycles_total", "/gc/cycles/total:gc-cycles", "counter", "Completed GC cycles."},
	{"go_gomemlimit_bytes", "/gc/gomemlimit:bytes", "gauge", "Go runtime soft memory limit (GOMEMLIMIT)."},
}

// adminHandler serves health, readiness, metrics, expvar and (optionally) pprof.
func adminHandler(ready *atomic.Bool, enablePprof bool, metrics http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("GET /metrics", metrics)
	mux.Handle("GET /debug/vars", expvar.Handler())
	if enablePprof {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	return mux
}

// metricsHandler serves cache, HTTP and runtime metrics in the Prometheus text format.
func metricsHandler(c *cache.Cache, m *httpapi.Metrics, restored int) http.Handler {
	samples := make([]metrics.Sample, len(runtimeMetrics))
	for i, rm := range runtimeMetrics {
		samples[i].Name = rm.metric
	}

	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var b bytes.Buffer

		writeMetric(&b, "kvcache_build_info", "gauge", "Build information.",
			fmt.Sprintf("{version=%q,goversion=%q}", version, runtime.Version()), 1)

		st := c.Stats()
		writeMetric(&b, "kvcache_cache_entries", "gauge", "Stored entries, including expired entries not yet purged.", "", uint64(st.Entries))
		writeMetric(&b, "kvcache_cache_bytes", "gauge", "Total size of stored keys and values.", "", uint64(st.Bytes))
		writeMetric(&b, "kvcache_cache_hits_total", "counter", "Lookups that found a live entry.", "", st.Hits)
		writeMetric(&b, "kvcache_cache_misses_total", "counter", "Lookups that found no live entry.", "", st.Misses)
		writeMetric(&b, "kvcache_cache_sets_total", "counter", "Entries written.", "", st.Sets)
		writeMetric(&b, "kvcache_cache_deletes_total", "counter", "Live entries removed by DELETE.", "", st.Deletes)
		writeMetric(&b, "kvcache_cache_expired_total", "counter", "Entries removed because their TTL elapsed.", "", st.Expired)
		writeMetric(&b, "kvcache_cache_evicted_total", "counter", "Entries removed early to respect size limits.", "", st.Evicted)
		writeMetric(&b, "kvcache_snapshot_restored_entries", "gauge", "Entries loaded from the snapshot at startup.", "", uint64(restored))

		m.WritePrometheus(&b)

		samples := append([]metrics.Sample(nil), samples...) // per-request copy; handlers run concurrently
		metrics.Read(samples)
		for i, rm := range runtimeMetrics {
			if samples[i].Value.Kind() == metrics.KindUint64 {
				writeMetric(&b, rm.name, rm.typ, rm.help, "", samples[i].Value.Uint64())
			}
		}

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write(b.Bytes())
	})
}

// writeMetric writes one single-sample metric with its HELP and TYPE lines.
func writeMetric(w io.Writer, name, typ, help, labels string, value uint64) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s%s %d\n", name, help, name, typ, name, labels, value)
}

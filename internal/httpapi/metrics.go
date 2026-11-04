package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// latencyBounds are the upper bounds of the latency histogram buckets.
// Observations above the last bound fall into an overflow bucket.
var latencyBounds = [...]time.Duration{
	50 * time.Microsecond,
	100 * time.Microsecond,
	250 * time.Microsecond,
	500 * time.Microsecond,
	time.Millisecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	time.Second,
}

// Method indexes into Metrics.requests.
const (
	methodGet = iota
	methodHead
	methodPost
	methodDelete
	methodOther
	numMethods
)

var methodNames = [numMethods]string{"GET", "HEAD", "POST", "DELETE", "OTHER"}

// Key operation indexes into Metrics.prefixOps.
const (
	opHit = iota
	opMiss
	opSet
	opDelete
	numOps
)

var opNames = [numOps]string{"hit", "miss", "set", "delete"}

// otherPrefix labels keys whose prefix is not in the configured list.
const otherPrefix = "other"

// Metrics holds lock-free request counters and a server-side latency
// histogram. Render them with Snapshot (JSON/expvar) or WritePrometheus.
type Metrics struct {
	requests  [numMethods][6]atomic.Uint64 // by method and status class (0xx..5xx)
	latency   [len(latencyBounds) + 1]atomic.Uint64
	latencyNs atomic.Uint64
	panics    atomic.Uint64

	// Per-prefix key operations; nil when no prefixes are configured.
	prefixIndex map[string]int // read-only after NewMetrics
	prefixNames []string       // configured prefixes, then otherPrefix
	prefixOps   [][numOps]atomic.Uint64
}

// NewMetrics returns empty request metrics. If prefixes are given, key
// operations are also counted per prefix: the part of the key before the
// first "/". Keys with any other prefix count as "other", which keeps label
// cardinality bounded no matter what keys clients send.
func NewMetrics(prefixes ...string) *Metrics {
	m := &Metrics{}
	if len(prefixes) == 0 {
		return m
	}
	m.prefixIndex = make(map[string]int, len(prefixes))
	for _, p := range prefixes {
		if _, dup := m.prefixIndex[p]; !dup && p != otherPrefix {
			m.prefixIndex[p] = len(m.prefixNames)
			m.prefixNames = append(m.prefixNames, p)
		}
	}
	m.prefixNames = append(m.prefixNames, otherPrefix)
	m.prefixOps = make([][numOps]atomic.Uint64, len(m.prefixNames))
	return m
}

// observeKey counts op against the prefix of key, if prefix metrics are enabled.
func (m *Metrics) observeKey(key string, op int) {
	if m.prefixOps == nil {
		return
	}
	prefix, _, _ := strings.Cut(key, "/")
	idx, ok := m.prefixIndex[prefix]
	if !ok {
		idx = len(m.prefixNames) - 1
	}
	m.prefixOps[idx][op].Add(1)
}

// observe records one completed request.
func (m *Metrics) observe(method string, status int, d time.Duration) {
	mi := methodOther
	switch method {
	case http.MethodGet:
		mi = methodGet
	case http.MethodHead:
		mi = methodHead
	case http.MethodPost:
		mi = methodPost
	case http.MethodDelete:
		mi = methodDelete
	}
	m.requests[mi][min(max(status/100, 0), 5)].Add(1)

	b := len(latencyBounds)
	for i, bound := range latencyBounds {
		if d <= bound {
			b = i
			break
		}
	}
	m.latency[b].Add(1)
	m.latencyNs.Add(uint64(d))
}

// Snapshot returns the current counter values as JSON-friendly maps.
func (m *Metrics) Snapshot() map[string]any {
	requests := make(map[string]map[string]uint64, numMethods)
	var total uint64
	for mi := range numMethods {
		for class := range 6 {
			n := m.requests[mi][class].Load()
			if n == 0 {
				continue
			}
			if requests[methodNames[mi]] == nil {
				requests[methodNames[mi]] = make(map[string]uint64)
			}
			requests[methodNames[mi]][strconv.Itoa(class)+"xx"] = n
			total += n
		}
	}

	// Buckets are cumulative, like Prometheus histograms.
	buckets := make(map[string]uint64, len(m.latency))
	var cum uint64
	for i := range m.latency {
		cum += m.latency[i].Load()
		name := "+Inf"
		if i < len(latencyBounds) {
			name = strconv.FormatInt(latencyBounds[i].Microseconds(), 10) + "us"
		}
		buckets["le_"+name] = cum
	}

	snap := map[string]any{
		"requests":         requests,
		"requests_total":   total,
		"latency_buckets":  buckets,
		"latency_sum_ns":   m.latencyNs.Load(),
		"panics_recovered": m.panics.Load(),
	}
	if m.prefixOps != nil {
		prefixes := make(map[string]map[string]uint64, len(m.prefixNames))
		for i, p := range m.prefixNames {
			ops := make(map[string]uint64, numOps)
			for op := range numOps {
				ops[opNames[op]] = m.prefixOps[i][op].Load()
			}
			prefixes[p] = ops
		}
		snap["key_operations"] = prefixes
	}
	return snap
}

// WritePrometheus writes the metrics in the Prometheus text exposition format.
func (m *Metrics) WritePrometheus(w io.Writer) {
	fmt.Fprintln(w, "# HELP kvcache_http_requests_total HTTP requests by method and status class.")
	fmt.Fprintln(w, "# TYPE kvcache_http_requests_total counter")
	for mi := range numMethods {
		for class := range 6 {
			n := m.requests[mi][class].Load()
			if n == 0 {
				continue
			}
			fmt.Fprintf(w, "kvcache_http_requests_total{method=%q,code=\"%dxx\"} %d\n", methodNames[mi], class, n)
		}
	}

	fmt.Fprintln(w, "# HELP kvcache_http_request_duration_seconds Server-side request handling time.")
	fmt.Fprintln(w, "# TYPE kvcache_http_request_duration_seconds histogram")
	var cum uint64
	for i, bound := range latencyBounds {
		cum += m.latency[i].Load()
		le := strconv.FormatFloat(bound.Seconds(), 'g', -1, 64)
		fmt.Fprintf(w, "kvcache_http_request_duration_seconds_bucket{le=%q} %d\n", le, cum)
	}
	cum += m.latency[len(latencyBounds)].Load()
	fmt.Fprintf(w, "kvcache_http_request_duration_seconds_bucket{le=\"+Inf\"} %d\n", cum)
	fmt.Fprintf(w, "kvcache_http_request_duration_seconds_sum %g\n", float64(m.latencyNs.Load())/1e9)
	fmt.Fprintf(w, "kvcache_http_request_duration_seconds_count %d\n", cum)

	fmt.Fprintln(w, "# HELP kvcache_http_panics_total Handler panics recovered.")
	fmt.Fprintln(w, "# TYPE kvcache_http_panics_total counter")
	fmt.Fprintf(w, "kvcache_http_panics_total %d\n", m.panics.Load())

	if m.prefixOps != nil {
		fmt.Fprintln(w, "# HELP kvcache_key_operations_total Key operations by configured key prefix.")
		fmt.Fprintln(w, "# TYPE kvcache_key_operations_total counter")
		for i, p := range m.prefixNames {
			for op := range numOps {
				fmt.Fprintf(w, "kvcache_key_operations_total{prefix=%q,op=%q} %d\n", p, opNames[op], m.prefixOps[i][op].Load())
			}
		}
	}
}

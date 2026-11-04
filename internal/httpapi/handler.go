// Package httpapi exposes a key/value store over HTTP:
//
//	POST   /<key>  stores the UTF-8 request body under key (204); optional Cache-TTL header
//	GET    /<key>  returns the stored value (200) or 404 if absent
//	DELETE /<key>  removes the key (204) or 404 if absent
//
// It does not authenticate callers: in Kubernetes, the Istio mesh enforces
// mTLS and per-caller authorization before requests reach it.
package httpapi

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Request size limits applied when Config leaves them unset.
const (
	DefaultMaxKeyBytes   = 1024
	DefaultMaxValueBytes = 1 << 20 // 1 MiB
)

// TTLHeader sets a per-write TTL on POST, as a Go duration ("90s", "5m") or whole seconds ("90").
const TTLHeader = "Cache-TTL"

// Store is the storage backend used by the handler.
type Store interface {
	// Get returns the value for key. The returned slice must not be modified.
	Get(key string) ([]byte, bool)
	// Set stores value under key with the default TTL. The store takes ownership of value.
	Set(key string, value []byte)
	// SetWithTTL is like Set with an explicit TTL.
	SetWithTTL(key string, value []byte, ttl time.Duration)
	// Delete removes key and reports whether it existed.
	Delete(key string) bool
}

// Config configures the handler returned by NewHandler.
type Config struct {
	MaxKeyBytes   int           // defaults to DefaultMaxKeyBytes
	MaxValueBytes int64         // defaults to DefaultMaxValueBytes
	MaxTTL        time.Duration // largest TTL accepted in TTLHeader; 0 rejects the header
	AccessLog     bool          // log every request at INFO level
	Logger        *slog.Logger
	Metrics       *Metrics // optional; created if nil
}

// NewHandler returns an instrumented http.Handler serving store.
//
// It deliberately does not use http.ServeMux: every path is a key, and the
// mux's path cleaning and redirects would silently alter keys.
func NewHandler(store Store, cfg Config) http.Handler {
	if cfg.MaxKeyBytes <= 0 {
		cfg.MaxKeyBytes = DefaultMaxKeyBytes
	}
	if cfg.MaxValueBytes <= 0 {
		cfg.MaxValueBytes = DefaultMaxValueBytes
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Metrics == nil {
		cfg.Metrics = NewMetrics()
	}
	h := &handler{
		store:    store,
		maxKey:   cfg.MaxKeyBytes,
		maxValue: cfg.MaxValueBytes,
		maxTTL:   cfg.MaxTTL,
		metrics:  cfg.Metrics,
	}
	return &instrumented{next: h, logger: cfg.Logger, metrics: cfg.Metrics, accessLog: cfg.AccessLog}
}

// handler implements the cache API on top of a Store.
type handler struct {
	store    Store
	maxKey   int
	maxValue int64
	maxTTL   time.Duration
	metrics  *Metrics
}

// ServeHTTP validates the key and dispatches on the method.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/")
	if key == "" {
		http.Error(w, "key must not be empty", http.StatusBadRequest)
		return
	}
	if len(key) > h.maxKey {
		http.Error(w, "key exceeds "+strconv.Itoa(h.maxKey)+" bytes", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		h.get(w, key)
	case http.MethodPost:
		h.post(w, r, key)
	case http.MethodDelete:
		h.del(w, key)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// get writes the value for key, or 404 if it is missing or expired.
func (h *handler) get(w http.ResponseWriter, key string) {
	value, ok := h.store.Get(key)
	if !ok {
		h.metrics.observeKey(key, opMiss)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	h.metrics.observeKey(key, opHit)
	hdr := w.Header()
	hdr.Set("Content-Type", "text/plain; charset=utf-8")
	hdr.Set("Content-Length", strconv.Itoa(len(value)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(value) // nothing useful to do if the client went away
}

// post stores the request body under key after size and UTF-8 checks.
func (h *handler) post(w http.ResponseWriter, r *http.Request, key string) {
	if r.ContentLength > h.maxValue {
		http.Error(w, "value too large", http.StatusRequestEntityTooLarge)
		return
	}
	ttl, err := h.parseTTL(r.Header.Get(TTLHeader))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	value, err := readBody(http.MaxBytesReader(w, r.Body, h.maxValue), r.ContentLength)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "value too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if !utf8.Valid(value) {
		http.Error(w, "value must be valid UTF-8", http.StatusBadRequest)
		return
	}
	if ttl > 0 {
		h.store.SetWithTTL(key, value, ttl)
	} else {
		h.store.Set(key, value)
	}
	h.metrics.observeKey(key, opSet)
	w.WriteHeader(http.StatusNoContent)
}

// del removes key, answering 204 if it existed and 404 otherwise.
func (h *handler) del(w http.ResponseWriter, key string) {
	h.metrics.observeKey(key, opDelete)
	if !h.store.Delete(key) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// parseTTL parses the TTLHeader value; an empty value means the default TTL (0).
func (h *handler) parseTTL(v string) (time.Duration, error) {
	if v == "" {
		return 0, nil
	}
	if h.maxTTL <= 0 {
		return 0, errors.New(TTLHeader + " is not enabled on this server")
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		secs, serr := strconv.ParseInt(v, 10, 64)
		if serr != nil {
			return 0, fmt.Errorf("%s must be a duration like 90s or whole seconds", TTLHeader)
		}
		if maxSecs := int64(h.maxTTL / time.Second); secs > maxSecs {
			secs = maxSecs + 1 // avoids overflow below; still rejected
		}
		d = time.Duration(secs) * time.Second
	}
	if d <= 0 || d > h.maxTTL {
		return 0, fmt.Errorf("%s must be positive and at most %s", TTLHeader, h.maxTTL)
	}
	return d, nil
}

// readBody reads the whole body, allocating exactly once when the length is known.
func readBody(body io.Reader, contentLength int64) ([]byte, error) {
	if contentLength < 0 {
		return io.ReadAll(body)
	}
	buf := make([]byte, contentLength)
	if _, err := io.ReadFull(body, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

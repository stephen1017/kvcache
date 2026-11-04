package httpapi

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// mapStore is a mutex-guarded map implementing Store for handler tests.
type mapStore struct {
	mu   sync.Mutex
	m    map[string][]byte
	ttls map[string]time.Duration
}

// newMapStore returns an empty mapStore.
func newMapStore() *mapStore {
	return &mapStore{m: make(map[string][]byte), ttls: make(map[string]time.Duration)}
}

// Get returns the value for k.
func (s *mapStore) Get(k string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[k]
	return v, ok
}

// Set stores v under k.
func (s *mapStore) Set(k string, v []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
	delete(s.ttls, k)
}

// SetWithTTL stores v under k and records the TTL it was given.
func (s *mapStore) SetWithTTL(k string, v []byte, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
	s.ttls[k] = ttl
}

// Delete removes k and reports whether it existed.
func (s *mapStore) Delete(k string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.m[k]
	delete(s.m, k)
	return ok
}

// panicStore panics on every call, to exercise panic recovery.
type panicStore struct{}

// Get always panics.
func (panicStore) Get(string) ([]byte, bool) { panic("boom") }

// Set always panics.
func (panicStore) Set(string, []byte) { panic("boom") }

// SetWithTTL always panics.
func (panicStore) SetWithTTL(string, []byte, time.Duration) { panic("boom") }

// Delete always panics.
func (panicStore) Delete(string) bool { panic("boom") }

// discardLogger returns a logger that drops all output.
func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// do sends one request through h and returns the recorded response.
func do(t *testing.T, h http.Handler, method, target string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, body))
	return rec
}

func TestPostThenGet(t *testing.T) {
	h := NewHandler(newMapStore(), Config{Logger: discardLogger()})

	if rec := do(t, h, http.MethodGet, "/greeting", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing key: status %d, want 404", rec.Code)
	}

	if rec := do(t, h, http.MethodPost, "/greeting", strings.NewReader("héllo wörld")); rec.Code != http.StatusNoContent {
		t.Fatalf("POST: status %d, want 204", rec.Code)
	}

	rec := do(t, h, http.MethodGet, "/greeting", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "héllo wörld" {
		t.Fatalf("GET: status %d body %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}

	rec = do(t, h, http.MethodHead, "/greeting", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Length") != "13" {
		t.Errorf("HEAD: status %d Content-Length %q", rec.Code, rec.Header().Get("Content-Length"))
	}
}

func TestKeysArePathsVerbatim(t *testing.T) {
	store := newMapStore()
	h := NewHandler(store, Config{Logger: discardLogger()})

	do(t, h, http.MethodPost, "/a/b%20c", strings.NewReader("v"))
	if _, ok := store.Get("a/b c"); !ok {
		t.Fatalf("expected decoded key %q, have %v", "a/b c", store.m)
	}
}

func TestErrors(t *testing.T) {
	h := NewHandler(newMapStore(), Config{Logger: discardLogger(), MaxKeyBytes: 8, MaxValueBytes: 4})

	tests := []struct {
		name   string
		method string
		target string
		body   io.Reader
		want   int
	}{
		{"empty key", http.MethodGet, "/", nil, http.StatusBadRequest},
		{"key too long", http.MethodGet, "/123456789", nil, http.StatusBadRequest},
		{"value too large", http.MethodPost, "/k", strings.NewReader("12345"), http.StatusRequestEntityTooLarge},
		{"value too large, unknown length", http.MethodPost, "/k", io.MultiReader(strings.NewReader("12345")), http.StatusRequestEntityTooLarge},
		{"invalid utf-8", http.MethodPost, "/k", bytes.NewReader([]byte{0xff, 0xfe}), http.StatusBadRequest},
		{"unsupported method", http.MethodPut, "/k", nil, http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if rec := do(t, h, tc.method, tc.target, tc.body); rec.Code != tc.want {
				t.Fatalf("status %d, want %d (body %q)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestPanicIsRecoveredAndCounted(t *testing.T) {
	m := NewMetrics()
	h := NewHandler(panicStore{}, Config{Logger: discardLogger(), Metrics: m})

	if rec := do(t, h, http.MethodGet, "/k", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", rec.Code)
	}
	snap := m.Snapshot()
	if snap["panics_recovered"] != uint64(1) {
		t.Errorf("panics_recovered = %v, want 1", snap["panics_recovered"])
	}
}

func TestMetrics(t *testing.T) {
	m := NewMetrics()
	h := NewHandler(newMapStore(), Config{Logger: discardLogger(), Metrics: m})

	do(t, h, http.MethodPost, "/k", strings.NewReader("v"))
	do(t, h, http.MethodGet, "/k", nil)
	do(t, h, http.MethodGet, "/missing", nil)

	snap := m.Snapshot()
	reqs := snap["requests"].(map[string]map[string]uint64)
	if reqs["POST"]["2xx"] != 1 || reqs["GET"]["2xx"] != 1 || reqs["GET"]["4xx"] != 1 {
		t.Fatalf("requests = %v", reqs)
	}
	if snap["requests_total"] != uint64(3) {
		t.Fatalf("requests_total = %v", snap["requests_total"])
	}
	if b := snap["latency_buckets"].(map[string]uint64); b["le_+Inf"] != 3 {
		t.Fatalf("latency_buckets = %v", b)
	}
}

// BenchmarkHandlerGet measures a GET hit through the full instrumented handler.
func BenchmarkHandlerGet(b *testing.B) {
	store := newMapStore()
	store.Set("key", bytes.Repeat([]byte("x"), 256))
	h := NewHandler(store, Config{Logger: discardLogger()})
	req := httptest.NewRequest(http.MethodGet, "/key", nil)
	b.ReportAllocs()
	for b.Loop() {
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
}

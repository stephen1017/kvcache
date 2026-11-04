package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDelete(t *testing.T) {
	store := newMapStore()
	h := NewHandler(store, Config{Logger: discardLogger()})

	do(t, h, http.MethodPost, "/k", strings.NewReader("v"))
	if rec := do(t, h, http.MethodDelete, "/k", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE existing: status %d, want 204", rec.Code)
	}
	if rec := do(t, h, http.MethodDelete, "/k", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE missing: status %d, want 404", rec.Code)
	}
	if rec := do(t, h, http.MethodGet, "/k", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET after DELETE: status %d, want 404", rec.Code)
	}
}

func TestTTLHeader(t *testing.T) {
	tests := []struct {
		name   string
		maxTTL time.Duration
		header string
		code   int
		ttl    time.Duration // 0 means the default-TTL path
	}{
		{"absent", time.Hour, "", http.StatusNoContent, 0},
		{"duration", time.Hour, "90s", http.StatusNoContent, 90 * time.Second},
		{"seconds", time.Hour, "120", http.StatusNoContent, 2 * time.Minute},
		{"at max", time.Hour, "1h", http.StatusNoContent, time.Hour},
		{"over max", time.Hour, "61m", http.StatusBadRequest, 0},
		{"huge seconds", time.Hour, "99999999999999999", http.StatusBadRequest, 0},
		{"zero", time.Hour, "0", http.StatusBadRequest, 0},
		{"negative", time.Hour, "-5s", http.StatusBadRequest, 0},
		{"garbage", time.Hour, "soon", http.StatusBadRequest, 0},
		{"disabled", 0, "90s", http.StatusBadRequest, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := newMapStore()
			h := NewHandler(store, Config{Logger: discardLogger(), MaxTTL: tc.maxTTL})

			req := httptest.NewRequest(http.MethodPost, "/k", strings.NewReader("v"))
			if tc.header != "" {
				req.Header.Set(TTLHeader, tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.code {
				t.Fatalf("status %d, want %d (body %q)", rec.Code, tc.code, rec.Body.String())
			}
			if got := store.ttls["k"]; got != tc.ttl {
				t.Fatalf("stored TTL %v, want %v", got, tc.ttl)
			}
		})
	}
}

func TestPrefixMetrics(t *testing.T) {
	m := NewMetrics("orders", "users", "orders", "other")
	h := NewHandler(newMapStore(), Config{Logger: discardLogger(), Metrics: m})

	do(t, h, http.MethodPost, "/orders/1", strings.NewReader("v"))
	do(t, h, http.MethodGet, "/orders/1", nil)
	do(t, h, http.MethodGet, "/orders/2", nil)
	do(t, h, http.MethodGet, "/users", nil)
	do(t, h, http.MethodDelete, "/sessions/9", nil)

	ops := m.Snapshot()["key_operations"].(map[string]map[string]uint64)
	if len(ops) != 3 {
		t.Fatalf("prefixes = %v, want orders, users, other", ops)
	}
	want := map[string]map[string]uint64{
		"orders": {"set": 1, "hit": 1, "miss": 1, "delete": 0},
		"users":  {"set": 0, "hit": 0, "miss": 1, "delete": 0},
		"other":  {"set": 0, "hit": 0, "miss": 0, "delete": 1},
	}
	for p, w := range want {
		for op, n := range w {
			if ops[p][op] != n {
				t.Errorf("%s/%s = %d, want %d", p, op, ops[p][op], n)
			}
		}
	}

	var b strings.Builder
	m.WritePrometheus(&b)
	if !strings.Contains(b.String(), `kvcache_key_operations_total{prefix="orders",op="hit"} 1`) {
		t.Errorf("Prometheus output missing prefix metric:\n%s", b.String())
	}
}

func TestPrefixMetricsDisabledByDefault(t *testing.T) {
	m := NewMetrics()
	h := NewHandler(newMapStore(), Config{Logger: discardLogger(), Metrics: m})
	do(t, h, http.MethodGet, "/orders/1", nil)

	if _, ok := m.Snapshot()["key_operations"]; ok {
		t.Fatal("key_operations present without configured prefixes")
	}
}

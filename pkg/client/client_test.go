package client

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/embark/kvcache/internal/cache"
	"github.com/embark/kvcache/internal/httpapi"
)

// newNode starts a real kvcache handler on an httptest server and returns its URL.
func newNode(t *testing.T) string {
	t.Helper()
	c, err := cache.New(cache.Options{TTL: time.Hour, CleanupInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	srv := httptest.NewServer(httpapi.NewHandler(c, httpapi.Config{
		MaxTTL: 24 * time.Hour,
		Logger: slog.New(slog.DiscardHandler),
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	c, err := New([]string{newNode(t), newNode(t), newNode(t)})
	if err != nil {
		t.Fatal(err)
	}

	if _, ok, err := c.Get(ctx, "missing"); ok || err != nil {
		t.Fatalf("Get(missing) = %v, %v; want a miss without error", ok, err)
	}

	for _, key := range []string{"plain", "with/slash", "spaces and ünicode", "100%"} {
		if err := c.Set(ctx, key, []byte("v:"+key), time.Minute); err != nil {
			t.Fatalf("Set(%q): %v", key, err)
		}
		v, ok, err := c.Get(ctx, key)
		if err != nil || !ok || string(v) != "v:"+key {
			t.Fatalf("Get(%q) = %q, %v, %v", key, v, ok, err)
		}
	}

	if existed, err := c.Delete(ctx, "plain"); !existed || err != nil {
		t.Fatalf("Delete(plain) = %v, %v", existed, err)
	}
	if existed, err := c.Delete(ctx, "plain"); existed || err != nil {
		t.Fatalf("second Delete(plain) = %v, %v", existed, err)
	}
}

func TestServerErrorsAreReported(t *testing.T) {
	c, _ := New([]string{newNode(t)})
	err := c.Set(context.Background(), "k", []byte{0xff}, 0) // invalid UTF-8
	if err == nil {
		t.Fatal("Set(invalid UTF-8) succeeded, want a 400 error")
	}
}

func TestNewValidatesEndpoints(t *testing.T) {
	for _, eps := range [][]string{nil, {"not a url"}, {"ftp://x"}, {"http://a", "http://a/"}} {
		if _, err := New(eps); err == nil {
			t.Errorf("New(%q) succeeded, want error", eps)
		}
	}
}

func TestShardingIsBalancedAndStable(t *testing.T) {
	nodes := []string{"http://kvcache-0:8080", "http://kvcache-1:8080", "http://kvcache-2:8080", "http://kvcache-3:8080"}
	four, _ := New(nodes)
	reordered, _ := New([]string{nodes[2], nodes[0], nodes[3], nodes[1]})
	three, _ := New(nodes[:3])

	const keys = 20000
	counts := map[string]int{}
	moved := 0
	for i := range keys {
		k := "key-" + strconv.Itoa(i)
		owner := four.Node(k)
		counts[owner]++
		if reordered.Node(k) != owner {
			t.Fatalf("endpoint order changed the owner of %q", k)
		}
		// Removing kvcache-3 may only move keys that kvcache-3 owned.
		if after := three.Node(k); after != owner {
			if owner != nodes[3] {
				t.Fatalf("%q moved from %s to %s although its node stayed", k, owner, after)
			}
			moved++
		}
	}
	for n, c := range counts {
		if share := float64(c) / keys; share < 0.22 || share > 0.28 {
			t.Errorf("%s owns %.1f%% of keys, want about 25%%", n, share*100)
		}
	}
	if moved != counts[nodes[3]] {
		t.Errorf("moved %d keys, want exactly the %d owned by the removed node", moved, counts[nodes[3]])
	}
}

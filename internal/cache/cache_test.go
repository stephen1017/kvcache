package cache

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a manually advanced clock for deterministic TTL tests.
type fakeClock struct{ ns atomic.Int64 }

// newFakeClock returns a clock set to a fixed date.
func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	return c
}

// Now returns the current fake time.
func (c *fakeClock) Now() time.Time { return time.Unix(0, c.ns.Load()) }

// Advance moves the fake time forward by d.
func (c *fakeClock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

// newTestCache returns a cache on a fake clock with the janitor disabled.
func newTestCache(t testing.TB, opts Options) (*Cache, *fakeClock) {
	t.Helper()
	clock := newFakeClock()
	if opts.TTL == 0 {
		opts.TTL = 30 * time.Minute
	}
	if opts.CleanupInterval == 0 {
		opts.CleanupInterval = -1 // tests drive purging explicitly
	}
	opts.Now = clock.Now
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, clock
}

func TestNewValidatesOptions(t *testing.T) {
	if _, err := New(Options{}); !errors.Is(err, ErrInvalidTTL) {
		t.Errorf("zero TTL: got %v, want %v", err, ErrInvalidTTL)
	}
	if _, err := New(Options{TTL: time.Second, MaxEntries: -1}); !errors.Is(err, ErrInvalidMaxEntries) {
		t.Errorf("negative MaxEntries: got %v, want %v", err, ErrInvalidMaxEntries)
	}
	if _, err := New(Options{TTL: time.Second, MaxBytes: -1}); !errors.Is(err, ErrInvalidMaxBytes) {
		t.Errorf("negative MaxBytes: got %v, want %v", err, ErrInvalidMaxBytes)
	}
}

func TestShardCountRoundedToPowerOfTwo(t *testing.T) {
	for _, tc := range []struct{ in, want int }{{0, DefaultShards}, {1, 1}, {3, 4}, {16, 16}, {17, 32}} {
		c, _ := newTestCache(t, Options{Shards: tc.in})
		if got := len(c.shards); got != tc.want {
			t.Errorf("Shards=%d: got %d shards, want %d", tc.in, got, tc.want)
		}
	}
}

func TestGetSet(t *testing.T) {
	c, _ := newTestCache(t, Options{})

	if _, ok := c.Get("missing"); ok {
		t.Fatal("Get on empty cache reported a hit")
	}

	c.Set("k", []byte("v1"))
	if v, ok := c.Get("k"); !ok || string(v) != "v1" {
		t.Fatalf("Get = %q, %v; want v1, true", v, ok)
	}

	c.Set("k", []byte("v22"))
	if v, ok := c.Get("k"); !ok || string(v) != "v22" {
		t.Fatalf("Get after overwrite = %q, %v; want v22, true", v, ok)
	}

	c.Set("empty", []byte{})
	if v, ok := c.Get("empty"); !ok || len(v) != 0 {
		t.Fatalf("Get empty value = %q, %v; want \"\", true", v, ok)
	}

	st := c.Stats()
	want := Stats{Entries: 2, Bytes: int64(len("k") + len("v22") + len("empty")), Hits: 3, Misses: 1, Sets: 3}
	if st != want {
		t.Fatalf("Stats = %+v, want %+v", st, want)
	}
}

func TestExpiry(t *testing.T) {
	c, clock := newTestCache(t, Options{TTL: time.Minute})

	c.Set("k", []byte("v"))
	clock.Advance(time.Minute - time.Nanosecond)
	if _, ok := c.Get("k"); !ok {
		t.Fatal("entry expired before its TTL")
	}
	clock.Advance(time.Nanosecond)
	if _, ok := c.Get("k"); ok {
		t.Fatal("entry still readable after its TTL")
	}
}

func TestSetResetsTTL(t *testing.T) {
	c, clock := newTestCache(t, Options{TTL: time.Minute})

	c.Set("k", []byte("v"))
	clock.Advance(45 * time.Second)
	c.Set("k", []byte("v"))
	clock.Advance(45 * time.Second)
	if _, ok := c.Get("k"); !ok {
		t.Fatal("rewrite did not reset the TTL")
	}
}

func TestPurgeExpired(t *testing.T) {
	c, clock := newTestCache(t, Options{TTL: time.Minute, Shards: 4})

	for i := range 10 {
		c.Set("old"+strconv.Itoa(i), []byte("v"))
	}
	clock.Advance(30 * time.Second)
	for i := range 5 {
		c.Set("new"+strconv.Itoa(i), []byte("v"))
	}
	clock.Advance(30 * time.Second)

	if n := c.purgeExpired(); n != 10 {
		t.Fatalf("purgeExpired removed %d, want 10", n)
	}
	st := c.Stats()
	if st.Entries != 5 || st.Expired != 10 || st.Bytes != 5*int64(len("new0v")) {
		t.Fatalf("Stats after purge = %+v", st)
	}
}

func TestJanitorPurgesInBackground(t *testing.T) {
	c, err := New(Options{TTL: time.Millisecond, CleanupInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	c.Set("k", []byte("v"))
	deadline := time.Now().Add(2 * time.Second)
	for c.Stats().Entries != 0 {
		if time.Now().After(deadline) {
			t.Fatal("janitor did not purge the expired entry")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestMaxEntriesEvictsOldest(t *testing.T) {
	c, clock := newTestCache(t, Options{Shards: 1, MaxEntries: 3})

	for _, k := range []string{"a", "b", "c"} {
		c.Set(k, []byte("v"))
		clock.Advance(time.Second)
	}
	c.Set("d", []byte("v"))

	if _, ok := c.Get("a"); ok {
		t.Error("oldest entry was not evicted")
	}
	for _, k := range []string{"b", "c", "d"} {
		if _, ok := c.Get(k); !ok {
			t.Errorf("entry %q was unexpectedly evicted", k)
		}
	}
	if st := c.Stats(); st.Entries != 3 || st.Evicted != 1 {
		t.Fatalf("Stats = %+v, want 3 entries and 1 eviction", st)
	}

	// Overwriting an existing key must not evict anything.
	c.Set("d", []byte("v2"))
	if st := c.Stats(); st.Entries != 3 || st.Evicted != 1 {
		t.Fatalf("overwrite evicted an entry: %+v", st)
	}
}

func TestMaxEntriesPrefersExpired(t *testing.T) {
	c, clock := newTestCache(t, Options{Shards: 1, MaxEntries: 2, TTL: time.Minute})

	c.Set("a", []byte("v"))
	c.Set("b", []byte("v"))
	clock.Advance(2 * time.Minute)
	c.Set("c", []byte("v"))

	if st := c.Stats(); st.Evicted != 0 || st.Expired != 1 {
		t.Fatalf("Stats = %+v, want the expired entry to be reclaimed rather than evicted", st)
	}
}

func TestMaxBytesEvictsOldest(t *testing.T) {
	// Each entry is 1-byte key + 9-byte value = 10 bytes; the budget fits three.
	c, clock := newTestCache(t, Options{Shards: 1, MaxBytes: 30})
	value := []byte("123456789")

	for _, k := range []string{"a", "b", "c"} {
		c.Set(k, value)
		clock.Advance(time.Second)
	}
	if st := c.Stats(); st.Bytes != 30 || st.Evicted != 0 {
		t.Fatalf("Stats = %+v, want 30 bytes and no evictions", st)
	}

	c.Set("d", value)
	if _, ok := c.Get("a"); ok {
		t.Error("oldest entry was not evicted")
	}
	if st := c.Stats(); st.Bytes != 30 || st.Entries != 3 || st.Evicted != 1 {
		t.Fatalf("Stats = %+v, want 30 bytes, 3 entries, 1 eviction", st)
	}

	// A larger value for an existing key evicts others to make room: 21 bytes leaves room for nothing else.
	c.Set("d", []byte("12345678901234567890"))
	if st := c.Stats(); st.Bytes != 21 || st.Entries != 1 || st.Evicted != 3 {
		t.Fatalf("Stats = %+v, want 21 bytes, 1 entry, 3 evictions", st)
	}
	if v, ok := c.Get("d"); !ok || len(v) != 20 {
		t.Fatalf("Get(d) = %q, %v", v, ok)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	c, err := New(Options{TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	c.Close()
}

func TestConcurrentAccess(t *testing.T) {
	c, err := New(Options{TTL: time.Minute, Shards: 8, MaxEntries: 512, CleanupInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 5000 {
				key := strconv.Itoa((g*7 + i) % 1000)
				if i%5 == 0 {
					c.Set(key, []byte(key))
				} else if v, ok := c.Get(key); ok && string(v) != key {
					t.Errorf("Get(%q) = %q", key, v)
					return
				}
			}
		}()
	}
	wg.Wait()

	st := c.Stats()
	if st.Hits+st.Misses != 16*4000 || st.Sets != 16*1000 {
		t.Fatalf("unexpected counters: %+v", st)
	}
	if st.Entries > 512 {
		t.Fatalf("Entries = %d exceeds MaxEntries", st.Entries)
	}
}

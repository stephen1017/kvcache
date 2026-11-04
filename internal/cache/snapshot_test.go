package cache

import (
	"bytes"
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestSetWithTTL(t *testing.T) {
	c, clock := newTestCache(t, Options{TTL: time.Hour})

	c.SetWithTTL("short", []byte("v"), time.Minute)
	c.SetWithTTL("default", []byte("v"), 0)
	clock.Advance(time.Minute)

	if _, ok := c.Get("short"); ok {
		t.Error("entry outlived its per-write TTL")
	}
	if _, ok := c.Get("default"); !ok {
		t.Error("ttl <= 0 did not fall back to the default TTL")
	}
	if st := c.Stats(); st.Sets != 2 {
		t.Errorf("Sets = %d, want 2", st.Sets)
	}
}

func TestDelete(t *testing.T) {
	c, clock := newTestCache(t, Options{TTL: time.Minute})

	c.Set("k", []byte("value"))
	if !c.Delete("k") {
		t.Fatal("Delete of a live key reported false")
	}
	if _, ok := c.Get("k"); ok {
		t.Fatal("key still readable after Delete")
	}
	if c.Delete("k") {
		t.Fatal("second Delete reported true")
	}

	c.Set("old", []byte("v"))
	clock.Advance(time.Minute)
	if c.Delete("old") {
		t.Fatal("Delete of an expired key reported true")
	}

	if st := c.Stats(); st.Entries != 0 || st.Bytes != 0 || st.Deletes != 1 || st.Expired != 1 {
		t.Fatalf("Stats = %+v, want empty cache, 1 delete, 1 expired", st)
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	src, clock := newTestCache(t, Options{TTL: time.Hour, Shards: 4})
	for i := range 100 {
		src.Set("k"+strconv.Itoa(i), []byte("v"+strconv.Itoa(i)))
	}
	src.SetWithTTL("expiring", []byte("v"), time.Minute)
	src.Set("empty", []byte{})

	var buf bytes.Buffer
	n, err := src.Snapshot(&buf)
	if err != nil || n != 102 {
		t.Fatalf("Snapshot = %d, %v; want 102, nil", n, err)
	}

	// Restore later on a cache sharing the clock: "expiring" is gone, the rest keep their deadline.
	clock.Advance(30 * time.Minute)
	dst, err := New(Options{TTL: time.Hour, Shards: 8, CleanupInterval: -1, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	n, err = dst.Restore(&buf)
	if err != nil || n != 101 {
		t.Fatalf("Restore = %d, %v; want 101, nil", n, err)
	}
	if v, ok := dst.Get("k42"); !ok || string(v) != "v42" {
		t.Fatalf("Get(k42) = %q, %v", v, ok)
	}
	if v, ok := dst.Get("empty"); !ok || len(v) != 0 {
		t.Fatalf("Get(empty) = %q, %v", v, ok)
	}
	if _, ok := dst.Get("expiring"); ok {
		t.Fatal("restored an entry that expired while the cache was down")
	}

	clock.Advance(30 * time.Minute)
	if _, ok := dst.Get("k42"); ok {
		t.Fatal("restored entry did not keep its original expiry")
	}
	if st := dst.Stats(); st.Sets != 0 {
		t.Fatalf("Restore counted %d sets, want 0", st.Sets)
	}
}

func TestRestoreRejectsBadInput(t *testing.T) {
	src, _ := newTestCache(t, Options{})
	src.Set("key", []byte("value"))
	var buf bytes.Buffer
	if _, err := src.Snapshot(&buf); err != nil {
		t.Fatal(err)
	}
	good := buf.Bytes()

	corrupt := bytes.Clone(good)
	corrupt[len(snapshotMagic)+3] ^= 0xff

	tests := map[string][]byte{
		"empty":     nil,
		"foreign":   []byte("not a snapshot at all"),
		"truncated": good[:len(good)-2],
		"corrupt":   corrupt,
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			dst, _ := newTestCache(t, Options{})
			if _, err := dst.Restore(bytes.NewReader(input)); !errors.Is(err, ErrBadSnapshot) {
				t.Fatalf("Restore error = %v, want ErrBadSnapshot", err)
			}
			if st := dst.Stats(); st.Entries != 0 {
				t.Fatalf("failed Restore left %d entries", st.Entries)
			}
		})
	}
}

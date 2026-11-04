// Package cache implements a sharded, concurrency-safe, in-memory key/value
// store in which every entry expires a fixed duration after it was last written.
//
// The key space is split across a power-of-two number of shards, each guarded
// by its own sync.RWMutex. Reads take a shared lock, so a read-heavy workload
// scales across cores; writes only contend with operations on the same shard.
//
// Expired entries are never returned. They are physically removed by a
// background janitor, or earlier when a bounded shard needs room.
package cache

import (
	"errors"
	"hash/maphash"
	"math/bits"
	"sync"
	"time"
)

const (
	// DefaultShards is used when Options.Shards is not set.
	DefaultShards = 256
	// DefaultCleanupInterval is used when Options.CleanupInterval is not set.
	DefaultCleanupInterval = time.Minute

	// evictionSamples is how many entries are inspected to pick an eviction victim.
	evictionSamples = 5
)

// Errors returned by New for invalid Options.
var (
	ErrInvalidTTL        = errors.New("cache: TTL must be positive")
	ErrInvalidMaxEntries = errors.New("cache: MaxEntries must not be negative")
	ErrInvalidMaxBytes   = errors.New("cache: MaxBytes must not be negative")
)

// Options configures a Cache.
type Options struct {
	// TTL is how long an entry lives after the last write, unless the
	// write passes its own TTL to SetWithTTL. Required.
	TTL time.Duration

	// Shards is the number of independently locked partitions. It is rounded
	// up to a power of two. Defaults to DefaultShards.
	Shards int

	// MaxEntries bounds the number of stored entries. The bound is enforced
	// per shard (MaxEntries/Shards each), so it is approximate. When a shard
	// is full, the entry closest to expiry among a small random sample is
	// evicted. Zero means unbounded.
	MaxEntries int

	// MaxBytes bounds the total size of keys and values, excluding Go's own
	// per-entry overhead. Like MaxEntries it is enforced per shard
	// (MaxBytes/Shards each) using the same eviction policy. Zero means
	// unbounded.
	MaxBytes int64

	// CleanupInterval is how often expired entries are purged in the
	// background. Defaults to DefaultCleanupInterval; negative disables it.
	CleanupInterval time.Duration

	// Now overrides the clock. Intended for tests.
	Now func() time.Time
}

// Stats is a point-in-time snapshot of cache counters.
type Stats struct {
	// Entries includes expired entries that have not been purged yet.
	Entries int    `json:"entries"`
	Bytes   int64  `json:"bytes"` // sum of key and value lengths
	Hits    uint64 `json:"hits"`
	Misses  uint64 `json:"misses"`
	Sets    uint64 `json:"sets"`
	Deletes uint64 `json:"deletes"` // live entries removed by Delete
	Expired uint64 `json:"expired"` // removed because their TTL elapsed
	Evicted uint64 `json:"evicted"` // removed early to respect MaxEntries or MaxBytes
}

// Cache is a concurrency-safe in-memory key/value store. Create it with New
// and release its background goroutine with Close.
type Cache struct {
	shards           []shard
	mask             uint64
	seed             maphash.Seed
	ttl              int64 // nanoseconds
	maxPerShard      int
	maxBytesPerShard int64
	now              func() time.Time

	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// New returns a Cache configured by opts.
func New(opts Options) (*Cache, error) {
	if opts.TTL <= 0 {
		return nil, ErrInvalidTTL
	}
	if opts.MaxEntries < 0 {
		return nil, ErrInvalidMaxEntries
	}
	if opts.MaxBytes < 0 {
		return nil, ErrInvalidMaxBytes
	}

	n := opts.Shards
	if n <= 0 {
		n = DefaultShards
	}
	n = 1 << bits.Len(uint(n-1))

	now := opts.Now
	if now == nil {
		now = time.Now
	}

	c := &Cache{
		shards: make([]shard, n),
		mask:   uint64(n - 1),
		seed:   maphash.MakeSeed(),
		ttl:    int64(opts.TTL),
		now:    now,
	}
	if opts.MaxEntries > 0 {
		c.maxPerShard = max(1, (opts.MaxEntries+n-1)/n)
	}
	if opts.MaxBytes > 0 {
		c.maxBytesPerShard = max(1, (opts.MaxBytes+int64(n)-1)/int64(n))
	}
	for i := range c.shards {
		c.shards[i].items = make(map[string]entry)
	}

	interval := opts.CleanupInterval
	if interval == 0 {
		interval = DefaultCleanupInterval
	}
	if interval > 0 {
		c.stop = make(chan struct{})
		c.done = make(chan struct{})
		go c.janitor(interval)
	}
	return c, nil
}

// Get returns the value stored under key, if present and not expired.
// The returned slice is shared with the cache and must not be modified.
func (c *Cache) Get(key string) ([]byte, bool) {
	now := c.now().UnixNano()
	s := c.shardFor(key)

	s.mu.RLock()
	e, ok := s.items[key]
	s.mu.RUnlock()

	if !ok || e.expiresAt <= now {
		s.misses.Add(1)
		return nil, false
	}
	s.hits.Add(1)
	return e.value, true
}

// Set stores value under key with the default TTL, replacing any previous
// value. The cache retains value; the caller must not modify it afterwards.
func (c *Cache) Set(key string, value []byte) {
	now := c.now().UnixNano()
	s := c.shardFor(key)
	c.store(s, key, value, now+c.ttl, now)
	s.sets.Add(1)
}

// SetWithTTL is like Set but expires the entry after ttl. A ttl <= 0 uses the default.
func (c *Cache) SetWithTTL(key string, value []byte, ttl time.Duration) {
	if ttl <= 0 {
		c.Set(key, value)
		return
	}
	now := c.now().UnixNano()
	s := c.shardFor(key)
	c.store(s, key, value, now+int64(ttl), now)
	s.sets.Add(1)
}

// Delete removes key and reports whether a live entry was removed.
func (c *Cache) Delete(key string) bool {
	now := c.now().UnixNano()
	s := c.shardFor(key)

	s.mu.Lock()
	e, ok := s.items[key]
	if ok {
		s.removeLocked(key, e)
	}
	s.mu.Unlock()

	switch {
	case ok && e.expiresAt > now:
		s.deletes.Add(1)
		return true
	case ok:
		s.expired.Add(1)
	}
	return false
}

// store inserts an entry into s with an absolute expiry, evicting to respect limits.
func (c *Cache) store(s *shard, key string, value []byte, expiresAt, now int64) {
	e := entry{value: value, expiresAt: expiresAt}

	s.mu.Lock()
	if old, ok := s.items[key]; ok {
		if c.bounded() {
			// Remove it so eviction below cannot pick it and double-count its size.
			s.removeLocked(key, old)
		} else {
			s.bytes -= old.size(key)
		}
	}
	for c.bounded() && len(s.items) > 0 && c.overLimitLocked(s, e.size(key)) {
		s.evictLocked(now)
	}
	s.items[key] = e
	s.bytes += e.size(key)
	s.mu.Unlock()
}

// Stats returns a snapshot of the cache counters.
func (c *Cache) Stats() Stats {
	var st Stats
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.RLock()
		st.Entries += len(s.items)
		st.Bytes += s.bytes
		s.mu.RUnlock()

		st.Hits += s.hits.Load()
		st.Misses += s.misses.Load()
		st.Sets += s.sets.Load()
		st.Deletes += s.deletes.Load()
		st.Expired += s.expired.Load()
		st.Evicted += s.evicted.Load()
	}
	return st
}

// Close stops the background janitor. It is safe to call more than once.
// The cache remains usable, but expired entries are no longer purged.
func (c *Cache) Close() {
	c.closeOnce.Do(func() {
		if c.stop != nil {
			close(c.stop)
			<-c.done
		}
	})
}

// bounded reports whether any size limit is configured.
func (c *Cache) bounded() bool { return c.maxPerShard > 0 || c.maxBytesPerShard > 0 }

// overLimitLocked reports whether adding an entry of the given size to s would
// exceed a limit. s.mu must be held.
func (c *Cache) overLimitLocked(s *shard, size int64) bool {
	return (c.maxPerShard > 0 && len(s.items) >= c.maxPerShard) ||
		(c.maxBytesPerShard > 0 && s.bytes+size > c.maxBytesPerShard)
}

// shardFor returns the shard that owns key.
func (c *Cache) shardFor(key string) *shard {
	return &c.shards[maphash.String(c.seed, key)&c.mask]
}

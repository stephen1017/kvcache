package cache

import (
	"sync"
	"sync/atomic"
)

// entry is a stored value with its absolute expiry time.
type entry struct {
	value     []byte
	expiresAt int64 // unix nanoseconds
}

// size returns the bytes an entry accounts for: key plus value length.
func (e entry) size(key string) int64 { return int64(len(key) + len(e.value)) }

// shard is one independently locked partition of the key space.
type shard struct {
	mu    sync.RWMutex
	items map[string]entry
	bytes int64 // guarded by mu

	hits, misses, sets, deletes, expired, evicted atomic.Uint64

	_ [64]byte // keep hot fields of adjacent shards on separate cache lines
}

// evictLocked removes one entry, preferring the one closest to expiry among a
// small sample. With a single TTL this approximates evicting the least
// recently written entry. s.mu must be held for writing.
func (s *shard) evictLocked(now int64) {
	var (
		victim  string
		ve      entry
		found   bool
		sampled int
	)
	for k, e := range s.items { // map iteration starts at a random position
		if !found || e.expiresAt < ve.expiresAt {
			victim, ve, found = k, e, true
		}
		sampled++
		if sampled == evictionSamples || ve.expiresAt <= now {
			break
		}
	}
	if !found {
		return
	}
	s.removeLocked(victim, ve)
	if ve.expiresAt <= now {
		s.expired.Add(1)
	} else {
		s.evicted.Add(1)
	}
}

// removeLocked deletes key and updates the byte count. s.mu must be held for writing.
func (s *shard) removeLocked(key string, e entry) {
	delete(s.items, key)
	s.bytes -= e.size(key)
}

package cache

import "time"

// janitor purges expired entries every interval until Close is called.
func (c *Cache) janitor(interval time.Duration) {
	defer close(c.done)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
			c.purgeExpired()
		}
	}
}

// purgeExpired removes expired entries and returns how many were removed.
// Each shard is scanned under a read lock so readers are not blocked; the
// write lock is only taken to delete the entries found.
func (c *Cache) purgeExpired() int {
	now := c.now().UnixNano()
	removed := 0
	var candidates []string
	for i := range c.shards {
		s := &c.shards[i]

		candidates = candidates[:0]
		s.mu.RLock()
		for k, e := range s.items {
			if e.expiresAt <= now {
				candidates = append(candidates, k)
			}
		}
		s.mu.RUnlock()
		if len(candidates) == 0 {
			continue
		}

		n := 0
		s.mu.Lock()
		for _, k := range candidates {
			// Re-check: the key may have been rewritten since the scan.
			if e, ok := s.items[k]; ok && e.expiresAt <= now {
				s.removeLocked(k, e)
				n++
			}
		}
		s.mu.Unlock()

		s.expired.Add(uint64(n))
		removed += n
	}
	return removed
}

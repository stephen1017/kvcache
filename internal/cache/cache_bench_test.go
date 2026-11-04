package cache

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

const benchKeys = 1 << 16

// benchKeySet returns benchKeys distinct keys.
func benchKeySet() []string {
	keys := make([]string, benchKeys)
	for i := range keys {
		keys[i] = "key-" + strconv.Itoa(i)
	}
	return keys
}

// newBenchCache returns a cache with every key already set to value.
func newBenchCache(b *testing.B, shards int, keys []string, value []byte) *Cache {
	b.Helper()
	c, err := New(Options{TTL: 30 * time.Minute, Shards: shards})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(c.Close)
	for _, k := range keys {
		c.Set(k, value)
	}
	return c
}

// BenchmarkGet measures parallel reads of existing keys.
func BenchmarkGet(b *testing.B) {
	keys := benchKeySet()
	c := newBenchCache(b, DefaultShards, keys, make([]byte, 256))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		r := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
		for pb.Next() {
			c.Get(keys[r.IntN(benchKeys)])
		}
	})
}

// BenchmarkSet measures parallel overwrites of existing keys.
func BenchmarkSet(b *testing.B) {
	keys := benchKeySet()
	value := make([]byte, 256)
	c := newBenchCache(b, DefaultShards, keys, value)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		r := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
		for pb.Next() {
			c.Set(keys[r.IntN(benchKeys)], value)
		}
	})
}

// BenchmarkMixed models the expected 80/20 read/write ratio and shows how the
// shard count affects throughput under parallel load.
func BenchmarkMixed(b *testing.B) {
	keys := benchKeySet()
	value := make([]byte, 256)
	for _, shards := range []int{1, 16, 256} {
		b.Run(fmt.Sprintf("shards=%d", shards), func(b *testing.B) {
			c := newBenchCache(b, shards, keys, value)
			var seed atomic.Uint64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				r := rand.New(rand.NewPCG(seed.Add(1), 0))
				for pb.Next() {
					k := keys[r.IntN(benchKeys)]
					if r.IntN(10) < 8 {
						c.Get(k)
					} else {
						c.Set(k, value)
					}
				}
			})
		})
	}
}

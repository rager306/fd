package cache

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLocalCache_CloseIsIdempotent(t *testing.T) {
	c := NewLocalCache(1000, time.Millisecond)
	if err := c.Close(); err != nil {
		t.Fatalf("first Close returned error: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close returned error: %v", err)
	}
}

func TestLocalCacheFlushRemovesAllEntries(t *testing.T) {
	c := NewLocalCache(1000, time.Minute)
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	}()
	ctx := context.Background()
	ka := TextDigest("a")
	kb := TextDigest("b")
	c.Set(ctx, ka, []float32{1}, time.Minute)
	c.Set(ctx, kb, []float32{2}, time.Minute)
	if c.currentSize() != 2 {
		t.Fatalf("size before flush = %d, want 2", c.currentSize())
	}
	c.Flush(ctx)
	if c.currentSize() != 0 {
		t.Fatalf("size after flush = %d, want 0", c.currentSize())
	}
	if _, ok := c.Get(ctx, ka); ok {
		t.Fatal("key a survived flush")
	}
}

func TestLocalCacheSizeReportsCurrentEntries(t *testing.T) {
	c := NewLocalCache(1000, time.Minute)
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	}()
	ctx := context.Background()
	c.Set(ctx, TextDigest("a"), []float32{1}, time.Minute)
	c.Set(ctx, TextDigest("b"), []float32{2}, time.Minute)
	if got := c.Size(); got != 2 {
		t.Fatalf("Size = %d, want 2", got)
	}
}

func TestLocalCache_ConcurrentOverwriteKeepsSingleEntry(t *testing.T) {
	c := NewLocalCache(1000, time.Minute)
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	}()
	ctx := context.Background()
	key := TextDigest("same-key")
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c.Set(ctx, key, []float32{1}, time.Minute)
		}()
	}
	close(start)
	wg.Wait()

	if c.currentSize() != 1 {
		t.Fatalf("size=%d, want 1 after concurrent overwrites", c.currentSize())
	}
	if _, ok := c.Get(ctx, key); !ok {
		t.Fatal("expected same-key to be retained")
	}
}

func TestLocalCache_SetAndGet(t *testing.T) {
	c := NewLocalCache(1000, 30*time.Second)
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	key := TextDigest("key1")

	c.Set(ctx, key, []float32{1, 2, 3}, 10*time.Second)

	got, ok := c.Get(ctx, key)
	if !ok {
		t.Fatal("expected to find key1")
	}
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Errorf("got %v, want [1 2 3]", got)
	}
}

func TestLocalCache_TTLExpired(t *testing.T) {
	c := NewLocalCache(1000, time.Millisecond)
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	key := TextDigest("key1")

	c.Set(ctx, key, []float32{1}, 1*time.Millisecond)
	time.Sleep(10 * time.Millisecond)

	_, ok := c.Get(ctx, key)
	if ok {
		t.Error("expected key to be expired")
	}
}

func TestLocalCache_SetRefreshesExistingValueAndTTL(t *testing.T) {
	c := NewLocalCache(1000, time.Minute)
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	key := TextDigest("key1")

	c.Set(ctx, key, []float32{1}, 1*time.Millisecond)
	c.Set(ctx, key, []float32{2, 3}, time.Minute)
	time.Sleep(10 * time.Millisecond)

	got, ok := c.Get(ctx, key)
	if !ok {
		t.Fatal("expected refreshed key to still exist")
	}
	if len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Fatalf("got %v, want [2 3]", got)
	}
	if c.currentSize() != 1 {
		t.Fatalf("size=%d, want 1 after overwrite", c.currentSize())
	}
}

func TestLocalCache_EnforcesMaxSize(t *testing.T) {
	c := NewLocalCache(2, time.Minute)
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()

	c.Set(ctx, TextDigest("key1"), []float32{1}, time.Minute)
	c.Set(ctx, TextDigest("key2"), []float32{2}, time.Minute)
	k3 := TextDigest("key3")
	c.Set(ctx, k3, []float32{3}, time.Minute)

	if c.currentSize() > 2 {
		t.Fatalf("size=%d, want <= 2", c.currentSize())
	}
	if _, ok := c.Get(ctx, k3); !ok {
		t.Fatal("expected newest key to be retained")
	}
}

func TestLocalCache_Delete(t *testing.T) {
	c := NewLocalCache(1000, time.Minute)
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	key := TextDigest("key1")

	c.Set(ctx, key, []float32{1}, time.Minute)
	c.Delete(ctx, key)

	_, ok := c.Get(ctx, key)
	if ok {
		t.Error("expected cache miss after delete")
	}
}

func TestLocalCache_NotFound(t *testing.T) {
	c := NewLocalCache(1000, time.Minute)
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()

	_, ok := c.Get(ctx, TextDigest("nonexistent"))
	if ok {
		t.Error("expected cache miss for nonexistent key")
	}
}

func TestLocalCacheReportsCapacityEvictions(t *testing.T) {
	const maxSize = 2
	c := NewLocalCache(maxSize, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})

	var sweeps []int
	c.SetEvictionObserver(func(n int) { sweeps = append(sweeps, n) })

	ctx := context.Background()
	for _, key := range []string{"k1", "k2", "k3", "k4", "k5"} {
		c.Set(ctx, TextDigest(key), []float32{1, 2}, time.Minute)
	}

	evicted := 0
	for _, n := range sweeps {
		evicted += n
	}
	if evicted != 3 {
		t.Fatalf("evicted %d entries across %d sweeps, want 3", evicted, len(sweeps))
	}
	if got := c.Size(); got != maxSize {
		t.Fatalf("Size() = %d, want %d", got, maxSize)
	}
}

func TestJitteredTTLIsWithinTenPercent(t *testing.T) {
	const ttl = 30 * time.Second
	low, high := ttl*9/10, ttl*11/10
	seen := make(map[time.Duration]struct{})
	for i := 0; i < 1000; i++ {
		got := jitteredTTL(ttl)
		if got < low || got > high {
			t.Fatalf("jitteredTTL(%s) = %s, want within [%s, %s]", ttl, got, low, high)
		}
		seen[got] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatalf("jitteredTTL produced %d distinct values, want at least 2", len(seen))
	}
}

func TestJitteredTTLLeavesNonPositiveTTLAlone(t *testing.T) {
	for _, ttl := range []time.Duration{0, -time.Second} {
		if got := jitteredTTL(ttl); got != ttl {
			t.Fatalf("jitteredTTL(%s) = %s, want unchanged", ttl, got)
		}
	}
}

func TestLocalCacheSetJittersExpiry(t *testing.T) {
	c := NewLocalCache(1000, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})

	const (
		ttl     = time.Minute
		entries = 100
	)
	ctx := context.Background()
	before := time.Now()
	for i := 0; i < entries; i++ {
		c.Set(ctx, TextDigest(fmt.Sprintf("k%d", i)), []float32{1}, ttl)
	}
	after := time.Now()

	low, high := before.Add(ttl*9/10), after.Add(ttl*11/10)
	expiries := make(map[time.Time]struct{}, entries)
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		for key, elem := range s.data {
			e := elem.Value.(*l1Entry)
			if e.expiresAt.Before(low) || e.expiresAt.After(high) {
				s.mu.Unlock()
				t.Fatalf("%x expiresAt = %s, want within [%s, %s]", key, e.expiresAt, low, high)
			}
			expiries[e.expiresAt] = struct{}{}
		}
		s.mu.Unlock()
	}
	if len(expiries) < 2 {
		t.Fatalf("Set produced %d distinct expiresAt values, want at least 2", len(expiries))
	}
}

func TestLocalCacheWithoutObserverStillEvicts(t *testing.T) {
	c := NewLocalCache(1, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})

	ctx := context.Background()
	c.Set(ctx, TextDigest("k1"), []float32{1}, time.Minute)
	k2 := TextDigest("k2")
	c.Set(ctx, k2, []float32{2}, time.Minute)

	if got := c.Size(); got != 1 {
		t.Fatalf("Size() = %d, want 1", got)
	}
	if _, ok := c.Get(ctx, k2); !ok {
		t.Fatal("most recently written entry was dropped")
	}
}

func TestLocalCache_LRUOrderEvictsLeastRecentlyUsed(t *testing.T) {
	c := NewLocalCache(3, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	ctx := context.Background()

	ka, kb, kc, kd := TextDigest("a"), TextDigest("b"), TextDigest("c"), TextDigest("d")
	c.Set(ctx, ka, []float32{1}, time.Minute)
	c.Set(ctx, kb, []float32{1}, time.Minute)
	c.Set(ctx, kc, []float32{1}, time.Minute)
	// Recency order is now c, b, a. Touching a makes b the oldest entry.
	if _, ok := c.Get(ctx, ka); !ok {
		t.Fatal("expected a to be present")
	}
	c.Set(ctx, kd, []float32{1}, time.Minute)

	if _, ok := c.Get(ctx, kb); ok {
		t.Fatal("b should have been evicted as least recently used")
	}
	for _, key := range [][32]byte{ka, kc, kd} {
		if _, ok := c.Get(ctx, key); !ok {
			t.Fatalf("%x should have survived eviction", key)
		}
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCache_KeepsHotKeyUnderInsertPressure(t *testing.T) {
	c := NewLocalCache(4, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	ctx := context.Background()

	hot := TextDigest("hot")
	c.Set(ctx, hot, []float32{1}, time.Minute)
	for i := 0; i < 200; i++ {
		if _, ok := c.Get(ctx, hot); !ok {
			t.Fatalf("hot key evicted after %d cold inserts", i)
		}
		c.Set(ctx, TextDigest(fmt.Sprintf("cold-%d", i)), []float32{2}, time.Minute)
	}
	if _, ok := c.Get(ctx, hot); !ok {
		t.Fatal("hot key evicted at the end of the run")
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCache_MaxBytesEvictsLeastRecentlyUsed(t *testing.T) {
	// Every digest key is 32 bytes and every 4-float vector is 16 bytes, so one
	// entry accounts for 48 payload bytes and a 144-byte budget holds 3 entries.
	c := NewLocalCacheWithBudget(0, 144, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	ctx := context.Background()

	ka, kb, kc, kd, ke := TextDigest("a"), TextDigest("b"), TextDigest("c"), TextDigest("d"), TextDigest("e")
	c.Set(ctx, ka, []float32{1, 1, 1, 1}, time.Minute)
	c.Set(ctx, kb, []float32{1, 1, 1, 1}, time.Minute)
	c.Set(ctx, kc, []float32{1, 1, 1, 1}, time.Minute)
	if got := c.totalBytes(); got != 144 {
		t.Fatalf("bytes = %d, want 144", got)
	}

	c.Set(ctx, kd, []float32{2, 2, 2, 2}, time.Minute)
	if _, ok := c.Get(ctx, ka); ok {
		t.Fatal("a should have been evicted to make room for d")
	}
	if _, ok := c.Get(ctx, kd); !ok {
		t.Fatal("the entry just written was evicted")
	}

	// Touching b makes c the oldest entry before e is inserted.
	if _, ok := c.Get(ctx, kb); !ok {
		t.Fatal("expected b to be present")
	}
	c.Set(ctx, ke, []float32{3, 3, 3, 3}, time.Minute)
	if _, ok := c.Get(ctx, kc); ok {
		t.Fatal("c should have been evicted as least recently used")
	}
	if _, ok := c.Get(ctx, ke); !ok {
		t.Fatal("the entry just written was evicted")
	}
	if got := c.totalBytes(); got > 144 {
		t.Fatalf("bytes = %d, want <= 144", got)
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCache_MaxBytesKeepsOversizedWriteAlone(t *testing.T) {
	c := NewLocalCacheWithBudget(0, 40, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	ctx := context.Background()

	// 32 key bytes + 16 value bytes (48) exceed the 40-byte budget on their own,
	// so the write must not evict itself.
	big := TextDigest("big")
	c.Set(ctx, big, []float32{1, 2, 3, 4}, time.Minute)
	if _, ok := c.Get(ctx, big); !ok {
		t.Fatal("oversized entry evicted itself")
	}
	if c.Size() != 1 {
		t.Fatalf("Size() = %d, want 1", c.Size())
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCache_TracksPayloadBytesAcrossMutations(t *testing.T) {
	c := NewLocalCache(0, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	ctx := context.Background()

	ka, kb := TextDigest("a"), TextDigest("b")
	c.Set(ctx, ka, []float32{1, 2, 3}, time.Minute) // 32 + 12 = 44 payload bytes
	c.Set(ctx, kb, []float32{1, 2}, time.Minute)    // 32 + 8  = 40 payload bytes
	if got := c.totalBytes(); got != 84 {
		t.Fatalf("bytes after inserts = %d, want 84", got)
	}

	c.Set(ctx, ka, []float32{1, 2, 3, 4, 5}, time.Minute) // a grows to 32 + 20 = 52
	if got := c.totalBytes(); got != 92 {
		t.Fatalf("bytes after grow = %d, want 92", got)
	}

	c.Set(ctx, ka, []float32{1}, time.Minute) // a shrinks to 32 + 4 = 36
	if got := c.totalBytes(); got != 76 {
		t.Fatalf("bytes after shrink = %d, want 76", got)
	}

	c.Delete(ctx, ka)
	c.Delete(ctx, TextDigest("missing"))
	if got := c.totalBytes(); got != 40 {
		t.Fatalf("bytes after delete = %d, want 40", got)
	}

	c.Flush(ctx)
	if got := c.totalBytes(); got != 0 {
		t.Fatalf("bytes after flush = %d, want 0", got)
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCache_TTLExpiryUpdatesByteAccounting(t *testing.T) {
	c := NewLocalCache(0, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	ctx := context.Background()

	shortKey := TextDigest("short")
	longKey := TextDigest("long")
	c.Set(ctx, shortKey, []float32{1}, time.Millisecond)
	c.Set(ctx, longKey, []float32{2}, time.Minute)
	time.Sleep(10 * time.Millisecond)

	if _, ok := c.Get(ctx, shortKey); ok {
		t.Fatal("expected short entry to be expired")
	}
	const wantBytes = int64(32 + float32ByteSize)
	if got := c.totalBytes(); got != wantBytes {
		t.Fatalf("bytes after lazy expiry = %d, want %d", got, wantBytes)
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCache_BackgroundEvictionRemovesExpiredEntries(t *testing.T) {
	c := NewLocalCache(0, time.Millisecond)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	ctx := context.Background()

	c.Set(ctx, TextDigest("k"), []float32{1}, time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for c.Size() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("background eviction did not remove the expired entry")
		}
		time.Sleep(time.Millisecond)
	}
	if got := c.totalBytes(); got != 0 {
		t.Fatalf("bytes = %d, want 0", got)
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCacheReportsByteBudgetEvictions(t *testing.T) {
	c := NewLocalCacheWithBudget(0, 96, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})

	evicted := 0
	c.SetEvictionObserver(func(n int) { evicted += n })

	ctx := context.Background()
	for _, key := range []string{"a", "b", "c"} {
		c.Set(ctx, TextDigest(key), make([]float32, 4), time.Minute) // 48 payload bytes each
	}
	if evicted != 1 {
		t.Fatalf("evicted %d entries, want 1", evicted)
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCache_ConcurrentSetGetDelete(t *testing.T) {
	c := NewLocalCacheWithBudget(64, 4096, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	ctx := context.Background()

	keys := make([][32]byte, 100)
	for i := range keys {
		keys[i] = TextDigest(fmt.Sprintf("k%d", i))
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				key := keys[(g*7+i)%len(keys)]
				switch i % 3 {
				case 0:
					c.Set(ctx, key, make([]float32, i%8), time.Minute)
				case 1:
					c.Get(ctx, key)
				default:
					c.Delete(ctx, key)
				}
			}
		}(g)
	}
	wg.Wait()

	if c.Size() > 64 {
		t.Fatalf("Size() = %d, want <= 64", c.Size())
	}
	if got := c.totalBytes(); got > 4096 {
		t.Fatalf("bytes = %d, want <= 4096", got)
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCache_ShardedGetManySetManyAndEvictionObserver(t *testing.T) {
	c := NewLocalCacheWithBudget(1024, 0, 0)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	if len(c.shards) != defaultLocalCacheShards {
		t.Fatalf("shards = %d, want %d", len(c.shards), defaultLocalCacheShards)
	}

	var observedEvictions atomic.Int64
	c.SetEvictionObserver(func(n int) {
		observedEvictions.Add(int64(n))
	})

	ctx := context.Background()
	keys := make([][32]byte, 128)
	vals := make([][]float32, 128)
	for i := range keys {
		keys[i] = TextDigest(fmt.Sprintf("sharded-batch-%d", i))
		vals[i] = []float32{float32(i), float32(i + 1)}
	}
	c.SetMany(ctx, keys, vals, time.Minute)

	got := c.GetMany(ctx, keys)
	if len(got) != len(keys) {
		t.Fatalf("GetMany len = %d, want %d", len(got), len(keys))
	}
	for i, v := range got {
		if len(v) != 2 || v[0] != float32(i) {
			t.Fatalf("GetMany[%d] = %v, want [%d, %d]", i, v, i, i+1)
		}
	}

	for i := 0; i < 2048; i++ {
		c.Set(ctx, TextDigest(fmt.Sprintf("overflow-%d", i)), []float32{1}, time.Minute)
	}
	if c.Size() > 1024 {
		t.Fatalf("Size() = %d, want <= 1024", c.Size())
	}
	if observedEvictions.Load() == 0 {
		t.Fatal("expected sharded eviction observer to receive >0 evictions")
	}
	assertLocalCacheAccounting(t, c)
}

func TestLocalCache_ShardedDuplicateKeyOrder(t *testing.T) {
	c := NewLocalCacheWithBudget(1024, 0, 0)
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	dupKey := TextDigest("sharded-dup-key")
	c.SetMany(ctx, [][32]byte{dupKey, dupKey}, [][]float32{{1, 1}, {9, 9}}, time.Minute)
	dupGot := c.GetMany(ctx, [][32]byte{dupKey, dupKey})
	if len(dupGot) != 2 || len(dupGot[0]) != 2 || dupGot[0][0] != 9 || len(dupGot[1]) != 2 || dupGot[1][0] != 9 {
		t.Fatalf("duplicate-key SetMany/GetMany = %v, want [[9 9] [9 9]]", dupGot)
	}
}

func TestLocalCache_ShardedConcurrentOperations(t *testing.T) {
	const (
		maxEntries = 1024
		maxBytes   = int64(1 << 20)
	)
	c := NewLocalCacheWithBudget(maxEntries, maxBytes, time.Millisecond)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	})
	if len(c.shards) != defaultLocalCacheShards {
		t.Fatalf("shards = %d, want %d", len(c.shards), defaultLocalCacheShards)
	}

	c.SetEvictionObserver(func(_ int) {
		_ = c.Size()
	})

	ctx := context.Background()
	largeKeys := make([][32]byte, stackBatchGroupingCap+32)
	largeVals := make([][]float32, len(largeKeys))
	for i := range largeKeys {
		largeKeys[i] = TextDigest(fmt.Sprintf("sharded-large-%d", i))
		largeVals[i] = []float32{float32(i), float32(i + 1), float32(i + 2), float32(i + 3)}
	}
	largeKeys[len(largeKeys)-1] = largeKeys[0]

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				k := TextDigest(fmt.Sprintf("conc-%d-%d", id, i%16))
				c.Set(ctx, k, []float32{float32(id), float32(i)}, 5*time.Millisecond)
				_, _ = c.Get(ctx, k)
				c.SetMany(ctx, largeKeys, largeVals[:len(largeKeys)-1], 10*time.Millisecond)
				_ = c.GetMany(ctx, largeKeys)
				if i%7 == 0 {
					c.Delete(ctx, k)
				}
				if i%13 == 0 {
					c.SetEvictionObserver(func(_ int) {
						_ = c.Size()
					})
				}
				if id == 0 && i == 12 {
					c.Flush(ctx)
				}
			}
		}(g)
	}
	wg.Wait()

	if got := c.Size(); got > maxEntries {
		t.Fatalf("Size() = %d, want <= %d", got, maxEntries)
	}
	if got := c.totalBytes(); got > maxBytes {
		t.Fatalf("totalBytes() = %d, want <= %d", got, maxBytes)
	}
	assertLocalCacheAccounting(t, c)
}

func assertLocalCacheAccounting(t *testing.T, c *LocalCache) {
	t.Helper()
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		var sum int64
		for _, elem := range s.data {
			e := elem.Value.(*l1Entry)
			sum += e.bytes
			want := int64(len(e.key)) + int64(len(e.value))*float32ByteSize
			if e.bytes != want {
				s.mu.Unlock()
				t.Fatalf("shard %d entry %x accounts %d bytes, want %d", i, e.key, e.bytes, want)
			}
		}
		if sum != s.bytes {
			s.mu.Unlock()
			t.Fatalf("shard %d byte counter = %d, want %d", i, s.bytes, sum)
		}
		if len(s.data) != s.lru.Len() {
			s.mu.Unlock()
			t.Fatalf("shard %d map holds %d entries, LRU list holds %d", i, len(s.data), s.lru.Len())
		}
		s.mu.Unlock()
	}
}

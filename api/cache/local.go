// Package cache provides an in-memory LRU cache used as the L1 layer of fd's two-tier embedding cache (L1 memory + L2 Valkey).
package cache

import (
	"container/list"
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

const (
	float32ByteSize         = 4
	defaultLocalCacheShards = 32
	minShardedMaxEntries    = 1024
	minShardedMaxBytes      = 1 << 20
	stackBatchGroupingCap   = 128
)

type l1Entry struct {
	key       [32]byte
	value     []float32
	expiresAt time.Time
	bytes     int64
}

type localCacheShard struct {
	mu         sync.Mutex
	data       map[[32]byte]*list.Element
	lru        list.List
	maxEntries int
	maxBytes   int64
	bytes      int64
	_          [64]byte // prevent false sharing between adjacent shard mutexes
}

// LocalCache is an in-memory TTL-aware cache used as fd's L1 layer
// (Valkey is the L2). It is goroutine-safe.
//
// Entries are keyed by fixed-size 32-byte SHA-256 text digests mapped to
// immutable embedding vectors, and kept in least-recently-used order: Get and
// Set move an entry to the front, and capacity eviction drops entries from the
// back. Production-sized budgets shard across 32 independent LRU shards keyed
// by digest byte 0 to reduce mutex contention and avoid stop-the-world TTL
// sweeps; small budgets (<1024 entries or <1 MiB) collapse to 1 shard so exact
// global LRU semantics hold without balls-into-bins skew.
//
// Two limits bound the cache, an entry count and a byte budget; a limit of 0
// disables that dimension. The byte budget counts payload bytes as
// len(key)+len(value)*4 (32 + 4*len(value)) per entry.
type LocalCache struct {
	shards           []localCacheShard
	shardMask        byte
	evictTTL         time.Duration
	evictionObserver atomic.Pointer[func(int)]

	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
}

// NewLocalCache returns a LocalCache with capacity maxSize entries and a
// background eviction loop running every evictTTL. If maxSize is <= 0, entry
// count eviction is disabled; the byte budget is disabled. If evictTTL is <= 0,
// background TTL eviction is disabled, but Get still expires entries lazily.
func NewLocalCache(maxSize int, evictTTL time.Duration) *LocalCache {
	return NewLocalCacheWithBudget(maxSize, 0, evictTTL)
}

// NewLocalCacheWithBudget returns a LocalCache bounded by maxEntries entries
// and maxBytes payload bytes. A limit of 0 disables it. See LocalCache for what
// the byte budget counts. Background TTL eviction follows the same rule as
// NewLocalCache.
func NewLocalCacheWithBudget(maxEntries int, maxBytes int64, evictTTL time.Duration) *LocalCache {
	numShards := defaultLocalCacheShards
	if (maxEntries > 0 && maxEntries < minShardedMaxEntries) || (maxBytes > 0 && maxBytes < minShardedMaxBytes) {
		numShards = 1
	}

	shards := make([]localCacheShard, numShards)
	for i := range shards {
		shards[i].data = make(map[[32]byte]*list.Element)
		if maxEntries > 0 {
			shards[i].maxEntries = maxEntries / numShards
			if i < maxEntries%numShards {
				shards[i].maxEntries++
			}
		}
		if maxBytes > 0 {
			shards[i].maxBytes = maxBytes / int64(numShards)
			if int64(i) < maxBytes%int64(numShards) {
				shards[i].maxBytes++
			}
		}
	}

	c := &LocalCache{
		shards:    shards,
		shardMask: byte(numShards - 1),
		evictTTL:  evictTTL,
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	if evictTTL > 0 {
		go c.evictLoop()
	} else {
		close(c.doneCh)
	}
	return c
}

func (c *LocalCache) shardFor(key [32]byte) *localCacheShard {
	return &c.shards[key[0]&c.shardMask]
}

// Close stops the background eviction loop. It is safe to call multiple times.
func (c *LocalCache) Close() error {
	c.closeOnce.Do(func() {
		close(c.stopCh)
		<-c.doneCh
	})
	return nil
}

// Get returns the immutable embedding vector stored under key, or (nil, false)
// on miss or expired entry. The context is accepted for interface symmetry with
// the cache interfaces; it is not currently used by the in-memory
// implementation.
func (c *LocalCache) Get(_ context.Context, key [32]byte) ([]float32, bool) {
	now := time.Now()
	s := c.shardFor(key)
	s.mu.Lock()
	val, ok := s.getLocked(key, now)
	s.mu.Unlock()
	return val, ok
}

// GetMany looks up all keys in a single batch using one timestamp and at most
// one lock acquisition per touched shard. Returned slice is index-aligned with
// keys (nil entries indicate misses or expired entries).
func (c *LocalCache) GetMany(_ context.Context, keys [][32]byte) [][]float32 {
	out := make([][]float32, len(keys))
	c.getManyInto(keys, out)
	return out
}

func (c *LocalCache) getManyInto(keys [][32]byte, dst [][]float32) {
	n := min(len(keys), len(dst))
	if n == 0 {
		return
	}
	now := time.Now()
	if len(c.shards) == 1 {
		s := &c.shards[0]
		s.mu.Lock()
		for i := 0; i < n; i++ {
			if val, ok := s.getLocked(keys[i], now); ok {
				dst[i] = val
			}
		}
		s.mu.Unlock()
		return
	}

	var head [defaultLocalCacheShards]int
	var stackNext [stackBatchGroupingCap]int
	var next []int
	if n <= len(stackNext) {
		next = stackNext[:n]
	} else {
		next = make([]int, n)
	}
	var touched [defaultLocalCacheShards]int
	touchedCount := groupKeysByShardPreservingOrder(keys[:n], c.shardMask, &head, next, &touched)

	for ti := 0; ti < touchedCount; ti++ {
		si := touched[ti]
		s := &c.shards[si]
		s.mu.Lock()
		for idx := head[si]; idx != -1; idx = next[idx] {
			if val, ok := s.getLocked(keys[idx], now); ok {
				dst[idx] = val
			}
		}
		s.mu.Unlock()
	}
}

func groupKeysByShardPreservingOrder(
	keys [][32]byte,
	shardMask byte,
	head *[defaultLocalCacheShards]int,
	next []int,
	touched *[defaultLocalCacheShards]int,
) int {
	for i := range head {
		head[i] = -1
	}
	touchedCount := 0
	for i := len(keys) - 1; i >= 0; i-- {
		si := int(keys[i][0] & shardMask)
		if head[si] == -1 {
			touched[touchedCount] = si
			touchedCount++
		}
		next[i] = head[si]
		head[si] = i
	}
	return touchedCount
}

// SetEvictionObserver registers a callback that receives the number of entries
// dropped by one capacity sweep. Pass nil to detach. The observer runs outside
// all shard locks, after the write completes; it must be non-blocking.
func (c *LocalCache) SetEvictionObserver(observer func(int)) {
	if observer == nil {
		c.evictionObserver.Store(nil)
		return
	}
	fn := observer
	c.evictionObserver.Store(&fn)
}

func (c *LocalCache) notifyEvictions(evicted int) {
	if evicted <= 0 {
		return
	}
	if ptr := c.evictionObserver.Load(); ptr != nil && *ptr != nil {
		(*ptr)(evicted)
	}
}

// Set stores value under key with a per-entry TTL and marks the key as most
// recently used. Callers must treat value as immutable after storing it. If key
// already exists the value and TTL are refreshed in place; the entry is not
// duplicated. When the write pushes the cache past maxEntries or maxBytes, the
// entries dropped to make room are reported to the eviction observer. The entry
// just written is kept whenever another entry can be dropped instead.
func (c *LocalCache) Set(_ context.Context, key [32]byte, value []float32, ttl time.Duration) {
	expiresAt := time.Now().Add(jitteredTTL(ttl))
	s := c.shardFor(key)
	s.mu.Lock()
	evicted := s.setLocked(key, value, expiresAt)
	s.mu.Unlock()
	c.notifyEvictions(evicted)
}

// SetMany stores all (key, value) pairs with independent per-entry TTL jitter
// computed outside shard locks, holding at most one shard lock at a time, and
// invokes the eviction observer once after all shard locks are released.
func (c *LocalCache) SetMany(_ context.Context, keys [][32]byte, values [][]float32, ttl time.Duration) {
	n := min(len(keys), len(values))
	if n == 0 {
		return
	}
	now := time.Now()
	var stackExp [stackBatchGroupingCap]time.Time
	var expiries []time.Time
	if n <= len(stackExp) {
		expiries = stackExp[:n]
	} else {
		expiries = make([]time.Time, n)
	}
	for i := 0; i < n; i++ {
		expiries[i] = now.Add(jitteredTTL(ttl))
	}

	totalEvicted := 0
	if len(c.shards) == 1 {
		s := &c.shards[0]
		s.mu.Lock()
		for i := 0; i < n; i++ {
			totalEvicted += s.setLocked(keys[i], values[i], expiries[i])
		}
		s.mu.Unlock()
		c.notifyEvictions(totalEvicted)
		return
	}

	var head [defaultLocalCacheShards]int
	var stackNext [stackBatchGroupingCap]int
	var next []int
	if n <= len(stackNext) {
		next = stackNext[:n]
	} else {
		next = make([]int, n)
	}
	var touched [defaultLocalCacheShards]int
	touchedCount := groupKeysByShardPreservingOrder(keys[:n], c.shardMask, &head, next, &touched)

	for ti := 0; ti < touchedCount; ti++ {
		si := touched[ti]
		s := &c.shards[si]
		s.mu.Lock()
		for idx := head[si]; idx != -1; idx = next[idx] {
			totalEvicted += s.setLocked(keys[idx], values[idx], expiries[idx])
		}
		s.mu.Unlock()
	}
	c.notifyEvictions(totalEvicted)
}

// ttlJitterFraction is the relative spread applied to positive TTLs, so entries
// written together do not expire in the same tick.
const ttlJitterFraction = 0.1

// jitteredTTL spreads a positive TTL uniformly over ±10%. Non-positive TTLs are
// returned unchanged: they mean "no expiry" or "expire immediately", and
// jittering either would change the caller's intent.
func jitteredTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return ttl
	}
	factor := 1 + (rand.Float64()*2-1)*ttlJitterFraction //nolint:gosec // G404: TTL jitter only; unpredictability is not a security requirement
	return time.Duration(float64(ttl) * factor)
}

// Delete removes the entry under key. No-op if the key is absent.
func (c *LocalCache) Delete(_ context.Context, key [32]byte) {
	s := c.shardFor(key)
	s.mu.Lock()
	if elem, ok := s.data[key]; ok {
		s.removeLocked(elem)
	}
	s.mu.Unlock()
}

// Flush removes all entries from the local cache.
func (c *LocalCache) Flush(_ context.Context) {
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		s.data = make(map[[32]byte]*list.Element)
		s.lru.Init()
		s.bytes = 0
		s.mu.Unlock()
	}
}

// Size returns the current number of local cache entries.
func (c *LocalCache) Size() int {
	return c.currentSize()
}

func (c *LocalCache) currentSize() int {
	total := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		total += len(s.data)
		s.mu.Unlock()
	}
	return total
}

func (c *LocalCache) totalBytes() int64 {
	var total int64
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		total += s.bytes
		s.mu.Unlock()
	}
	return total
}

func (s *localCacheShard) getLocked(key [32]byte, now time.Time) ([]float32, bool) {
	elem, ok := s.data[key]
	if !ok {
		return nil, false
	}
	e := elem.Value.(*l1Entry)
	if now.After(e.expiresAt) {
		s.removeLocked(elem)
		return nil, false
	}
	s.lru.MoveToFront(elem)
	return e.value, true
}

func (s *localCacheShard) setLocked(key [32]byte, value []float32, expiresAt time.Time) int {
	size := int64(len(key)) + int64(len(value))*float32ByteSize
	if elem, ok := s.data[key]; ok {
		e := elem.Value.(*l1Entry)
		s.bytes -= e.bytes
		e.value = value
		e.expiresAt = expiresAt
		e.bytes = size
		s.bytes += size
		s.lru.MoveToFront(elem)
	} else {
		e := &l1Entry{
			key:       key,
			value:     value,
			expiresAt: expiresAt,
			bytes:     size,
		}
		s.data[key] = s.lru.PushFront(e)
		s.bytes += size
	}
	return s.enforceLimitsLocked(key)
}

func (s *localCacheShard) enforceLimitsLocked(protectedKey [32]byte) int {
	evicted := 0
	for s.overLimitLocked() {
		elem := s.lru.Back()
		if elem == nil || elem.Value.(*l1Entry).key == protectedKey {
			break
		}
		s.removeLocked(elem)
		evicted++
	}
	return evicted
}

func (s *localCacheShard) overLimitLocked() bool {
	if s.maxEntries > 0 && len(s.data) > s.maxEntries {
		return true
	}
	return s.maxBytes > 0 && s.bytes > s.maxBytes
}

func (s *localCacheShard) removeLocked(elem *list.Element) {
	e := elem.Value.(*l1Entry)
	delete(s.data, e.key)
	s.lru.Remove(elem)
	s.bytes -= e.bytes
}

func (c *LocalCache) evictLoop() {
	defer close(c.doneCh)
	ticker := time.NewTicker(c.evictTTL)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			c.evictExpired(now)
		case <-c.stopCh:
			return
		}
	}
}

func (c *LocalCache) evictExpired(now time.Time) {
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		for _, elem := range s.data {
			if now.After(elem.Value.(*l1Entry).expiresAt) {
				s.removeLocked(elem)
			}
		}
		s.mu.Unlock()
	}
}

package cache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	defaultL2Cooldown = 5 * time.Second

	cooldownScopeRead  = "read"
	cooldownScopeWrite = "write"

	lookupTierMiss uint8 = 0
	lookupTierL1   uint8 = 1
	lookupTierL2   uint8 = 2
)

// TieredCache provides two-tier canonical cache-aside:
// L1 (local, [32]byte digest -> immutable 1024-d []float32) -> L2 (Valkey :d1024).
// singleflight deduplicates concurrent loads by canonical text digest, and
// outer read boundaries return cap-clipped [:dim:dim] views.
type TieredCache struct {
	local    *LocalCache
	valkey   *ValkeyCache
	localTTL time.Duration
	logger   *slog.Logger
	sf       singleflight.Group

	invalidationMu    sync.RWMutex
	invalidationEpoch atomic.Uint64

	observer         Observer
	lookupDurationFn func(time.Duration)
	l2CooldownFn     func(scope string)

	l2Cooldown           time.Duration
	l2ReadCooldownUntil  atomic.Int64
	l2WriteCooldownUntil atomic.Int64
	now                  func() time.Time
}

// Observer is invoked on every cache look-up outcome with the tier that
// resolved the read ("l1", "l2", or "miss") and whether it produced a usable
// hit. Observers must be cheap and non-blocking; fd uses this to feed
// observability.Metrics counters. Observer may be nil.
type Observer func(tier string, hit bool)

// NewTieredCache creates a two-tier cache.
func NewTieredCache(local *LocalCache, valkey *ValkeyCache, localTTL time.Duration) *TieredCache {
	return NewTieredCacheWithLogger(local, valkey, localTTL, slog.Default().With("component", "tiered_cache"))
}

// NewTieredCacheWithLogger creates a two-tier cache with an explicit logger.
func NewTieredCacheWithLogger(local *LocalCache, valkey *ValkeyCache, localTTL time.Duration, logger *slog.Logger) *TieredCache {
	if logger == nil {
		logger = slog.Default().With("component", "tiered_cache")
	}
	return &TieredCache{
		local:      local,
		valkey:     valkey,
		localTTL:   localTTL,
		logger:     logger,
		l2Cooldown: defaultL2Cooldown,
		now:        time.Now,
	}
}

// SetCacheObserver registers a callback that receives every cache look-up
// outcome (tier name + hit boolean). Must be called at startup before the cache
// begins serving concurrent traffic. Pass nil to detach. Observers are invoked
// synchronously on the read path; they must be non-blocking.
func (tc *TieredCache) SetCacheObserver(observer Observer) {
	tc.observer = observer
}

// observe dispatches to the registered observer if any. Centralized so call
// sites stay short and consistent.
func (tc *TieredCache) observe(tier string, hit bool) {
	if tc.observer != nil {
		tc.observer(tier, hit)
	}
}

// SetLookupDurationObserver registers a callback invoked at the end of every
// GetManyIfPresent (the hot-path cache lookup). Must be called at startup
// before the cache begins serving concurrent traffic. Observers must be cheap.
func (tc *TieredCache) SetLookupDurationObserver(fn func(time.Duration)) {
	tc.lookupDurationFn = fn
}

// recordLookupDuration observes one cache lookup's duration.
func (tc *TieredCache) recordLookupDuration(d time.Duration) {
	if tc.lookupDurationFn != nil {
		tc.lookupDurationFn(d)
	}
}

// SetL2CooldownObserver registers a callback invoked synchronously when an L2
// cooldown deadline transitions from inactive to active ("read" or "write").
// Must be called at startup before the cache begins serving concurrent traffic.
// Pass nil to detach. Observers must be cheap and non-blocking.
func (tc *TieredCache) SetL2CooldownObserver(fn func(scope string)) {
	tc.l2CooldownFn = fn
}

// L2CooldownState reports whether the L2 read and write cooldowns are
// currently active using the cache clock.
func (tc *TieredCache) L2CooldownState() (readActive, writeActive bool) {
	now := tc.currentTime().UnixNano()
	readUntil := tc.l2ReadCooldownUntil.Load()
	writeUntil := tc.l2WriteCooldownUntil.Load()
	return readUntil != 0 && now < readUntil, writeUntil != 0 && now < writeUntil
}

func (tc *TieredCache) currentTime() time.Time {
	if tc.now != nil {
		return tc.now()
	}
	return time.Now()
}

func (tc *TieredCache) inCooldown(deadline *atomic.Int64) bool {
	until := deadline.Load()
	if until == 0 {
		return false
	}
	return tc.currentTime().UnixNano() < until
}

func (tc *TieredCache) inL2ReadCooldown() bool {
	return tc.inCooldown(&tc.l2ReadCooldownUntil)
}

func (tc *TieredCache) inL2WriteCooldown() bool {
	return tc.inCooldown(&tc.l2WriteCooldownUntil)
}

// armCooldown advances deadline to until when until is later than the current
// value and reports whether the deadline transitioned from inactive to active.
func armCooldown(deadline *atomic.Int64, now, until int64) bool {
	for {
		cur := deadline.Load()
		if cur >= until {
			return false
		}
		if deadline.CompareAndSwap(cur, until) {
			return cur == 0 || now >= cur
		}
	}
}

func (tc *TieredCache) shouldArmL2Cooldown(ctx context.Context, err error) bool {
	if err == nil || tc.l2Cooldown <= 0 {
		return false
	}
	return ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func (tc *TieredCache) recordL2CooldownArmed(scope string, err error) {
	tc.logger.Warn(
		"cache l2 cooldown armed",
		"event", "cache_l2_cooldown_armed",
		"scope", scope,
		"cooldown_ms", tc.l2Cooldown.Milliseconds(),
		"error", err,
	)
	if tc.l2CooldownFn != nil {
		tc.l2CooldownFn(scope)
	}
}

func (tc *TieredCache) noteL2ReadError(ctx context.Context, err error) {
	if !tc.shouldArmL2Cooldown(ctx, err) {
		return
	}
	now := tc.currentTime()
	nowNano := now.UnixNano()
	until := now.Add(tc.l2Cooldown).UnixNano()
	if armCooldown(&tc.l2ReadCooldownUntil, nowNano, until) {
		tc.recordL2CooldownArmed(cooldownScopeRead, err)
	}
	if armCooldown(&tc.l2WriteCooldownUntil, nowNano, until) {
		tc.recordL2CooldownArmed(cooldownScopeWrite, err)
	}
}

func (tc *TieredCache) noteL2WriteError(ctx context.Context, err error) {
	if !tc.shouldArmL2Cooldown(ctx, err) {
		return
	}
	now := tc.currentTime()
	until := now.Add(tc.l2Cooldown).UnixNano()
	if armCooldown(&tc.l2WriteCooldownUntil, now.UnixNano(), until) {
		tc.recordL2CooldownArmed(cooldownScopeWrite, err)
	}
}

func canonicalL1Copy(emb []float32) ([]float32, bool) {
	if len(emb) != canonicalEmbeddingDim {
		return nil, false
	}
	cp := make([]float32, canonicalEmbeddingDim)
	copy(cp, emb)
	return cp, true
}

func clipEmbedding(emb []float32, dim int) ([]float32, bool) {
	if dim <= 0 || len(emb) < dim {
		return nil, false
	}
	return emb[:dim:dim], true
}

func (tc *TieredCache) getLocalCanonical(ctx context.Context, digest [32]byte) ([]float32, bool) {
	if tc.local == nil {
		return nil, false
	}
	emb, ok := tc.local.Get(ctx, digest)
	if !ok || len(emb) != canonicalEmbeddingDim {
		return nil, false
	}
	return emb, true
}

func (tc *TieredCache) setLocalRaw(ctx context.Context, digest [32]byte, canonical []float32) {
	if tc.local != nil {
		tc.local.Set(ctx, digest, canonical, tc.localTTL)
	}
}

func (tc *TieredCache) setValkeyByDigest(ctx context.Context, digest [32]byte, keyHash string, canonical []float32) {
	if tc.valkey == nil || tc.inL2WriteCooldown() {
		return
	}
	if err := tc.valkey.setByDigest(ctx, digest, canonical); err != nil {
		tc.noteL2WriteError(ctx, err)
		tc.logger.Warn("cache l2 set failed", "event", "cache_l2_set_failed", "key_hash", keyHash, "dim", canonicalEmbeddingDim, "error", err)
	}
}

func (tc *TieredCache) snapshotInvalidationEpoch() uint64 {
	tc.invalidationMu.RLock()
	epoch := tc.invalidationEpoch.Load()
	tc.invalidationMu.RUnlock()
	return epoch
}

func (tc *TieredCache) setLocalIfEpoch(ctx context.Context, epoch uint64, digest [32]byte, canonical []float32) {
	if tc.local == nil {
		return
	}
	tc.invalidationMu.RLock()
	defer tc.invalidationMu.RUnlock()
	if tc.invalidationEpoch.Load() != epoch {
		return
	}
	tc.setLocalRaw(ctx, digest, canonical)
}

func (tc *TieredCache) setLocalManyIfEpoch(ctx context.Context, epoch uint64, digests [][32]byte, canonicals [][]float32) {
	if tc.local == nil || len(digests) == 0 {
		return
	}
	tc.invalidationMu.RLock()
	defer tc.invalidationMu.RUnlock()
	if tc.invalidationEpoch.Load() != epoch {
		return
	}
	tc.local.SetMany(ctx, digests, canonicals, tc.localTTL)
}

func (tc *TieredCache) setCanonicalIfEpoch(ctx context.Context, epoch uint64, digest [32]byte, keyHash string, canonical []float32) {
	tc.invalidationMu.RLock()
	defer tc.invalidationMu.RUnlock()
	if tc.invalidationEpoch.Load() != epoch {
		return
	}
	tc.setLocalRaw(ctx, digest, canonical)
	tc.setValkeyByDigest(ctx, digest, keyHash, canonical)
}

// GetOrLoad checks L1 then L2, invoking loader if both miss. Concurrent callers
// requesting different output dimensions for the same text coalesce on the
// canonical digest and each receives a cap-clipped [:dim:dim] view.
func (tc *TieredCache) GetOrLoad(ctx context.Context, key string, dim int, loader func(context.Context) ([]float32, error)) ([]float32, error) {
	if dim <= 0 {
		return nil, fmt.Errorf("dimension must be positive, got %d", dim)
	}
	digest := TextDigest(key)
	keyHash := shortHashDigest(digest)

	if emb, ok := tc.getLocalCanonical(ctx, digest); ok {
		if view, ok := clipEmbedding(emb, dim); ok {
			tc.logger.Debug("cache l1 hit", "event", "cache_l1_hit", "key_hash", keyHash, "dim", dim)
			tc.observe("l1", true)
			return view, nil
		}
	}

	r, err, shared := tc.sf.Do(hexDigest(digest), func() (any, error) {
		return tc.loadCanonical(ctx, digest, keyHash, dim, loader)
	})
	if err != nil {
		return nil, err
	}
	if shared {
		tc.logger.Debug("cache singleflight shared", "event", "cache_singleflight_shared", "key_hash", keyHash, "dim", dim)
	}
	full := r.([]float32)
	view, ok := clipEmbedding(full, dim)
	if !ok {
		return nil, fmt.Errorf("embedding length %d shorter than requested dimension %d", len(full), dim)
	}
	return view, nil
}

func (tc *TieredCache) loadCanonical(ctx context.Context, digest [32]byte, keyHash string, dim int, loader func(context.Context) ([]float32, error)) ([]float32, error) {
	epoch := tc.snapshotInvalidationEpoch()
	if emb, ok := tc.getLocalCanonical(ctx, digest); ok {
		tc.logger.Debug("cache l1 hit", "event", "cache_l1_hit", "key_hash", keyHash, "dim", dim, "source", "singleflight_double_check")
		tc.observe("l1", true)
		return emb, nil
	}

	if tc.valkey != nil && !tc.inL2ReadCooldown() {
		emb, ok, err := tc.valkey.getByDigest(ctx, digest)
		if err != nil {
			tc.noteL2ReadError(ctx, err)
			tc.logger.Warn("cache l2 get failed", "event", "cache_l2_get_failed", "key_hash", keyHash, "dim", dim, "error", err)
		} else if ok {
			tc.logger.Debug("cache l2 hit", "event", "cache_l2_hit", "key_hash", keyHash, "dim", dim)
			tc.observe("l2", true)
			tc.setLocalIfEpoch(ctx, epoch, digest, emb)
			return emb, nil
		}
	}

	tc.logger.Debug("cache miss load", "event", "cache_miss_load", "key_hash", keyHash, "dim", dim)
	tc.observe("miss", false)
	emb, err := loader(ctx)
	if err != nil {
		return nil, err
	}
	if len(emb) < dim {
		return nil, fmt.Errorf("embedding length %d shorter than requested dimension %d", len(emb), dim)
	}

	if canonical, ok := canonicalL1Copy(emb); ok {
		tc.setCanonicalIfEpoch(ctx, epoch, digest, keyHash, canonical)
		return canonical, nil
	}
	return emb, nil
}

// Delete removes the canonical embedding for key from L1 and evicts both
// canonical :d1024 and legacy :d512 entries from Valkey regardless of dim.
func (tc *TieredCache) Delete(ctx context.Context, key string, _ int) error {
	digest := TextDigest(key)
	tc.invalidationMu.Lock()
	defer tc.invalidationMu.Unlock()
	tc.invalidationEpoch.Add(1)
	if tc.local != nil {
		tc.local.Delete(ctx, digest)
	}
	if tc.valkey == nil {
		return nil
	}
	return tc.valkey.deleteByDigest(ctx, digest)
}

// Flush removes all local entries and all Valkey entries in this cache namespace.
func (tc *TieredCache) Flush(ctx context.Context) (int64, error) {
	tc.invalidationMu.Lock()
	defer tc.invalidationMu.Unlock()
	tc.invalidationEpoch.Add(1)
	if tc.local != nil {
		tc.local.Flush(ctx)
	}
	if tc.valkey == nil {
		return 0, nil
	}
	return tc.valkey.FlushNamespace(ctx)
}

// LocalSize returns the number of current L1 entries.
func (tc *TieredCache) LocalSize() int {
	if tc.local == nil {
		return 0
	}
	return tc.local.Size()
}

// ValkeySize returns the approximate count of keys in the L2 Valkey namespace.
// Cost is O(N) over the namespace via SCAN; call at scrape cadence, not per
// request. Returns 0 on error to keep the metric value simple.
func (tc *TieredCache) ValkeySize(ctx context.Context) int {
	if tc.valkey == nil {
		return 0
	}
	n, err := tc.valkey.Size(ctx)
	if err != nil {
		return 0
	}
	return n
}

// Ping checks L2 (Valkey) connectivity.
func (tc *TieredCache) Ping(ctx context.Context) error {
	if tc.valkey == nil {
		return nil
	}
	return tc.valkey.Ping(ctx)
}

// Close closes the Valkey connection.
func (tc *TieredCache) Close() error {
	if tc.valkey == nil {
		return nil
	}
	return tc.valkey.Close()
}

// GetIfPresent returns the cached embedding for (key, dim) without
// triggering any model load on miss. Used by the embeddings handler to
// peek at the cache before issuing TEI calls so a fully-cached batch
// results in zero TEI traffic. Returns (vec, true) on hit, (nil, false)
// on miss.
func (tc *TieredCache) GetIfPresent(ctx context.Context, key string, dim int) ([]float32, bool) {
	hits := tc.GetManyIfPresent(ctx, []string{key}, dim)
	emb, ok := hits[0]
	return emb, ok
}

// ObserveCacheLookup records a single-key tier outcome for the
// SingleKey fast path (GetIfPresent). Kept separate from bulk
// GetManyIfPresent to avoid double-counting when callers use both.
func (tc *TieredCache) ObserveCacheLookup(tier string, hit bool) {
	tc.observe(tier, hit)
}

// GetManyIfPresent returns cached embeddings for keys without triggering a
// model load. Inputs are deduplicated by canonical digest before probing L1 and
// bounded L2 MGET chunks, backfilling any L2 hits (including partial hits before
// a chunk error) into L1. Returned hits are keyed by original input index with
// cap-clipped [:dim:dim] views, and cache outcomes are observed once per
// original input slot.
func (tc *TieredCache) GetManyIfPresent(ctx context.Context, keys []string, dim int) map[int][]float32 {
	started := time.Now()
	defer func() { tc.recordLookupDuration(time.Since(started)) }()

	hits := make(map[int][]float32, len(keys))
	if len(keys) == 0 || dim <= 0 {
		return hits
	}
	if len(keys) == 1 {
		tc.getSingleIfPresent(ctx, keys[0], dim, hits)
		return hits
	}

	uniqueDigests, slotToUnique := deduplicateKeys(keys)
	uniqueVecs := make([][]float32, len(uniqueDigests))
	uniqueTiers := make([]uint8, len(uniqueDigests))
	probeL2 := tc.valkey != nil && !tc.inL2ReadCooldown()
	missUniqueIdxs, missDigests := tc.probeLocalMany(uniqueDigests, dim, probeL2, uniqueVecs, uniqueTiers)

	if len(missDigests) > 0 {
		tc.backfillFromL2(ctx, missUniqueIdxs, missDigests, dim, uniqueVecs, uniqueTiers)
	}

	for i, u := range slotToUnique {
		switch uniqueTiers[u] {
		case lookupTierL1:
			hits[i] = uniqueVecs[u]
			tc.observe("l1", true)
		case lookupTierL2:
			hits[i] = uniqueVecs[u]
			tc.observe("l2", true)
		default:
			tc.observe("miss", false)
		}
	}
	return hits
}

func (tc *TieredCache) getSingleIfPresent(ctx context.Context, key string, dim int, hits map[int][]float32) {
	digest := TextDigest(key)
	if emb, ok := tc.getLocalCanonical(ctx, digest); ok {
		if view, ok := clipEmbedding(emb, dim); ok {
			hits[0] = view
			tc.observe("l1", true)
			return
		}
	}
	if tc.valkey != nil && !tc.inL2ReadCooldown() {
		epoch := tc.snapshotInvalidationEpoch()
		emb, found, err := tc.valkey.getByDigest(ctx, digest)
		if err != nil {
			tc.noteL2ReadError(ctx, err)
			tc.logger.Warn("cache l2 get failed", "event", "cache_l2_get_failed", "dim", dim, "miss_count", 1, "error", err)
		} else if view, ok := clipEmbedding(emb, dim); found && ok {
			tc.setLocalIfEpoch(ctx, epoch, digest, emb)
			hits[0] = view
			tc.observe("l2", true)
			return
		}
	}
	tc.observe("miss", false)
}

func (tc *TieredCache) probeLocalMany(
	uniqueDigests [][32]byte,
	dim int,
	probeL2 bool,
	uniqueVecs [][]float32,
	uniqueTiers []uint8,
) (missUniqueIdxs []int, missDigests [][32]byte) {
	if tc.local != nil {
		tc.local.getManyInto(uniqueDigests, uniqueVecs)
	}
	for u, digest := range uniqueDigests {
		view, ok := clipCanonicalEmbedding(uniqueVecs[u], dim)
		if ok {
			uniqueVecs[u] = view
			uniqueTiers[u] = lookupTierL1
			continue
		}
		uniqueVecs[u] = nil
		if !probeL2 {
			continue
		}
		if missUniqueIdxs == nil {
			rem := len(uniqueDigests) - u
			missUniqueIdxs = make([]int, 0, rem)
			missDigests = make([][32]byte, 0, rem)
		}
		missUniqueIdxs = append(missUniqueIdxs, u)
		missDigests = append(missDigests, digest)
	}
	return missUniqueIdxs, missDigests
}

func clipCanonicalEmbedding(vec []float32, dim int) ([]float32, bool) {
	if len(vec) != canonicalEmbeddingDim {
		return nil, false
	}
	return clipEmbedding(vec, dim)
}

func deduplicateKeys(keys []string) (uniqueDigests [][32]byte, slotToUnique []int) {
	seen := make(map[string]int, len(keys))
	uniqueDigests = make([][32]byte, 0, len(keys))
	slotToUnique = make([]int, len(keys))
	for i, key := range keys {
		u, exists := seen[key]
		if !exists {
			u = len(uniqueDigests)
			seen[key] = u
			uniqueDigests = append(uniqueDigests, TextDigest(key))
		}
		slotToUnique[i] = u
	}
	return uniqueDigests, slotToUnique
}

func (tc *TieredCache) backfillFromL2(
	ctx context.Context,
	missUniqueIdxs []int,
	missDigests [][32]byte,
	dim int,
	uniqueVecs [][]float32,
	uniqueTiers []uint8,
) {
	epoch := tc.snapshotInvalidationEpoch()
	l2Hits, err := tc.valkey.getManyByDigests(ctx, missDigests)
	if err != nil {
		tc.noteL2ReadError(ctx, err)
		tc.logger.Warn("cache l2 mget failed", "event", "cache_l2_mget_failed", "dim", dim, "miss_count", len(missDigests), "error", err)
	}
	if len(l2Hits) == 0 {
		return
	}
	var stackDigests [stackBatchGroupingCap][32]byte
	var stackVecs [stackBatchGroupingCap][]float32
	var backfillDigests [][32]byte
	var backfillVecs [][]float32
	if tc.local != nil {
		if len(l2Hits) <= len(stackDigests) {
			backfillDigests = stackDigests[:0]
			backfillVecs = stackVecs[:0]
		} else {
			backfillDigests = make([][32]byte, 0, len(l2Hits))
			backfillVecs = make([][]float32, 0, len(l2Hits))
		}
	}
	for missOffset, emb := range l2Hits {
		view, ok := clipEmbedding(emb, dim)
		if !ok {
			continue
		}
		u := missUniqueIdxs[missOffset]
		if tc.local != nil && len(emb) == canonicalEmbeddingDim {
			backfillDigests = append(backfillDigests, missDigests[missOffset])
			backfillVecs = append(backfillVecs, emb)
		}
		uniqueVecs[u] = view
		uniqueTiers[u] = lookupTierL2
	}
	if tc.local != nil && len(backfillDigests) > 0 {
		tc.setLocalManyIfEpoch(ctx, epoch, backfillDigests, backfillVecs)
	}
}

// Set stores a canonical 1024-dimension embedding in both L1 and L2 caches.
// Vectors whose length is not 1024 are skipped so non-canonical payloads never
// enter the shared canonical cache.
func (tc *TieredCache) Set(ctx context.Context, key string, _ int, emb []float32) {
	epoch := tc.snapshotInvalidationEpoch()
	canonical, ok := canonicalL1Copy(emb)
	if !ok {
		return
	}
	digest := TextDigest(key)
	tc.setCanonicalIfEpoch(ctx, epoch, digest, shortHashDigest(digest), canonical)
}

// SetMany stores canonical 1024-dimension embeddings in L1 and backfills L2 in
// a single Valkey pipeline. Entries whose length is not 1024 are skipped.
func (tc *TieredCache) SetMany(ctx context.Context, keys []string, _ int, embs [][]float32) {
	epoch := tc.snapshotInvalidationEpoch()
	n := min(len(keys), len(embs))
	if n == 0 {
		return
	}
	digests := make([][32]byte, 0, n)
	canonicals := make([][]float32, 0, n)
	for i := 0; i < n; i++ {
		canonical, ok := canonicalL1Copy(embs[i])
		if !ok {
			continue
		}
		digests = append(digests, TextDigest(keys[i]))
		canonicals = append(canonicals, canonical)
	}
	if len(digests) == 0 {
		return
	}
	tc.invalidationMu.RLock()
	defer tc.invalidationMu.RUnlock()
	if tc.invalidationEpoch.Load() != epoch {
		return
	}
	if tc.local != nil {
		tc.local.SetMany(ctx, digests, canonicals, tc.localTTL)
	}
	if tc.valkey == nil || tc.inL2WriteCooldown() {
		return
	}
	if err := tc.valkey.setManyByDigests(ctx, digests, canonicals); err != nil {
		tc.noteL2WriteError(ctx, err)
		tc.logger.Warn("cache l2 set many failed", "event", "cache_l2_set_many_failed", "count", len(digests), "error", err)
	}
}

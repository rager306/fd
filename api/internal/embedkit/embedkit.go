// Package embedkit is the cache-aside chunked embedding orchestration shared
// by the HTTP handlers, the queue worker, and the batch manager.
//
// Lookup peeks the canonical vector cache and Run embeds the misses: it
// arranges the texts, chunks them, embeds each chunk under the retry policy,
// and runs the caller's validation and hooks before writing the chunk back to
// the cache. Callers keep their own slot, item-waiter, and digest mapping.
// The package formats no caller-facing errors, logs nothing, and emits no
// metrics; every policy difference between callers arrives through
// LookupPolicy and Policy.
package embedkit

import (
	"cmp"
	"context"
	"math/rand/v2"
	"slices"
	"time"

	"fd-api/embed"
)

// CanonicalDim is the vector width the cache stores.
const CanonicalDim = 1024

// MaxChunkSize is the most texts Run embeds in one call.
const MaxChunkSize = 32

// Cache is the canonical-vector cache surface Lookup and Run use.
type Cache interface {
	// GetManyIfPresent returns cached vectors by key position, without model loads.
	GetManyIfPresent(ctx context.Context, keys []string, dim int) map[int][]float32
	// SetMany stores vectors of the given dimension.
	SetMany(ctx context.Context, keys []string, dim int, embs [][]float32)
}

// Order selects how Run arranges texts before chunking.
type Order int

const (
	// Insertion keeps the texts in the order they were passed.
	Insertion Order = iota
	// LengthStable sorts by ascending text length, keeping equal lengths in the order passed.
	LengthStable
)

// LookupPolicy configures Lookup.
type LookupPolicy struct {
	// Dim is the vector dimension requested from the cache.
	Dim int
	// PageSize is the number of keys per cache call; zero makes one call for all keys.
	PageSize int
	// HitValid rejects a returned vector as a miss; nil accepts every returned slot.
	HitValid func(vector []float32) bool
}

// Lookup returns the cached vectors for keys, keyed by key position. Keys whose
// vector fails HitValid are omitted, and a nil cache yields no hits.
func Lookup(ctx context.Context, cache Cache, keys []string, policy LookupPolicy) map[int][]float32 {
	if cache == nil || len(keys) == 0 {
		return nil
	}
	if policy.PageSize <= 0 {
		hits := cache.GetManyIfPresent(ctx, keys, policy.Dim)
		if policy.HitValid == nil {
			return hits
		}
		return collectHits(hits, 0, policy.HitValid, nil)
	}
	var hits map[int][]float32
	for start := 0; start < len(keys); start += policy.PageSize {
		end := min(start+policy.PageSize, len(keys))
		hits = collectHits(cache.GetManyIfPresent(ctx, keys[start:end], policy.Dim), start, policy.HitValid, hits)
	}
	return hits
}

func collectHits(page map[int][]float32, offset int, hitValid func([]float32) bool, out map[int][]float32) map[int][]float32 {
	for idx, vector := range page {
		if hitValid != nil && !hitValid(vector) {
			continue
		}
		if out == nil {
			out = make(map[int][]float32, len(page))
		}
		out[idx+offset] = vector
	}
	return out
}

// NormalizeChunkSize returns size when it lies in [1, MaxChunkSize] and fallback otherwise.
func NormalizeChunkSize(size, fallback int) int {
	if size <= 0 || size > MaxChunkSize {
		return fallback
	}
	return size
}

// Chunk is one embed call. Indices are positions in the texts passed to Run;
// Texts and Vectors are parallel to Indices. Vectors is nil until the embed
// call succeeds, and Elapsed is zero unless it does.
type Chunk struct {
	Indices []int
	Texts   []string
	Vectors [][]float32
	Elapsed time.Duration
}

// Retry is the retry policy for one embed call. MaxRetries counts attempts
// after the first; zero means no retry. Attempt n waits n*BaseDelay plus a
// random share of Jitter. Ctx ends a wait and, while retries are enabled,
// turns an attempt that fails after Ctx ended into Ctx's error; a nil Ctx is
// the context passed to Run. Wait blocks for one backoff delay; nil waits on
// the context and a timer.
type Retry struct {
	MaxRetries int
	BaseDelay  time.Duration
	Jitter     time.Duration
	Ctx        context.Context
	Wait       func(ctx context.Context, delay time.Duration) error
}

// Policy supplies Run's per-caller behavior; nil hooks are skipped.
//
// Each chunk runs Gate, ChunkNeeded, the embed call under Retry, Validate,
// OnChunkEmbedded, Checkpoint, the canonical cache write, and OnChunkResolved,
// in that order. A gate error ends Run before any chunk hook runs. An embed,
// validation, or checkpoint error skips the cache write and resolution and
// reaches OnChunkError, which ends Run by returning true.
type Policy struct {
	// Order arranges the texts before chunking.
	Order Order
	// ChunkSize is replaced by ChunkFallback unless it lies in [1, MaxChunkSize].
	ChunkSize     int
	ChunkFallback int
	// Retry applies to each embed call.
	Retry Retry
	// Gate runs before each chunk; its error ends Run.
	Gate func(ctx context.Context) error
	// ChunkNeeded reports whether a chunk still has work to do; a chunk it
	// rejects is skipped without an embed call.
	ChunkNeeded func(indices []int) bool
	// Validate checks an embedded chunk before any side effect runs.
	Validate func(chunk Chunk) error
	// OnChunkEmbedded observes a validated chunk before its checkpoint.
	OnChunkEmbedded func(chunk Chunk)
	// Checkpoint durably records a chunk before the cache write; its error skips the write.
	Checkpoint func(chunk Chunk) error
	// BackfillCanonicalOnly leaves vectors whose length differs from
	// CanonicalDim out of the cache write.
	BackfillCanonicalOnly bool
	// DiscardVectors skips the result slice: Run allocates none and returns
	// nil, leaving each chunk's vectors to the hooks.
	DiscardVectors bool
	// OnChunkResolved observes a chunk after its cache write.
	OnChunkResolved func(chunk Chunk)
	// OnChunkError receives an embed, validation, or checkpoint error; returning true ends Run.
	OnChunkError func(chunk Chunk, err error) bool
}

// Run embeds texts, which must be distinct, and returns vectors parallel to
// them, or nil when Policy.DiscardVectors is set. Each chunk is also handed to
// OnChunkResolved as it completes. The error result is the first gate error or
// the first chunk error OnChunkError did not waive, and the vectors are nil
// then.
func Run(ctx context.Context, embedder embed.Embedder, cache Cache, texts []string, policy Policy) ([][]float32, error) {
	chunkSize := NormalizeChunkSize(policy.ChunkSize, policy.ChunkFallback)
	indices := arrange(texts, policy.Order)
	orderedTexts := texts
	if policy.Order == LengthStable {
		orderedTexts = make([]string, len(texts))
		for i, idx := range indices {
			orderedTexts[i] = texts[idx]
		}
	}
	var vectors [][]float32
	if !policy.DiscardVectors {
		vectors = make([][]float32, len(texts))
	}
	for start := 0; start < len(indices); start += chunkSize {
		end := min(start+chunkSize, len(indices))
		chunk := Chunk{Indices: indices[start:end], Texts: orderedTexts[start:end]}
		if err := runChunk(ctx, embedder, cache, chunk, policy, vectors); err != nil {
			return nil, err
		}
	}
	return vectors, nil
}

func runChunk(ctx context.Context, embedder embed.Embedder, cache Cache, chunk Chunk, policy Policy, vectors [][]float32) error {
	if policy.Gate != nil {
		if err := policy.Gate(ctx); err != nil {
			return err
		}
	}
	if policy.ChunkNeeded != nil && !policy.ChunkNeeded(chunk.Indices) {
		return nil
	}
	if err := embedChunk(ctx, embedder, cache, &chunk, policy); err != nil {
		if policy.OnChunkError != nil && !policy.OnChunkError(chunk, err) {
			return nil
		}
		return err
	}
	if vectors != nil {
		for i, idx := range chunk.Indices {
			vectors[idx] = chunk.Vectors[i]
		}
	}
	return nil
}

func embedChunk(ctx context.Context, embedder embed.Embedder, cache Cache, chunk *Chunk, policy Policy) error {
	vectors, elapsed, err := embedWithRetry(ctx, embedder, chunk.Texts, policy.Retry)
	if err != nil {
		return err
	}
	chunk.Vectors, chunk.Elapsed = vectors, elapsed
	if policy.Validate != nil {
		if err := policy.Validate(*chunk); err != nil {
			return err
		}
	}
	if policy.OnChunkEmbedded != nil {
		policy.OnChunkEmbedded(*chunk)
	}
	if policy.Checkpoint != nil {
		if err := policy.Checkpoint(*chunk); err != nil {
			return err
		}
	}
	backfill(ctx, cache, *chunk, policy.BackfillCanonicalOnly)
	if policy.OnChunkResolved != nil {
		policy.OnChunkResolved(*chunk)
	}
	return nil
}

func arrange(texts []string, order Order) []int {
	indices := make([]int, len(texts))
	for i := range indices {
		indices[i] = i
	}
	if order == LengthStable {
		slices.SortStableFunc(indices, func(a, b int) int { return cmp.Compare(len(texts[a]), len(texts[b])) })
	}
	return indices
}

func backfill(ctx context.Context, cache Cache, chunk Chunk, canonicalOnly bool) {
	if cache == nil {
		return
	}
	keys, vectors := chunk.Texts, chunk.Vectors
	if canonicalOnly {
		keys, vectors = canonicalVectors(chunk)
	}
	if len(keys) > 0 {
		cache.SetMany(ctx, keys, CanonicalDim, vectors)
	}
}

func canonicalVectors(chunk Chunk) (keys []string, vectors [][]float32) {
	nonCanonical := func(vector []float32) bool { return len(vector) != CanonicalDim }
	if slices.IndexFunc(chunk.Vectors, nonCanonical) == -1 {
		return chunk.Texts, chunk.Vectors
	}
	keys = make([]string, 0, len(chunk.Vectors))
	vectors = make([][]float32, 0, len(chunk.Vectors))
	for i, vector := range chunk.Vectors {
		if !nonCanonical(vector) {
			keys = append(keys, chunk.Texts[i])
			vectors = append(vectors, vector)
		}
	}
	return keys, vectors
}

func embedWithRetry(ctx context.Context, embedder embed.Embedder, texts []string, retry Retry) ([][]float32, time.Duration, error) {
	waitCtx := retry.Ctx //nolint:contextcheck // Retry.Ctx is the caller-supplied retry context and defaults to Run's ctx
	if waitCtx == nil {
		waitCtx = ctx
	}
	wait := retry.Wait
	if wait == nil {
		wait = waitForDelay
	}
	started := time.Now()
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if err := wait(waitCtx, backoffDelay(retry, attempt)); err != nil {
				return nil, 0, err
			}
		}
		vectors, err := embedder.Embed(ctx, texts)
		if err == nil {
			return vectors, time.Since(started), nil
		}
		if retry.MaxRetries > 0 && waitCtx.Err() != nil {
			return nil, 0, waitCtx.Err()
		}
		if attempt >= max(retry.MaxRetries, 0) {
			return nil, 0, err
		}
	}
}

func backoffDelay(retry Retry, attempt int) time.Duration {
	delay := time.Duration(attempt) * retry.BaseDelay
	if retry.Jitter > 0 {
		delay += time.Duration(rand.Int64N(int64(retry.Jitter))) //nolint:gosec // G404: non-security backoff jitter
	}
	return delay
}

func waitForDelay(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"fd-api/embed"
	"fd-api/internal/embedkit"
)

// Default worker parameters. Tests may construct StartQueueWorker with
// different values via the WorkerConfig struct.
const (
	defaultBatchMaxSize   = 32
	defaultBatchMaxTexts  = 128
	defaultBatchWindow    = 10 * time.Millisecond
	maxQueueTEIChunkSize  = embedkit.MaxChunkSize
	canonicalEmbeddingDim = embedkit.CanonicalDim
)

// WorkerObservers holds optional telemetry callbacks invoked by the queue
// worker. Any nil callback is a no-op.
type WorkerObservers struct {
	OnDrain           func(count int)
	OnBatchSize       func(size int)
	OnProcessDuration func(d time.Duration)
}

func (o WorkerObservers) observeDrain(count int) {
	if o.OnDrain != nil && count > 0 {
		o.OnDrain(count)
	}
}

func (o WorkerObservers) observeBatchSize(size int) {
	if o.OnBatchSize != nil {
		o.OnBatchSize(size)
	}
}

func (o WorkerObservers) observeProcessDuration(d time.Duration) {
	if o.OnProcessDuration != nil {
		o.OnProcessDuration(d)
	}
}

// WorkerConfig holds tunable parameters for the queue worker. Zero
// values fall back to defaults via Normalize.
type WorkerConfig struct {
	BatchMaxSize      int
	BatchMaxTexts     int
	BatchWindow       time.Duration
	TEISubBatchSizeFn func() int
	Cache             embedkit.Cache
	Observers         WorkerObservers
}

func resolveQueueTEIChunkSize(fn func() int) int {
	if fn == nil {
		return maxQueueTEIChunkSize
	}
	return embedkit.NormalizeChunkSize(fn(), maxQueueTEIChunkSize)
}

// Normalize fills unset fields with defaults and clamps invalid values.
func (c *WorkerConfig) Normalize() {
	if c.BatchMaxSize <= 0 {
		c.BatchMaxSize = defaultBatchMaxSize
	}
	if c.BatchMaxTexts <= 0 {
		c.BatchMaxTexts = defaultBatchMaxTexts
	}
	if c.BatchWindow <= 0 {
		c.BatchWindow = defaultBatchWindow
	}
}

// StartQueueWorker drains the bounded channel and processes items as
// time-windowed batches capped by cfg.BatchMaxSize items and cfg.BatchMaxTexts
// texts per cycle (always admitting the first item even when it exceeds
// BatchMaxTexts). When cfg.Cache is configured, 100%-cache-hit items complete
// immediately before TEI calls, and remaining unique misses are length-sorted
// and dispatched in chunks of at most 32 texts with per-chunk cache backfill
// and fault isolation. The returned channel closes once the worker goroutine
// has returned, including its shutdown drain.
func StartQueueWorker(
	ctx context.Context,
	store *ResultStore,
	items <-chan Item,
	emb embed.Embedder,
	logger *slog.Logger,
	cfg WorkerConfig,
) <-chan struct{} {
	cfg.Normalize()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runQueueWorker(ctx, store, items, emb, logger, cfg)
	}()
	return done
}

func runQueueWorker(
	ctx context.Context,
	store *ResultStore,
	items <-chan Item,
	emb embed.Embedder,
	logger *slog.Logger,
	cfg WorkerConfig,
) {
	logger.Info("queue worker started",
		"batch_max_size", cfg.BatchMaxSize,
		"batch_max_texts", cfg.BatchMaxTexts,
		"batch_window_ms", cfg.BatchWindow.Milliseconds(),
	)
	var processed int64
	var carry *Item
	defer func() {
		if err := ctx.Err(); err != nil {
			drainMark := 0
			if carry != nil {
				failItem(store, *carry, err, logger)
				carry = nil
				drainMark++
			}
			drainMark += drainRemaining(items, store, err, logger)
			if drainMark > 0 {
				cfg.Observers.observeDrain(drainMark)
				logger.Info("queue worker drained remaining items on shutdown", "count", drainMark)
			}
		}
		logger.Info("queue worker stopped", "processed", processed)
	}()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		firstItem, ok := nextFirstItem(ctx, items, &carry)
		if !ok {
			return
		}
		batch, nextCarry := collectBatch(ctx, items, firstItem, cfg)
		carry = nextCarry

		if err := ctx.Err(); err != nil {
			failBatch(store, batch, err, logger)
			cfg.Observers.observeDrain(len(batch))
			return
		}

		processed += int64(len(batch))
		cfg.Observers.observeDrain(len(batch))
		cfg.Observers.observeBatchSize(len(batch))

		started := time.Now()
		processBatchWithChunkSize(ctx, batch, emb, cfg.Cache, resolveQueueTEIChunkSize(cfg.TEISubBatchSizeFn), func(item Item, res Result) {
			publishResult(store, item, res, logger)
		})
		elapsed := time.Since(started)
		cfg.Observers.observeProcessDuration(elapsed)
		if batchSize := len(batch); batchSize > 1 {
			logger.Info("queue batch processed",
				"size", batchSize,
				"latency_ms", elapsed.Milliseconds(),
			)
		}
	}
}

func nextFirstItem(ctx context.Context, items <-chan Item, carry **Item) (Item, bool) {
	if *carry != nil {
		item := **carry
		*carry = nil
		return item, true
	}
	return awaitFirstItem(ctx, items)
}

func awaitFirstItem(ctx context.Context, items <-chan Item) (Item, bool) {
	select {
	case <-ctx.Done():
		return Item{}, false
	case item, ok := <-items:
		if !ok {
			return Item{}, false
		}
		return item, true
	}
}

func collectBatch(
	ctx context.Context,
	items <-chan Item,
	firstItem Item,
	cfg WorkerConfig,
) (batch []Item, carry *Item) {
	textsInBatch := len(firstItem.Texts)
	if cfg.BatchMaxSize <= 1 || textsInBatch >= cfg.BatchMaxTexts {
		return []Item{firstItem}, nil
	}

	capHint := min(cfg.BatchMaxSize, max(1, cfg.BatchMaxTexts-textsInBatch+1))
	batch = make([]Item, 1, capHint)
	batch[0] = firstItem

	timer := time.NewTimer(cfg.BatchWindow)
	defer timer.Stop()
	for len(batch) < cfg.BatchMaxSize && textsInBatch < cfg.BatchMaxTexts {
		select {
		case <-ctx.Done():
			return batch, nil
		case <-timer.C:
			return batch, nil
		case item, ok := <-items:
			if !ok {
				return batch, nil
			}
			if textsInBatch+len(item.Texts) > cfg.BatchMaxTexts {
				stashed := item
				return batch, &stashed
			}
			batch = append(batch, item)
			textsInBatch += len(item.Texts)
		}
	}
	return batch, nil
}

type batchItemState struct {
	item      Item
	textIDs   []int
	remaining int
	done      bool
}

type batchIndex struct {
	uniqueTexts []string
	waiters     [][]int
	states      []batchItemState
}

func processBatchWithChunkSize(
	ctx context.Context,
	batch []Item,
	emb embed.Embedder,
	cache embedkit.Cache,
	teiChunkSize int,
	onResult func(Item, Result),
) {
	if len(batch) == 0 {
		return
	}
	if err := ctx.Err(); err != nil {
		for i := range batch {
			onResult(batch[i], Result{ID: batch[i].ID, Status: StatusFailed, Err: err})
		}
		return
	}

	idx := indexBatchTexts(batch)
	uniqueVecs := make([][]float32, len(idx.uniqueTexts))
	resolved := make([]bool, len(idx.uniqueTexts))

	hits := embedkit.Lookup(ctx, cache, idx.uniqueTexts, embedkit.LookupPolicy{
		Dim:      canonicalEmbeddingDim,
		HitValid: func(vector []float32) bool { return len(vector) > 0 },
	})
	hitCount := applyCacheHits(hits, idx, uniqueVecs, resolved)
	completeReadyItems(idx.states, uniqueVecs, onResult)

	missIDs := collectUnresolvedIDs(resolved, len(idx.uniqueTexts)-hitCount)
	if len(missIDs) == 0 {
		return
	}
	missTexts := make([]string, len(missIDs))
	for i, id := range missIDs {
		missTexts[i] = idx.uniqueTexts[id]
	}
	if _, err := embedkit.Run(ctx, taggingEmbedder{Embedder: emb}, cache, missTexts, batchEmbedPolicy(ctx, idx, missIDs, uniqueVecs, teiChunkSize, onResult)); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			failRemainingItems(idx.states, ctxErr, onResult)
		}
	}
}

type embedFailure struct{ err error }

func (e *embedFailure) Error() string { return e.err.Error() }

func (e *embedFailure) Unwrap() error { return e.err }

type taggingEmbedder struct{ embed.Embedder }

func (t taggingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	vectors, err := t.Embedder.Embed(ctx, texts)
	if err != nil {
		return nil, &embedFailure{err: err}
	}
	return vectors, nil
}

func batchEmbedPolicy(
	ctx context.Context,
	idx batchIndex,
	missIDs []int,
	uniqueVecs [][]float32,
	teiChunkSize int,
	onResult func(Item, Result),
) embedkit.Policy {
	return embedkit.Policy{
		Order:                 embedkit.LengthStable,
		ChunkSize:             teiChunkSize,
		ChunkFallback:         maxQueueTEIChunkSize,
		BackfillCanonicalOnly: true,
		DiscardVectors:        true,
		Gate:                  func(context.Context) error { return ctx.Err() },
		ChunkNeeded: func(positions []int) bool {
			return chunkHasPendingWaiter(positions, missIDs, idx.waiters, idx.states)
		},
		Validate: func(chunk embedkit.Chunk) error {
			if len(chunk.Vectors) != len(chunk.Texts) {
				return fmt.Errorf("TEI returned %d embeddings for %d inputs", len(chunk.Vectors), len(chunk.Texts))
			}
			return nil
		},
		OnChunkResolved: func(chunk embedkit.Chunk) {
			applyChunkResults(chunk.Indices, missIDs, chunk.Vectors, idx, uniqueVecs, onResult)
		},
		OnChunkError: func(chunk embedkit.Chunk, err error) bool {
			var failure *embedFailure
			if errors.As(err, &failure) {
				if ctx.Err() != nil {
					return true
				}
				failChunkWaiters(chunk.Indices, missIDs, idx.waiters, idx.states, fmt.Errorf("batch TEI call failed: %w", failure.err), onResult)
				return false
			}
			failChunkWaiters(chunk.Indices, missIDs, idx.waiters, idx.states, err, onResult)
			return ctx.Err() != nil
		},
	}
}

func indexBatchTexts(batch []Item) batchIndex {
	totalSlots := 0
	for i := range batch {
		totalSlots += len(batch[i].Texts)
	}
	uniqueTexts := make([]string, 0, totalSlots)
	waiters := make([][]int, 0, totalSlots)
	textToID := make(map[string]int, totalSlots)
	states := make([]batchItemState, len(batch))

	for i, item := range batch {
		textIDs := make([]int, len(item.Texts))
		remaining := 0
		for j, text := range item.Texts {
			id, exists := textToID[text]
			if !exists {
				id = len(uniqueTexts)
				textToID[text] = id
				uniqueTexts = append(uniqueTexts, text)
				waiters = append(waiters, nil)
			}
			textIDs[j] = id
			if len(waiters[id]) == 0 || waiters[id][len(waiters[id])-1] != i {
				waiters[id] = append(waiters[id], i)
				remaining++
			}
		}
		states[i] = batchItemState{
			item:      item,
			textIDs:   textIDs,
			remaining: remaining,
		}
	}
	return batchIndex{
		uniqueTexts: uniqueTexts,
		waiters:     waiters,
		states:      states,
	}
}

func applyCacheHits(hits map[int][]float32, idx batchIndex, uniqueVecs [][]float32, resolved []bool) int {
	applied := 0
	for id, vec := range hits {
		if id < 0 || id >= len(uniqueVecs) {
			continue
		}
		uniqueVecs[id] = vec
		resolved[id] = true
		applied++
		for _, itemIdx := range idx.waiters[id] {
			idx.states[itemIdx].remaining--
		}
	}
	return applied
}

func completeReadyItems(states []batchItemState, uniqueVecs [][]float32, onResult func(Item, Result)) {
	for i := range states {
		if states[i].done || states[i].remaining > 0 {
			continue
		}
		states[i].done = true
		onResult(states[i].item, buildItemResult(states[i].item, states[i].textIDs, uniqueVecs))
	}
}

func collectUnresolvedIDs(resolved []bool, missCount int) []int {
	if missCount <= 0 {
		return nil
	}
	missIDs := make([]int, 0, missCount)
	for id, ok := range resolved {
		if !ok {
			missIDs = append(missIDs, id)
		}
	}
	return missIDs
}

func chunkHasPendingWaiter(positions, missIDs []int, waiters [][]int, states []batchItemState) bool {
	for _, position := range positions {
		id := missIDs[position]
		for _, itemIdx := range waiters[id] {
			if !states[itemIdx].done {
				return true
			}
		}
	}
	return false
}

func applyChunkResults(
	positions []int,
	missIDs []int,
	embs [][]float32,
	idx batchIndex,
	uniqueVecs [][]float32,
	onResult func(Item, Result),
) {
	for i, position := range positions {
		id := missIDs[position]
		uniqueVecs[id] = embs[i]
		for _, itemIdx := range idx.waiters[id] {
			state := &idx.states[itemIdx]
			if state.done {
				continue
			}
			state.remaining--
			if state.remaining == 0 {
				state.done = true
				onResult(state.item, buildItemResult(state.item, state.textIDs, uniqueVecs))
			}
		}
	}
}

func failChunkWaiters(
	positions []int,
	missIDs []int,
	waiters [][]int,
	states []batchItemState,
	err error,
	onResult func(Item, Result),
) {
	for _, position := range positions {
		id := missIDs[position]
		for _, itemIdx := range waiters[id] {
			state := &states[itemIdx]
			if state.done {
				continue
			}
			state.done = true
			onResult(state.item, Result{ID: state.item.ID, Status: StatusFailed, Err: err})
		}
	}
}

func failRemainingItems(states []batchItemState, err error, onResult func(Item, Result)) {
	for i := range states {
		if states[i].done {
			continue
		}
		states[i].done = true
		onResult(states[i].item, Result{ID: states[i].item.ID, Status: StatusFailed, Err: err})
	}
}

func buildItemResult(item Item, textIDs []int, uniqueVecs [][]float32) Result {
	itemSlice := make([][]float32, len(textIDs))
	for j, id := range textIDs {
		itemSlice[j] = uniqueVecs[id]
	}
	if !validBackendDimensions(itemSlice, item.Dims) {
		return Result{
			ID:     item.ID,
			Status: StatusFailed,
			Err:    errors.New("TEI returned an invalid embedding dimension"),
		}
	}
	for j := range item.Texts {
		itemSlice[j] = truncateToDims(itemSlice[j], item.Dims)
	}
	promptTokens := embed.EstimatePromptTokens(item.Texts...)
	return Result{
		ID:             item.ID,
		Status:         StatusCompleted,
		Embeddings:     itemSlice,
		Dims:           item.Dims,
		EncodingFormat: item.EncodingFormat,
		PromptTokens:   promptTokens,
	}
}

func validBackendDimensions(vectors [][]float32, dims int) bool {
	for _, vector := range vectors {
		if (dims == 512 && len(vector) < 512) || (dims == 1024 && len(vector) != 1024) {
			return false
		}
	}
	return true
}

func truncateToDims(emb []float32, dims int) []float32 {
	if dims == 512 && len(emb) >= 512 {
		return emb[:512:512]
	}
	if len(emb) == dims {
		return emb[:dims:dims]
	}
	return emb
}

func publishResult(store *ResultStore, item Item, res Result, logger *slog.Logger) {
	res.CompletedAt = time.Now().UnixNano()
	res.CreatedAt = item.CreatedAt
	store.CompleteExisting(item.ID, &res)
	sendResponse(item, res, logger)
}

func failItem(store *ResultStore, item Item, err error, logger *slog.Logger) {
	publishResult(store, item, Result{
		ID:     item.ID,
		Status: StatusFailed,
		Err:    err,
	}, logger)
}

func failBatch(store *ResultStore, batch []Item, err error, logger *slog.Logger) {
	for i := range batch {
		failItem(store, batch[i], err, logger)
	}
}

func sendResponse(item Item, res Result, logger *slog.Logger) {
	if item.Response == nil {
		return
	}
	select {
	case item.Response <- res:
	default:
		logger.Warn("queue response not delivered", "id", item.ID, "reason", "receiver not ready")
	}
}

// drainRemaining marks all queued items as failed with the given context
// error. Used during shutdown so pollers don't block on items that will
// never complete.
func drainRemaining(items <-chan Item, store *ResultStore, err error, logger *slog.Logger) int {
	count := 0
	for {
		select {
		case item, ok := <-items:
			if !ok {
				return count
			}
			failItem(store, item, err, logger)
			count++
		default:
			return count
		}
	}
}

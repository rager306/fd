package queue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"fd-api/embed"
)

// Default worker parameters. Tests may construct StartQueueWorker with
// different values via the WorkerConfig struct.
const (
	defaultBatchMaxSize   = 32
	defaultBatchMaxTexts  = 128
	defaultBatchWindow    = 10 * time.Millisecond
	maxQueueTEIChunkSize  = 32
	canonicalEmbeddingDim = 1024
)

// Cache provides canonical 1024-dimension cache lookups and pipelined backfill
// for the queue worker without importing the cache package directly.
type Cache interface {
	GetManyIfPresent(ctx context.Context, keys []string, dim int) map[int][]float32
	SetMany(ctx context.Context, keys []string, dim int, embs [][]float32)
}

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
	BatchMaxSize  int
	BatchMaxTexts int
	BatchWindow   time.Duration
	Cache         Cache
	Observers     WorkerObservers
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
	itemsClosed := false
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

		firstItem, ok := nextFirstItem(ctx, items, &carry, &itemsClosed)
		if !ok {
			return
		}
		batch, nextCarry, closed := collectBatch(ctx, items, firstItem, itemsClosed, cfg)
		carry = nextCarry
		itemsClosed = closed

		if err := ctx.Err(); err != nil {
			failBatch(store, batch, err, logger)
			cfg.Observers.observeDrain(len(batch))
			return
		}

		processed += int64(len(batch))
		cfg.Observers.observeDrain(len(batch))
		cfg.Observers.observeBatchSize(len(batch))

		started := time.Now()
		processBatchWithCallback(ctx, batch, emb, cfg.Cache, func(item Item, res Result) {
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

func nextFirstItem(ctx context.Context, items <-chan Item, carry **Item, itemsClosed *bool) (Item, bool) {
	if *carry != nil {
		item := **carry
		*carry = nil
		return item, true
	}
	if *itemsClosed {
		return Item{}, false
	}
	item, ok := awaitFirstItem(ctx, items)
	if !ok && ctx.Err() == nil {
		*itemsClosed = true
	}
	return item, ok
}

// awaitFirstItem blocks until a new item arrives, ctx is cancelled, or
// the channel is closed. Returns (item, true) on success, (_, false) when
// the worker should exit.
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

// collectBatch adds items to batch up to cfg.BatchMaxSize items and
// cfg.BatchMaxTexts total texts, or until cfg.BatchWindow elapses. The first
// item is always admitted even when len(firstItem.Texts) > cfg.BatchMaxTexts.
// If a subsequent item would exceed cfg.BatchMaxTexts, it is returned in carry
// for the next cycle.
func collectBatch(
	ctx context.Context,
	items <-chan Item,
	firstItem Item,
	itemsClosed bool,
	cfg WorkerConfig,
) (batch []Item, carry *Item, closed bool) {
	batch = []Item{firstItem}
	textsInBatch := len(firstItem.Texts)
	if itemsClosed || len(batch) >= cfg.BatchMaxSize || textsInBatch >= cfg.BatchMaxTexts {
		return batch, nil, itemsClosed
	}

	timer := time.NewTimer(cfg.BatchWindow)
	defer timer.Stop()
	for len(batch) < cfg.BatchMaxSize && textsInBatch < cfg.BatchMaxTexts {
		select {
		case <-ctx.Done():
			return batch, nil, false
		case <-timer.C:
			return batch, nil, false
		case item, ok := <-items:
			if !ok {
				return batch, nil, true
			}
			if textsInBatch+len(item.Texts) > cfg.BatchMaxTexts {
				stashed := item
				return batch, &stashed, false
			}
			batch = append(batch, item)
			textsInBatch += len(item.Texts)
		}
	}
	return batch, nil, false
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

// processBatch processes batch without a cache and returns per-item results in
// batch order.
func processBatch(ctx context.Context, batch []Item, emb embed.Embedder) []Result {
	results := make([]Result, len(batch))
	indexByID := make(map[string]int, len(batch))
	for i := range batch {
		indexByID[batch[i].ID] = i
	}
	processBatchWithCallback(ctx, batch, emb, nil, func(item Item, res Result) {
		if idx, ok := indexByID[item.ID]; ok {
			results[idx] = res
		}
	})
	return results
}

func processBatchWithCallback(
	ctx context.Context,
	batch []Item,
	emb embed.Embedder,
	cache Cache,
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

	if cache != nil && len(idx.uniqueTexts) > 0 {
		hits := cache.GetManyIfPresent(ctx, idx.uniqueTexts, canonicalEmbeddingDim)
		applyCacheHits(hits, idx, uniqueVecs, resolved)
	}
	completeReadyItems(idx.states, uniqueVecs, onResult)

	missIDs := collectUnresolvedIDs(resolved)
	if len(missIDs) == 0 {
		return
	}
	slices.SortStableFunc(missIDs, func(a, b int) int {
		return cmp.Compare(len(idx.uniqueTexts[a]), len(idx.uniqueTexts[b]))
	})

	for chunkStart := 0; chunkStart < len(missIDs); chunkStart += maxQueueTEIChunkSize {
		if err := ctx.Err(); err != nil {
			failRemainingItems(idx.states, err, onResult)
			return
		}
		chunkEnd := min(chunkStart+maxQueueTEIChunkSize, len(missIDs))
		chunkIDs := missIDs[chunkStart:chunkEnd]
		if !chunkHasPendingWaiter(chunkIDs, idx.waiters, idx.states) {
			continue
		}
		if stop := processTEIChunk(ctx, chunkIDs, idx, uniqueVecs, emb, cache, onResult); stop {
			failRemainingItems(idx.states, ctx.Err(), onResult)
			return
		}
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

func applyCacheHits(hits map[int][]float32, idx batchIndex, uniqueVecs [][]float32, resolved []bool) {
	for id, vec := range hits {
		if id < 0 || id >= len(uniqueVecs) || len(vec) == 0 {
			continue
		}
		uniqueVecs[id] = vec
		resolved[id] = true
		for _, itemIdx := range idx.waiters[id] {
			idx.states[itemIdx].remaining--
		}
	}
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

func collectUnresolvedIDs(resolved []bool) []int {
	var missIDs []int
	for id, ok := range resolved {
		if !ok {
			missIDs = append(missIDs, id)
		}
	}
	return missIDs
}

func chunkHasPendingWaiter(chunkIDs []int, waiters [][]int, states []batchItemState) bool {
	for _, id := range chunkIDs {
		for _, itemIdx := range waiters[id] {
			if !states[itemIdx].done {
				return true
			}
		}
	}
	return false
}

func processTEIChunk(
	ctx context.Context,
	chunkIDs []int,
	idx batchIndex,
	uniqueVecs [][]float32,
	emb embed.Embedder,
	cache Cache,
	onResult func(Item, Result),
) bool {
	chunkTexts := make([]string, len(chunkIDs))
	for i, id := range chunkIDs {
		chunkTexts[i] = idx.uniqueTexts[id]
	}

	embs, err := emb.Embed(ctx, chunkTexts)
	if err != nil {
		if ctx.Err() != nil {
			return true
		}
		failChunkWaiters(chunkIDs, idx.waiters, idx.states, fmt.Errorf("batch TEI call failed: %w", err), onResult)
		return false
	}
	if len(embs) != len(chunkTexts) {
		mismatchErr := fmt.Errorf("TEI returned %d embeddings for %d inputs", len(embs), len(chunkTexts))
		failChunkWaiters(chunkIDs, idx.waiters, idx.states, mismatchErr, onResult)
		return false
	}

	backfillCanonical(ctx, cache, chunkTexts, embs)
	applyChunkResults(chunkIDs, embs, idx, uniqueVecs, onResult)
	return false
}

func backfillCanonical(ctx context.Context, cache Cache, chunkTexts []string, embs [][]float32) {
	if cache == nil {
		return
	}
	keys := make([]string, 0, len(chunkTexts))
	vecs := make([][]float32, 0, len(embs))
	for i, vec := range embs {
		if len(vec) != canonicalEmbeddingDim {
			continue
		}
		keys = append(keys, chunkTexts[i])
		vecs = append(vecs, vec)
	}
	if len(keys) > 0 {
		cache.SetMany(ctx, keys, canonicalEmbeddingDim, vecs)
	}
}

func applyChunkResults(
	chunkIDs []int,
	embs [][]float32,
	idx batchIndex,
	uniqueVecs [][]float32,
	onResult func(Item, Result),
) {
	for i, id := range chunkIDs {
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
	chunkIDs []int,
	waiters [][]int,
	states []batchItemState,
	err error,
	onResult func(Item, Result),
) {
	for _, id := range chunkIDs {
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
	promptTokens := 0
	for j, text := range item.Texts {
		itemSlice[j] = truncateToDims(itemSlice[j], item.Dims)
		promptTokens += len(text) / 4
	}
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

// truncateToDims mirrors the sync path: a 512-dimension request returns the
// leading 512 components of the model output with clipped capacity.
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
		logger.Warn("queue drain response channel closed", "id", item.ID)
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

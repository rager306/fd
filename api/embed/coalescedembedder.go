package embed

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"fd-api/internal/reqctx"
)

// coalesceBatchMaxTexts is the hard cap per TEI batch sent to the downstream
// embedder. Aligned with the TEI max_client_batch_size of 32, this limit
// counts unique individual texts rather than jobs so large requests cannot
// overflow TEI's input capacity.
const (
	coalesceBatchMaxTexts       = 32
	defaultMaxConcurrentFlushes = 4
)

// CoalesceObservers carries optional metrics hooks for CoalescingEmbedder.
// Any nil field is a no-op.
type CoalesceObservers struct {
	OnBatchFlush func(jobs, rawInputs, uniqueInputs int)
}

// CoalesceOptions configures optional observers and adaptive batch cap for
// CoalescingEmbedder.
type CoalesceOptions struct {
	Observers       CoalesceObservers
	MaxBatchTextsFn func() int
}

// coalescedJob represents one caller waiting for an embedding result.
type coalescedJob struct {
	ctx    context.Context
	texts  []string
	result chan coalescedResult
}

type coalescedResult struct {
	embeddings [][]float32
	err        error
}

// CoalescingEmbedder wraps an underlying Embedder with time-windowed batching.
// Concurrent calls to Embed within window are merged into a single downstream
// call (up to coalesceBatchMaxTexts unique inputs), deduplicating repeated
// texts within a batch and dispatching ready batches asynchronously with
// bounded concurrency so in-flight TEI calls do not head-of-line block new
// arrivals.
type CoalescingEmbedder struct {
	inner           Embedder
	jobs            chan coalescedJob
	stopCh          chan struct{}
	runDone         chan struct{}
	sem             chan struct{}
	window          time.Duration
	observers       CoalesceObservers
	maxBatchTextsFn func() int

	closeOnce sync.Once
	// ctx bounds the downstream calls issued by the batcher. It is cancelled by
	// Close so a shutting-down process does not keep issuing TEI requests.
	ctx    context.Context
	cancel context.CancelFunc
}

// NewCoalescingEmbedder starts a background batcher and returns a wrapper.
// window is the per-batch collection interval. Set to 0 to disable coalescing
// (Embed calls pass through directly to inner).
func NewCoalescingEmbedder(inner Embedder, window time.Duration) *CoalescingEmbedder {
	return NewCoalescingEmbedderWithOptions(inner, window, CoalesceOptions{})
}

// NewCoalescingEmbedderWithObservers starts a background batcher with optional
// observability hooks wired before the collector goroutine begins running.
func NewCoalescingEmbedderWithObservers(inner Embedder, window time.Duration, obs CoalesceObservers) *CoalescingEmbedder {
	return NewCoalescingEmbedderWithOptions(inner, window, CoalesceOptions{Observers: obs})
}

// NewCoalescingEmbedderWithOptions starts a background batcher with optional
// observers and a dynamic per-batch unique-text cap (clamped to [1, 32]).
func NewCoalescingEmbedderWithOptions(inner Embedder, window time.Duration, opts CoalesceOptions) *CoalescingEmbedder {
	if inner == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &CoalescingEmbedder{
		inner:           inner,
		jobs:            make(chan coalescedJob),
		stopCh:          make(chan struct{}),
		runDone:         make(chan struct{}),
		sem:             make(chan struct{}, defaultMaxConcurrentFlushes),
		window:          window,
		observers:       opts.Observers,
		maxBatchTextsFn: opts.MaxBatchTextsFn,
		ctx:             ctx,
		cancel:          cancel,
	}
	if window > 0 {
		go c.run()
	} else {
		close(c.runDone)
	}
	return c
}

func (c *CoalescingEmbedder) effectiveMaxBatchTexts() int {
	if c.maxBatchTextsFn == nil {
		return coalesceBatchMaxTexts
	}
	n := c.maxBatchTextsFn()
	if n <= 0 || n > coalesceBatchMaxTexts {
		return coalesceBatchMaxTexts
	}
	return n
}

// Close shuts down the background batcher idempotently: it stops accepting
// jobs, cancels in-flight downstream calls, and waits for the collector and all
// in-flight flush goroutines to exit. Safe to call concurrently with Embed.
func (c *CoalescingEmbedder) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.cancel()
		close(c.stopCh)
	})
	<-c.runDone
}

// Embed satisfies the Embedder interface. When coalescing is active (window > 0)
// and texts is non-empty, the call is enqueued into the background batcher.
// Zero-window or empty-input calls pass through directly to inner.
func (c *CoalescingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if c.window <= 0 || len(texts) == 0 {
		return c.inner.Embed(ctx, texts)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := make(chan coalescedResult, 1)
	job := coalescedJob{
		ctx:    ctx,
		texts:  slices.Clone(texts),
		result: result,
	}
	select {
	case c.jobs <- job:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.stopCh:
		return nil, context.Canceled
	}
	select {
	case r := <-result:
		return r.embeddings, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.stopCh:
		select {
		case r := <-result:
			return r.embeddings, r.err
		default:
			return nil, context.Canceled
		}
	}
}

func (c *CoalescingEmbedder) run() {
	var flushWg sync.WaitGroup
	defer func() {
		flushWg.Wait()
		close(c.runDone)
	}()

	timer := time.NewTimer(c.window)
	timer.Stop()
	seen := make(map[string]struct{}, coalesceBatchMaxTexts)
	localSeen := make(map[string]struct{}, coalesceBatchMaxTexts)

	for {
		var first coalescedJob
		select {
		case first = <-c.jobs:
		case <-c.stopCh:
			return
		}

		batch := []coalescedJob{first}
		clear(seen)
		addTexts(seen, first.texts)
		if !c.collectAndDispatch(batch, seen, localSeen, timer, &flushWg) {
			return
		}
	}
}

func (c *CoalescingEmbedder) collectAndDispatch(
	batch []coalescedJob,
	seen map[string]struct{},
	localSeen map[string]struct{},
	timer *time.Timer,
	flushWg *sync.WaitGroup,
) bool {
	maxTexts := c.effectiveMaxBatchTexts()
	if len(seen) >= maxTexts {
		return c.dispatch(batch, flushWg)
	}
	timer.Reset(c.window)
	defer timer.Stop()

	for len(seen) < maxTexts {
		select {
		case <-c.stopCh:
			failBatch(batch, context.Canceled)
			return false
		case next := <-c.jobs:
			maxTexts = c.effectiveMaxBatchTexts()
			added := countNewTexts(seen, localSeen, next.texts)
			if len(batch) > 0 && len(seen)+added > maxTexts {
				if !c.dispatch(batch, flushWg) {
					failBatch([]coalescedJob{next}, context.Canceled)
					return false
				}
				batch = []coalescedJob{next}
				clear(seen)
				addTexts(seen, next.texts)
				timer.Stop()
				if len(seen) >= maxTexts {
					return c.dispatch(batch, flushWg)
				}
				timer.Reset(c.window)
				continue
			}
			batch = append(batch, next)
			addTexts(seen, next.texts)
		case <-timer.C:
			return c.dispatch(batch, flushWg)
		}
	}
	return c.dispatch(batch, flushWg)
}

func (c *CoalescingEmbedder) dispatch(batch []coalescedJob, flushWg *sync.WaitGroup) bool {
	if len(batch) == 0 {
		return true
	}
	select {
	case c.sem <- struct{}{}:
	case <-c.stopCh:
		failBatch(batch, context.Canceled)
		return false
	}
	flushWg.Add(1)
	go func(jobs []coalescedJob) {
		defer flushWg.Done()
		defer func() { <-c.sem }()
		c.flushBatch(jobs)
	}(batch)
	return true
}

func (c *CoalescingEmbedder) flushBatch(batch []coalescedJob) {
	if len(batch) == 0 {
		return
	}
	live := filterLiveJobs(batch)
	if len(live) == 0 {
		return
	}
	uniqueTexts, jobIndices, rawInputs := deduplicateBatch(live)
	if c.observers.OnBatchFlush != nil {
		c.observers.OnBatchFlush(len(live), rawInputs, len(uniqueTexts))
	}

	batchCtx, batchStats, cleanup := deriveBatchContext(c.ctx, live)
	defer cleanup()

	embs, err := c.inner.Embed(batchCtx, uniqueTexts)
	if batchStats != nil {
		_, attempts, duration := batchStats.Snapshot()
		distributeTEIStats(live, attempts, duration)
	}
	if err != nil {
		failBatch(live, err)
		return
	}
	if len(embs) != len(uniqueTexts) {
		failBatch(live, fmt.Errorf("%w: expected %d, got %d", ErrWrongEmbeddingCount, len(uniqueTexts), len(embs)))
		return
	}

	for i, j := range live {
		idxs := jobIndices[i]
		slice := make([][]float32, len(idxs))
		for k, uidx := range idxs {
			slice[k] = embs[uidx]
		}
		j.result <- coalescedResult{embeddings: slice}
	}
}

func filterLiveJobs(batch []coalescedJob) []coalescedJob {
	live := make([]coalescedJob, 0, len(batch))
	for _, j := range batch {
		if j.ctx != nil {
			if err := j.ctx.Err(); err != nil {
				j.result <- coalescedResult{err: err}
				continue
			}
		}
		live = append(live, j)
	}
	return live
}

func deriveBatchContext(parent context.Context, jobs []coalescedJob) (batchCtx context.Context, batchStats *reqctx.RequestStats, cleanup func()) {
	if len(jobs) == 1 && jobs[0].ctx != nil {
		// Preserve the sole caller's values and deadline (e.g. request ID) while
		// still canceling the downstream call when the coalescer shuts down.
		derivedCtx, cancel := context.WithCancelCause(jobs[0].ctx)
		stop := context.AfterFunc(parent, func() {
			cancel(context.Cause(parent))
		})
		return derivedCtx, nil, func() {
			stop()
			cancel(nil)
		}
	}
	if len(jobs) <= 1 {
		return parent, nil, func() {}
	}
	// Multiple callers share one downstream call. Never copy any caller's
	// request ID; collect TEI telemetry in a separate shared collector and
	// distribute it to each unique participant after the call completes.
	batchStats = reqctx.NewRequestStats()
	for _, j := range jobs {
		if j.ctx == nil || j.ctx.Done() == nil {
			return reqctx.WithRequestStats(parent, batchStats), batchStats, func() {}
		}
	}
	derivedCtx, cancel := context.WithCancelCause(parent)
	derivedCtx = reqctx.WithRequestStats(derivedCtx, batchStats)
	var active atomic.Int64
	active.Store(int64(len(jobs)))
	stops := make([]func() bool, len(jobs))
	for i, j := range jobs {
		ctx := j.ctx
		stops[i] = context.AfterFunc(ctx, func() {
			if active.Add(-1) == 0 {
				cancel(context.Cause(ctx))
			}
		})
	}
	return derivedCtx, batchStats, func() {
		for _, stop := range stops {
			stop()
		}
		cancel(nil)
	}
}

func distributeTEIStats(jobs []coalescedJob, attempts int, duration time.Duration) {
	if attempts == 0 && duration == 0 {
		return
	}
	seen := make(map[*reqctx.RequestStats]struct{}, len(jobs))
	for _, j := range jobs {
		if j.ctx == nil {
			continue
		}
		stats := reqctx.RequestStatsFromContext(j.ctx)
		if stats == nil {
			continue
		}
		if _, ok := seen[stats]; ok {
			continue
		}
		seen[stats] = struct{}{}
		stats.AddTEIStats(attempts, duration)
	}
}

func deduplicateBatch(batch []coalescedJob) (uniqueTexts []string, jobIndices [][]int, rawInputs int) {
	for _, j := range batch {
		rawInputs += len(j.texts)
	}
	uniqueTexts = make([]string, 0, min(rawInputs, coalesceBatchMaxTexts))
	indexByText := make(map[string]int, min(rawInputs, coalesceBatchMaxTexts))
	jobIndices = make([][]int, len(batch))

	for i, j := range batch {
		idxs := make([]int, len(j.texts))
		for k, text := range j.texts {
			uidx, ok := indexByText[text]
			if !ok {
				uidx = len(uniqueTexts)
				indexByText[text] = uidx
				uniqueTexts = append(uniqueTexts, text)
			}
			idxs[k] = uidx
		}
		jobIndices[i] = idxs
	}
	return uniqueTexts, jobIndices, rawInputs
}

func failBatch(batch []coalescedJob, err error) {
	for _, j := range batch {
		j.result <- coalescedResult{err: err}
	}
}

func countNewTexts(seen, local map[string]struct{}, texts []string) int {
	switch len(texts) {
	case 0:
		return 0
	case 1:
		if _, ok := seen[texts[0]]; ok {
			return 0
		}
		return 1
	}
	clear(local)
	added := 0
	for _, t := range texts {
		if _, ok := seen[t]; ok {
			continue
		}
		if _, ok := local[t]; ok {
			continue
		}
		local[t] = struct{}{}
		added++
	}
	return added
}

func addTexts(seen map[string]struct{}, texts []string) {
	for _, t := range texts {
		seen[t] = struct{}{}
	}
}

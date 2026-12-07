package queue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type fakeEmbedder struct {
	calls   atomic.Int64
	delay   time.Duration
	returns [][]float32
	err     error
	// Captures the number of texts seen in each Embed call (last value wins).
	lastBatchSize atomic.Int64
	// shortBy drops that many embeddings from the response, simulating a
	// backend that returns fewer vectors than inputs.
	shortBy int
}

func (f *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	f.calls.Add(1)
	f.lastBatchSize.Store(int64(len(texts)))
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		if i < len(f.returns) {
			out[i] = f.returns[i]
		} else {
			out[i] = make([]float32, 1024)
			out[i][0] = float32(i)
		}
	}
	if f.shortBy > 0 && f.shortBy < len(out) {
		out = out[:len(out)-f.shortBy]
	}
	return out, nil
}

func makeItem(id string, texts []string) Item {
	return Item{
		ID:        id,
		Texts:     texts,
		Dims:      1024,
		Response:  make(chan Result, 1),
		SubmitCtx: context.Background(),
		CreatedAt: time.Now().UnixNano(),
	}
}

func TestWorkerProcessesSingleItem(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()
	items := make(chan Item, 1)
	emb := &fakeEmbedder{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  10 * time.Millisecond,
	})

	item := makeItem("test-1", []string{"hello", "world"})
	items <- item

	select {
	case res := <-item.Response:
		if res.Status != StatusCompleted {
			t.Fatalf("status = %s, want completed", res.Status)
		}
		if len(res.Embeddings) != 2 {
			t.Fatalf("embeddings = %d, want 2", len(res.Embeddings))
		}
		if emb.calls.Load() != 1 {
			t.Fatalf("embedder calls = %d, want 1", emb.calls.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not complete within 2s")
	}
}

func TestWorkerHandlesEmbedError(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()
	items := make(chan Item, 1)
	emb := &fakeEmbedder{err: errors.New("boom")}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  10 * time.Millisecond,
	})

	item := makeItem("test-err-0000000", []string{"x"})
	if !store.ReservePending(item.ID, item.CreatedAt, len(item.Texts), item.Dims) {
		t.Fatal("reserve failed")
	}
	items <- item

	select {
	case res := <-item.Response:
		if res.Status != StatusFailed {
			t.Fatalf("status = %s, want failed", res.Status)
		}
		if res.Err == nil {
			t.Fatal("err should be populated")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not process within 2s")
	}

	got, ok := store.Get("test-err-0000000")
	if !ok {
		t.Fatal("result not in store")
	}
	if got.Status != StatusFailed {
		t.Fatalf("store status = %s, want failed", got.Status)
	}
}

func TestWorkerStopsOnContextCancel(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()
	items := make(chan Item, 4)
	emb := &fakeEmbedder{delay: 50 * time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  10 * time.Millisecond,
	})

	item := makeItem("test-cancel-0000", []string{"x"})
	if !store.ReservePending(item.ID, item.CreatedAt, len(item.Texts), item.Dims) {
		t.Fatal("reserve failed")
	}
	items <- item
	cancel()

	// Either: worker was processing item and ctx fires mid-TEI → failed,
	// or: worker was in drain mode → also failed with ctx.Canceled.
	select {
	case res := <-item.Response:
		if res.Status != StatusFailed {
			t.Fatalf("status = %s, want failed", res.Status)
		}
	case <-time.After(2 * time.Second):
		got, ok := store.Get("test-cancel-0000")
		if !ok || got.Status != StatusFailed {
			t.Fatal("worker did not record failed result on cancel")
		}
	}
}

// TestWorkerBatchesMultipleItems proves the time-windowed coalescing:
// submit 3 items quickly, expect 1 TEI call with 3 texts combined.
func TestWorkerBatchesMultipleItems(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()
	items := make(chan Item, 8)
	emb := &fakeEmbedder{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  50 * time.Millisecond, // wide window to catch all 3
	})

	it1 := makeItem("b1", []string{"a"})
	it2 := makeItem("b2", []string{"b"})
	it3 := makeItem("b3", []string{"c"})
	items <- it1
	items <- it2
	items <- it3

	// Read individual response channels.
	for _, it := range []*Item{&it1, &it2, &it3} {
		select {
		case res := <-it.Response:
			if res.Status != StatusCompleted {
				t.Fatalf("status = %s, want completed", res.Status)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout waiting for %s", it.ID)
		}
	}

	// Core assertion: all three items were batched into ONE TEI call.
	if emb.calls.Load() != 1 {
		t.Fatalf("embedder calls = %d, want 1 (batched)", emb.calls.Load())
	}
	if got := emb.lastBatchSize.Load(); got != 3 {
		t.Fatalf("batch size = %d, want 3", got)
	}
}

// TestWorkerRespectsMaxBatchSize verifies that batch cap is enforced even
// when many items arrive in the same window.
func TestWorkerRespectsMaxBatchSize(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()
	items := make(chan Item, 20)
	emb := &fakeEmbedder{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize: 4,
		BatchWindow:  50 * time.Millisecond,
	})

	// Submit 8 items. With maxBatchSize=4 and a wide window, expect 2
	// TEI calls each with 4 texts.
	for i := 0; i < 8; i++ {
		items <- makeItem(string(rune('A'+i)), []string{"x"})
	}

	time.Sleep(200 * time.Millisecond)
	if got := emb.calls.Load(); got != 2 {
		t.Fatalf("embedder calls = %d, want 2", got)
	}
}

// A backend that returns fewer vectors than inputs must fail the whole batch;
// previously the tail items were marked completed with nil vectors.
func TestWorkerFailsBatchOnResponseCountMismatch(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()
	items := make(chan Item, 1)
	emb := &fakeEmbedder{shortBy: 1}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  10 * time.Millisecond,
	})

	item := makeItem("short-1", []string{"a", "b"})
	items <- item

	select {
	case res := <-item.Response:
		if res.Status != StatusFailed {
			t.Fatalf("status = %s, want failed", res.Status)
		}
		if res.Err == nil {
			t.Fatal("failed result carries no error")
		}
		if res.Embeddings != nil {
			t.Fatalf("failed result carries embeddings: %v", res.Embeddings)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not complete within 2s")
	}
}

func TestWorkerRejectsMalformedVector(t *testing.T) {
	item := makeItem("bad-vector", []string{"x"})
	results := processBatch(context.Background(), []Item{item}, &fakeEmbedder{returns: [][]float32{make([]float32, 1025)}})
	if len(results) != 1 || results[0].Status != StatusFailed || results[0].Embeddings != nil {
		t.Fatalf("malformed backend vector accepted: %+v", results)
	}
	item.Dims = 512
	for _, n := range []int{512, 1024, 2048} {
		results = processBatch(context.Background(), []Item{item}, &fakeEmbedder{returns: [][]float32{make([]float32, n)}})
		if results[0].Status != StatusCompleted || len(results[0].Embeddings[0]) != 512 {
			t.Fatalf("512-dimension request rejected vector of length %d", n)
		}
	}
	results = processBatch(context.Background(), []Item{item}, &fakeEmbedder{returns: [][]float32{make([]float32, 511)}})
	if results[0].Status != StatusFailed {
		t.Fatal("accepted short 512-dimension vector")
	}
}

// The result must report the dimensions and wire format the caller asked for,
// and account for prompt tokens instead of leaving usage at zero.
func TestWorkerHonoursRequestedDimensionsAndCountsTokens(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()
	items := make(chan Item, 1)
	full := make([]float32, 1024)
	for i := range full {
		full[i] = float32(i)
	}
	emb := &fakeEmbedder{returns: [][]float32{full}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  10 * time.Millisecond,
	})

	item := makeItem("dims-1", []string{"0123456789abcdefghij"})
	item.Dims = 512
	item.EncodingFormat = "base64"
	items <- item

	select {
	case res := <-item.Response:
		if res.Status != StatusCompleted {
			t.Fatalf("status = %s, want completed", res.Status)
		}
		if len(res.Embeddings) != 1 {
			t.Fatalf("embeddings = %d, want 1", len(res.Embeddings))
		}
		if got := len(res.Embeddings[0]); got != 512 {
			t.Fatalf("vector dims = %d, want 512", got)
		}
		if res.Dims != 512 {
			t.Fatalf("reported dims = %d, want 512", res.Dims)
		}
		if res.EncodingFormat != "base64" {
			t.Fatalf("encoding format = %q, want base64", res.EncodingFormat)
		}
		if res.PromptTokens == 0 {
			t.Fatal("prompt tokens = 0, want a non-zero count")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not complete within 2s")
	}
}

// The window must hold the batch open: an item that arrives after the first one
// but inside the window still joins the same TEI call. Before the fix the
// worker flushed as soon as the channel looked empty, so this was two calls.
func TestWorkerWaitsForTheBatchWindow(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()
	items := make(chan Item, 4)
	emb := &fakeEmbedder{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const window = 200 * time.Millisecond
	StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  window,
	})

	first := makeItem("w1", []string{"first"})
	items <- first
	time.Sleep(window / 4) // still inside the window
	second := makeItem("w2", []string{"second"})
	items <- second

	for _, it := range []*Item{&first, &second} {
		select {
		case res := <-it.Response:
			if res.Status != StatusCompleted {
				t.Fatalf("%s: status = %s, want completed", it.ID, res.Status)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout waiting for %s", it.ID)
		}
	}

	if got := emb.calls.Load(); got != 1 {
		t.Fatalf("embedder calls = %d, want 1 (the second item joined the window)", got)
	}
	if got := emb.lastBatchSize.Load(); got != 2 {
		t.Fatalf("batch size = %d, want 2", got)
	}
}

func TestWorkerDoneChannelClosesAfterCancel(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()
	items := make(chan Item, 1)

	ctx, cancel := context.WithCancel(context.Background())
	done := StartQueueWorker(ctx, store, items, &fakeEmbedder{}, discardLogger(), WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  10 * time.Millisecond,
	})

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not report completion after cancellation")
	}
}

// cancelOnWaitContext deterministically cancels after the worker's first
// cancellation check, as it starts waiting for an item.
type cancelOnWaitContext struct {
	context.Context
	calls  atomic.Int32
	onWait func()
}

func (c *cancelOnWaitContext) Done() <-chan struct{} {
	switch c.calls.Add(1) {
	case 1:
		return nil
	case 2:
		c.onWait()
	}
	return c.Context.Done()
}

func TestWorkerDrainsWhenCanceledWhileWaiting(t *testing.T) {
	for _, closeItems := range []bool{false, true} {
		for i := 0; i < 50; i++ {
			store := NewResultStore()
			items := make(chan Item, 1)
			item := makeItem("0000000000000001", []string{"x"})
			if !store.ReservePending(item.ID, item.CreatedAt, 1, 1024) {
				t.Fatal("reservation failed")
			}
			ctx, cancel := context.WithCancel(context.Background())
			controlled := &cancelOnWaitContext{Context: ctx, onWait: func() {
				items <- item
				if closeItems {
					close(items)
				}
				cancel()
			}}
			runQueueWorker(controlled, store, items, &fakeEmbedder{}, discardLogger(), WorkerConfig{BatchMaxSize: 1, BatchWindow: time.Millisecond})
			result, ok := store.Get(item.ID)
			if !ok || result.Status != StatusFailed || result.CompletedAt == 0 {
				t.Fatalf("closed=%v: result=%+v, present=%v", closeItems, result, ok)
			}
			_ = store.Close()
		}
	}
}

type fakeQueueCache struct {
	mu       sync.Mutex
	entries  map[string][]float32
	getCalls int
	setCalls int
	setDims  []int
	lastSet  int
}

func newFakeQueueCache(seed map[string][]float32) *fakeQueueCache {
	cp := make(map[string][]float32, len(seed))
	for k, v := range seed {
		cp[k] = append([]float32(nil), v...)
	}
	return &fakeQueueCache{entries: cp}
}

func (c *fakeQueueCache) GetManyIfPresent(_ context.Context, keys []string, _ int) map[int][]float32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCalls++
	hits := make(map[int][]float32)
	for i, k := range keys {
		if vec, ok := c.entries[k]; ok {
			hits[i] = vec
		}
	}
	return hits
}

func (c *fakeQueueCache) SetMany(_ context.Context, keys []string, dim int, embs [][]float32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setCalls++
	c.setDims = append(c.setDims, dim)
	n := min(len(keys), len(embs))
	c.lastSet = n
	for i := 0; i < n; i++ {
		c.entries[keys[i]] = append([]float32(nil), embs[i]...)
	}
}

func (c *fakeQueueCache) has(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.entries[key]
	return ok
}

type scriptedEmbedder struct {
	fn func(ctx context.Context, texts []string) ([][]float32, error)
}

func (s *scriptedEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return s.fn(ctx, texts)
}

func canonicalTestVec(tag float32) []float32 {
	vec := make([]float32, canonicalEmbeddingDim)
	vec[0] = tag
	vec[511] = tag + 1
	vec[1023] = tag + 2
	return vec
}

func makeReservedItem(t *testing.T, store *ResultStore, id string, texts []string) Item {
	t.Helper()
	now := time.Now().UnixNano()
	if !store.ReservePending(id, now, len(texts), canonicalEmbeddingDim) {
		t.Fatalf("ReservePending(%q) failed", id)
	}
	return Item{
		ID:        id,
		Texts:     texts,
		Dims:      canonicalEmbeddingDim,
		SubmitCtx: context.Background(),
		CreatedAt: now,
	}
}

func makePrefixedTexts(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s-%03d", prefix, i)
	}
	return out
}

func waitForStoreStatus(t *testing.T, store *ResultStore, id string, want Status) *Result {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		res, ok := store.Get(id)
		if ok && res.Status == want {
			return res
		}
		time.Sleep(2 * time.Millisecond)
	}
	got, ok := store.Get(id)
	t.Fatalf("item %s did not reach %s (present=%v, got=%+v)", id, want, ok, got)
	return nil
}

func waitForChan(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for %s", desc)
	}
}

func assertIntSlice(t *testing.T, name string, got, want []int) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", name, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
	}
}

// Covers immediate 100%-cache-hit completion before TEI chunk 0, <=32-text TEI
// chunking across 50 unique misses, per-chunk fault isolation when chunk 2
// fails, cache backfill of chunk 1, and worker observer counts.
func TestWorkerCacheHitCompletesBeforeTEIAndIsolatesChunkFailure(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()

	cachedTexts := makePrefixedTexts("cached", 20)
	seed := make(map[string][]float32, 20)
	for i, text := range cachedTexts {
		seed[text] = canonicalTestVec(float32(i + 1))
	}
	cache := newFakeQueueCache(seed)

	shortMisses := makePrefixedTexts("s", 32)
	longMisses := makePrefixedTexts("long-miss-payload", 18)

	itemCached := makeReservedItem(t, store, "0000000000000001", cachedTexts)
	itemChunk1 := makeReservedItem(t, store, "0000000000000002", shortMisses[:20])
	spanTexts := append(append([]string(nil), shortMisses[20:32]...), longMisses[:8]...)
	itemSpan := makeReservedItem(t, store, "0000000000000003", spanTexts)
	chunk2Texts := append(append([]string(nil), longMisses[8:18]...), longMisses[8:18]...)
	itemChunk2 := makeReservedItem(t, store, "0000000000000004", chunk2Texts)

	chunk1Entered := make(chan struct{})
	releaseChunk1 := make(chan struct{})
	var mu sync.Mutex
	var chunkSizes []int
	var callNum atomic.Int32
	emb := &scriptedEmbedder{fn: func(_ context.Context, texts []string) ([][]float32, error) {
		n := callNum.Add(1)
		mu.Lock()
		chunkSizes = append(chunkSizes, len(texts))
		mu.Unlock()
		if n == 1 {
			close(chunk1Entered)
			<-releaseChunk1
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = canonicalTestVec(float32(100 + i))
			}
			return out, nil
		}
		return nil, errors.New("chunk 2 tei failure")
	}}

	var drained atomic.Int64
	var batchSizes []int
	var durationCount atomic.Int64
	var obsMu sync.Mutex

	items := make(chan Item, 8)
	ctx, cancel := context.WithCancel(context.Background())
	done := StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize:  32,
		BatchMaxTexts: 128,
		BatchWindow:   30 * time.Millisecond,
		Cache:         cache,
		Observers: WorkerObservers{
			OnDrain: func(n int) { drained.Add(int64(n)) },
			OnBatchSize: func(n int) {
				obsMu.Lock()
				batchSizes = append(batchSizes, n)
				obsMu.Unlock()
			},
			OnProcessDuration: func(time.Duration) { durationCount.Add(1) },
		},
	})

	items <- itemCached
	items <- itemChunk1
	items <- itemSpan
	items <- itemChunk2

	waitForChan(t, chunk1Entered, "TEI chunk 1 entry")

	// Prove 100%-cache-hit item completed BEFORE TEI chunk 1 returned.
	gotCached, ok := store.Get(itemCached.ID)
	if !ok || gotCached.Status != StatusCompleted || len(gotCached.Embeddings) != 20 {
		t.Fatalf("cached item before TEI unblock = %+v (ok=%v), want completed with 20 vectors", gotCached, ok)
	}
	close(releaseChunk1)

	gotChunk1 := waitForStoreStatus(t, store, itemChunk1.ID, StatusCompleted)
	if len(gotChunk1.Embeddings) != 20 {
		t.Fatalf("chunk1 embeddings = %d, want 20", len(gotChunk1.Embeddings))
	}
	waitForStoreStatus(t, store, itemSpan.ID, StatusFailed)
	waitForStoreStatus(t, store, itemChunk2.ID, StatusFailed)

	cancel()
	waitForChan(t, done, "worker shutdown")

	mu.Lock()
	sizes := append([]int(nil), chunkSizes...)
	mu.Unlock()
	assertIntSlice(t, "TEI chunk sizes", sizes, []int{32, 18})
	if !cache.has(shortMisses[0]) || !cache.has(shortMisses[31]) {
		t.Fatal("chunk 1 misses were not backfilled into cache")
	}
	if cache.has(longMisses[0]) {
		t.Fatal("failed chunk 2 miss should not enter cache")
	}
	if drained.Load() != 4 {
		t.Fatalf("OnDrain total = %d, want 4", drained.Load())
	}
	obsMu.Lock()
	gotBatches := append([]int(nil), batchSizes...)
	obsMu.Unlock()
	assertIntSlice(t, "OnBatchSize", gotBatches, []int{4})
	if durationCount.Load() != 1 {
		t.Fatalf("OnProcessDuration calls = %d, want 1", durationCount.Load())
	}
}

// When chunk 1 fails with a non-context error and chunk 2 succeeds, items
// referencing only chunk 2 still succeed and an item spanning both chunks fails
// exactly once.
func TestWorkerChunk1FailureDoesNotAbortChunk2AndCompletesOnce(t *testing.T) {
	shortMisses := makePrefixedTexts("a", 32)
	longMisses := []string{"longer-text-for-chunk-two-01", "longer-text-for-chunk-two-02"}

	itemChunk1Only := makeItem("chunk1-only", shortMisses[:30])
	itemSpan := makeItem("span-both", append(append([]string(nil), shortMisses[30:32]...), longMisses[0]))
	itemChunk2Only := makeItem("chunk2-only", longMisses)

	var call atomic.Int32
	emb := &scriptedEmbedder{fn: func(_ context.Context, texts []string) ([][]float32, error) {
		if call.Add(1) == 1 {
			return nil, errors.New("transient tei error on chunk 1")
		}
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = canonicalTestVec(float32(i + 1))
		}
		return out, nil
	}}

	counts := make(map[string]int)
	outcomes := make(map[string]Result)
	processBatchWithCallback(context.Background(), []Item{itemChunk1Only, itemSpan, itemChunk2Only}, emb, nil, func(item Item, res Result) {
		counts[item.ID]++
		outcomes[item.ID] = res
	})

	for _, id := range []string{itemChunk1Only.ID, itemSpan.ID, itemChunk2Only.ID} {
		if counts[id] != 1 {
			t.Fatalf("item %s completed %d times, want 1", id, counts[id])
		}
	}
	if outcomes[itemChunk1Only.ID].Status != StatusFailed {
		t.Fatalf("chunk1-only status = %s, want failed", outcomes[itemChunk1Only.ID].Status)
	}
	if outcomes[itemSpan.ID].Status != StatusFailed {
		t.Fatalf("span-both status = %s, want failed", outcomes[itemSpan.ID].Status)
	}
	if outcomes[itemChunk2Only.ID].Status != StatusCompleted || len(outcomes[itemChunk2Only.ID].Embeddings) != 2 {
		t.Fatalf("chunk2-only outcome = %+v, want completed with 2 vectors", outcomes[itemChunk2Only.ID])
	}
}

// Mid-batch context cancellation during chunk 1 must fail items referencing
// chunk 1 AND items referencing only unrun chunk 2 with ctx.Err() so zero
// StatusPending entries remain in ResultStore.
func TestWorkerMidBatchContextCancelFailsUnrunChunkItems(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()

	shortMisses := makePrefixedTexts("m", 32)
	longMisses := []string{"unrun-chunk-two-payload-alpha", "unrun-chunk-two-payload-beta"}

	itemChunk1 := makeReservedItem(t, store, "0000000000000011", shortMisses)
	itemChunk2 := makeReservedItem(t, store, "0000000000000012", longMisses)

	entered := make(chan struct{})
	var embedCalls atomic.Int32
	emb := &scriptedEmbedder{fn: func(ctx context.Context, _ []string) ([][]float32, error) {
		embedCalls.Add(1)
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}}

	items := make(chan Item, 4)
	ctx, cancel := context.WithCancel(context.Background())
	done := StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize:  32,
		BatchMaxTexts: 128,
		BatchWindow:   30 * time.Millisecond,
	})

	items <- itemChunk1
	items <- itemChunk2

	waitForChan(t, entered, "chunk 1 Embed entry")
	cancel()
	waitForChan(t, done, "worker exit after cancel")

	if embedCalls.Load() != 1 {
		t.Fatalf("embed calls = %d, want 1 (chunk 2 should not run after cancel)", embedCalls.Load())
	}
	for _, id := range []string{itemChunk1.ID, itemChunk2.ID} {
		res, ok := store.Get(id)
		if !ok || res.Status != StatusFailed || res.CompletedAt == 0 {
			t.Fatalf("item %s = %+v (ok=%v), want failed with CompletedAt set", id, res, ok)
		}
		if res.Err == nil || !strings.Contains(res.Err.Error(), context.Canceled.Error()) {
			t.Fatalf("item %s err = %v, want context canceled", id, res.Err)
		}
	}
}

func assertCompletedResult(t *testing.T, name string, res Result, wantCount, wantDims, wantTokens int) {
	t.Helper()
	if res.Status != StatusCompleted {
		t.Fatalf("%s status = %s, want completed (err=%v)", name, res.Status, res.Err)
	}
	if len(res.Embeddings) != wantCount {
		t.Fatalf("%s embeddings = %d, want %d", name, len(res.Embeddings), wantCount)
	}
	if len(res.Embeddings[0]) != wantDims || cap(res.Embeddings[0]) != wantDims {
		t.Fatalf("%s vec len/cap = %d/%d, want %d/%d", name, len(res.Embeddings[0]), cap(res.Embeddings[0]), wantDims, wantDims)
	}
	if res.PromptTokens != wantTokens {
		t.Fatalf("%s PromptTokens = %d, want %d", name, res.PromptTokens, wantTokens)
	}
}

// Mixed 512/1024 items sharing texts deduplicate into one TEI input, backfill
// canonical 1024-d once, and preserve accurate dimensions and all-slot tokens.
func TestWorkerMixedDimensionsShareCanonicalCacheAndTokens(t *testing.T) {
	const sharedText = "abcdefgh"
	cache := newFakeQueueCache(nil)
	var embedded [][]string
	emb := &scriptedEmbedder{fn: func(_ context.Context, texts []string) ([][]float32, error) {
		embedded = append(embedded, append([]string(nil), texts...))
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = canonicalTestVec(float32(i + 10))
		}
		return out, nil
	}}

	item512 := makeItem("dims-512", []string{sharedText, sharedText})
	item512.Dims = 512
	item1024 := makeItem("dims-1024", []string{sharedText, "123456789012"})
	item1024.Dims = 1024

	outcomes := make(map[string]Result)
	processBatchWithCallback(context.Background(), []Item{item512, item1024}, emb, cache, func(item Item, res Result) {
		outcomes[item.ID] = res
	})

	if len(embedded) != 1 || len(embedded[0]) != 2 {
		t.Fatalf("TEI calls = %v, want 1 call with 2 unique texts", embedded)
	}
	assertIntSlice(t, "cache SetMany dims", cache.setDims, []int{canonicalEmbeddingDim})
	assertCompletedResult(t, "res512", outcomes[item512.ID], 2, 512, 4)
	assertCompletedResult(t, "res1024", outcomes[item1024.ID], 2, 1024, 5)
}

// Drained-text ceiling splits cycles via single-slot carry and processes carry
// cleanly when the input channel closes.
func TestWorkerTextCeilingSplitsViaCarryAndProcessesOnClose(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()

	item1 := makeReservedItem(t, store, "0000000000000021", makePrefixedTexts("p1", 70))
	item2 := makeReservedItem(t, store, "0000000000000022", makePrefixedTexts("p2", 70))

	var obsMu sync.Mutex
	var batchSizes []int
	items := make(chan Item, 4)
	done := StartQueueWorker(context.Background(), store, items, &fakeEmbedder{}, discardLogger(), WorkerConfig{
		BatchMaxSize:  32,
		BatchMaxTexts: 128,
		BatchWindow:   30 * time.Millisecond,
		Observers: WorkerObservers{
			OnBatchSize: func(n int) {
				obsMu.Lock()
				batchSizes = append(batchSizes, n)
				obsMu.Unlock()
			},
		},
	})
	items <- item1
	items <- item2
	close(items)
	waitForChan(t, done, "worker exit on close")

	waitForStoreStatus(t, store, item1.ID, StatusCompleted)
	waitForStoreStatus(t, store, item2.ID, StatusCompleted)
	obsMu.Lock()
	got := append([]int(nil), batchSizes...)
	obsMu.Unlock()
	assertIntSlice(t, "batch sizes", got, []int{1, 1})
}

// A single item exceeding BatchMaxTexts is still admitted as the first item of
// a cycle and processed across <=32-text TEI chunks without deadlocking.
func TestWorkerOversizedSingleItemDoesNotDeadlock(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()

	item := makeReservedItem(t, store, "0000000000000023", makePrefixedTexts("big", 128))
	var mu sync.Mutex
	var chunkLens []int
	emb := &scriptedEmbedder{fn: func(_ context.Context, in []string) ([][]float32, error) {
		mu.Lock()
		chunkLens = append(chunkLens, len(in))
		mu.Unlock()
		out := make([][]float32, len(in))
		for i := range in {
			out[i] = canonicalTestVec(1)
		}
		return out, nil
	}}

	items := make(chan Item, 2)
	done := StartQueueWorker(context.Background(), store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize:  32,
		BatchMaxTexts: 64,
		BatchWindow:   10 * time.Millisecond,
	})
	items <- item
	close(items)
	waitForChan(t, done, "worker exit for oversized item")

	res := waitForStoreStatus(t, store, item.ID, StatusCompleted)
	if len(res.Embeddings) != 128 {
		t.Fatalf("embeddings = %d, want 128", len(res.Embeddings))
	}
	mu.Lock()
	gotChunks := append([]int(nil), chunkLens...)
	mu.Unlock()
	assertIntSlice(t, "chunk lengths", gotChunks, []int{32, 32, 32, 32})
}

// Canceling context mid-batch fails carry and queued items in ResultStore and
// includes carry in OnDrain.
func TestWorkerCancelMidBatchFailsCarryAndReportsOnDrain(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()

	item1 := makeReservedItem(t, store, "0000000000000024", makePrefixedTexts("c1", 20))
	itemCarry := makeReservedItem(t, store, "0000000000000025", makePrefixedTexts("c2", 20))
	itemQueued := makeReservedItem(t, store, "0000000000000026", makePrefixedTexts("c3", 10))

	entered := make(chan struct{})
	emb := &scriptedEmbedder{fn: func(ctx context.Context, _ []string) ([][]float32, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}}

	var drained atomic.Int64
	items := make(chan Item, 4)
	items <- item1
	items <- itemCarry
	items <- itemQueued

	ctx, cancel := context.WithCancel(context.Background())
	done := StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize:  32,
		BatchMaxTexts: 30,
		BatchWindow:   50 * time.Millisecond,
		Observers: WorkerObservers{
			OnDrain: func(n int) { drained.Add(int64(n)) },
		},
	})

	waitForChan(t, entered, "item1 Embed entry")
	cancel()
	waitForChan(t, done, "worker stop on cancel")

	for _, id := range []string{item1.ID, itemCarry.ID, itemQueued.ID} {
		res, ok := store.Get(id)
		if !ok || res.Status != StatusFailed || res.CompletedAt == 0 {
			t.Fatalf("item %s = %+v (ok=%v), want failed with CompletedAt set", id, res, ok)
		}
	}
	if drained.Load() != 3 {
		t.Fatalf("OnDrain = %d, want 3 (batch + carry + queued)", drained.Load())
	}
}

// Production items set Response == nil; both normal completion and shutdown
// drain must finish without blocking or emitting closed-channel warnings.
func TestWorkerNilResponseCompletesAndDrainsWithoutWarnings(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelWarn}))

	itemDone := makeReservedItem(t, store, "0000000000000031", []string{"ok"})
	items := make(chan Item, 4)
	ctx, cancel := context.WithCancel(context.Background())
	done := StartQueueWorker(ctx, store, items, &fakeEmbedder{}, logger, WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  5 * time.Millisecond,
	})
	items <- itemDone
	waitForStoreStatus(t, store, itemDone.ID, StatusCompleted)
	cancel()
	waitForChan(t, done, "worker exit after nil-response completion")

	itemDrain := makeReservedItem(t, store, "0000000000000032", []string{"drain"})
	items2 := make(chan Item, 1)
	items2 <- itemDrain
	canceledCtx, cancel2 := context.WithCancel(context.Background())
	cancel2()
	done2 := StartQueueWorker(canceledCtx, store, items2, &fakeEmbedder{}, logger, WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  5 * time.Millisecond,
	})
	waitForChan(t, done2, "worker exit after nil-response drain")
	waitForStoreStatus(t, store, itemDrain.ID, StatusFailed)

	logMu.Lock()
	logged := logBuf.String()
	logMu.Unlock()
	if logged != "" {
		t.Fatalf("unexpected warning logs for nil-Response items: %s", logged)
	}
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

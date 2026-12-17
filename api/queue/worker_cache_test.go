package queue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeQueueCache struct {
	mu       sync.Mutex
	entries  map[string][]float32
	getCalls int
	setCalls int
	setDims  []int
	setKeys  [][]string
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
	c.setKeys = append(c.setKeys, append([]string(nil), keys[:n]...))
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
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", name, got, want)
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
	processBatchWithChunkSize(context.Background(), []Item{itemChunk1Only, itemSpan, itemChunk2Only}, emb, nil, maxQueueTEIChunkSize, func(item Item, res Result) {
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

func TestWorkerSortsMissesStablyByByteLengthAcrossChunks(t *testing.T) {
	longMisses := makePrefixedTexts("long-payload", 4)
	shortMisses := makePrefixedTexts("s", 30)
	equalA := "eq-a"
	equalB := "eq-b"

	// Submit longest first and two equal-length short strings in order (equalA, equalB).
	inputs := make([]string, 0, 36)
	inputs = append(inputs, longMisses...)
	inputs = append(inputs, equalA, equalB)
	inputs = append(inputs, shortMisses...)

	var chunks [][]string
	emb := &scriptedEmbedder{fn: func(_ context.Context, texts []string) ([][]float32, error) {
		chunks = append(chunks, append([]string(nil), texts...))
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = canonicalTestVec(float32(i + 1))
		}
		return out, nil
	}}

	var got Result
	processBatchWithChunkSize(context.Background(), []Item{makeItem("sorted-1", inputs)}, emb, nil, maxQueueTEIChunkSize, func(_ Item, res Result) {
		got = res
	})
	if got.Status != StatusCompleted || len(got.Embeddings) != len(inputs) {
		t.Fatalf("result = %+v, want completed with %d vectors", got, len(inputs))
	}

	wantChunk1 := append([]string{equalA, equalB}, shortMisses...)
	if len(chunks) != 2 {
		t.Fatalf("chunk count = %d, want 2", len(chunks))
	}
	if !slices.Equal(chunks[0], wantChunk1) {
		t.Fatalf("chunk 1 = %v, want %v", chunks[0], wantChunk1)
	}
	if !slices.Equal(chunks[1], longMisses) {
		t.Fatalf("chunk 2 = %v, want %v", chunks[1], longMisses)
	}
}

func TestWorkerSkipsLaterChunkWhenAllWaitersAlreadyFailed(t *testing.T) {
	shortMisses := makePrefixedTexts("f", 32)
	longExclusive := []string{"exclusive-chunk-two-alpha", "exclusive-chunk-two-beta"}

	itemSpan := makeItem("span-only", append(append([]string(nil), shortMisses...), longExclusive...))
	var calls atomic.Int32
	emb := &scriptedEmbedder{fn: func(_ context.Context, _ []string) ([][]float32, error) {
		calls.Add(1)
		return nil, errors.New("chunk 1 failed")
	}}

	completions := 0
	var got Result
	processBatchWithChunkSize(context.Background(), []Item{itemSpan}, emb, nil, maxQueueTEIChunkSize, func(_ Item, res Result) {
		completions++
		got = res
	})

	if calls.Load() != 1 {
		t.Fatalf("embed calls = %d, want 1 (chunk 2 should be skipped with no pending waiters)", calls.Load())
	}
	if completions != 1 || got.Status != StatusFailed {
		t.Fatalf("completions=%d result=%+v, want 1 failed completion", completions, got)
	}
}

func TestWorkerBackfillCanonicalFiltersNonCanonicalVectors(t *testing.T) {
	cache := newFakeQueueCache(nil)
	emb := &scriptedEmbedder{fn: func(_ context.Context, _ []string) ([][]float32, error) {
		return [][]float32{
			make([]float32, 512),
			canonicalTestVec(7),
			make([]float32, 1025),
		}, nil
	}}

	item := makeItem("mixed-dims-512", []string{"short-512", "canon-1024", "oversized-1025"})
	item.Dims = 512

	var got Result
	processBatchWithChunkSize(context.Background(), []Item{item}, emb, cache, maxQueueTEIChunkSize, func(_ Item, res Result) {
		got = res
	})
	if got.Status != StatusCompleted || len(got.Embeddings) != 3 {
		t.Fatalf("result = %+v, want completed with 3 vectors", got)
	}
	if cache.setCalls != 1 || len(cache.setKeys) != 1 || !slices.Equal(cache.setKeys[0], []string{"canon-1024"}) {
		t.Fatalf("cache SetMany calls=%d keys=%v, want 1 call with only [canon-1024]", cache.setCalls, cache.setKeys)
	}
	if cache.has("short-512") || cache.has("oversized-1025") {
		t.Fatal("non-1024 vectors should not be stored in canonical cache")
	}
}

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
	processBatchWithChunkSize(context.Background(), []Item{item512, item1024}, emb, cache, maxQueueTEIChunkSize, func(item Item, res Result) {
		outcomes[item.ID] = res
	})

	if len(embedded) != 1 || len(embedded[0]) != 2 {
		t.Fatalf("TEI calls = %v, want 1 call with 2 unique texts", embedded)
	}
	assertIntSlice(t, "cache SetMany dims", cache.setDims, []int{canonicalEmbeddingDim})
	assertCompletedResult(t, "res512", outcomes[item512.ID], 2, 512, 4)
	assertCompletedResult(t, "res1024", outcomes[item1024.ID], 2, 1024, 5)
}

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

func TestWorkerRespectsTEISubBatchSizeFn(t *testing.T) {
	store := NewResultStore()
	defer func() { _ = store.Close() }()

	var mu sync.Mutex
	var chunkSizes []int
	emb := &scriptedEmbedder{fn: func(_ context.Context, texts []string) ([][]float32, error) {
		mu.Lock()
		chunkSizes = append(chunkSizes, len(texts))
		mu.Unlock()
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = canonicalTestVec(float32(i + 1))
		}
		return out, nil
	}}

	items := make(chan Item, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := StartQueueWorker(ctx, store, items, emb, discardLogger(), WorkerConfig{
		BatchMaxSize:      32,
		BatchWindow:       5 * time.Millisecond,
		TEISubBatchSizeFn: func() int { return 4 },
	})

	item := makeReservedItem(t, store, "0000000000000041", makePrefixedTexts("q", 10))
	items <- item
	waitForStoreStatus(t, store, item.ID, StatusCompleted)
	cancel()
	waitForChan(t, done, "worker exit after custom TEI sub-batch")

	mu.Lock()
	defer mu.Unlock()
	want := []int{4, 4, 2}
	if len(chunkSizes) != len(want) || chunkSizes[0] != 4 || chunkSizes[1] != 4 || chunkSizes[2] != 2 {
		t.Fatalf("TEI chunk sizes = %v, want %v", chunkSizes, want)
	}
}

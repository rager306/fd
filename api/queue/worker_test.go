package queue

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"fd-api/embed"
	"fd-api/internal/embedkit"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func collectBatchResults(batch []Item, emb embed.Embedder, cache embedkit.Cache) map[string]Result {
	results := make(map[string]Result, len(batch))
	processBatchWithChunkSize(context.Background(), batch, emb, cache, maxQueueTEIChunkSize, func(item Item, res Result) {
		results[item.ID] = res
	})
	return results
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
	results := collectBatchResults([]Item{item}, &fakeEmbedder{returns: [][]float32{make([]float32, 1025)}}, nil)
	if got := results[item.ID]; got.Status != StatusFailed || got.Embeddings != nil {
		t.Fatalf("malformed backend vector accepted: %+v", got)
	}
	item.Dims = 512
	for _, n := range []int{512, 1024, 2048} {
		results = collectBatchResults([]Item{item}, &fakeEmbedder{returns: [][]float32{make([]float32, n)}}, nil)
		got := results[item.ID]
		if got.Status != StatusCompleted || len(got.Embeddings[0]) != 512 {
			t.Fatalf("512-dimension request rejected vector of length %d", n)
		}
	}
	results = collectBatchResults([]Item{item}, &fakeEmbedder{returns: [][]float32{make([]float32, 511)}}, nil)
	if results[item.ID].Status != StatusFailed {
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

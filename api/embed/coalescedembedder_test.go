package embed

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fd-api/internal/reqctx"
)

type fakeInner struct {
	calls      atomic.Int64
	gatherLock sync.Mutex // serializes Embed calls so coalescing isn't accidentally racy in tests
	lastBatch  atomic.Int64
	maxBatch   atomic.Int64
}

func (f *fakeInner) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	f.calls.Add(1)
	f.gatherLock.Lock()
	defer f.gatherLock.Unlock()
	n := int64(len(texts))
	f.lastBatch.Store(n)
	for {
		cur := f.maxBatch.Load()
		if n <= cur || f.maxBatch.CompareAndSwap(cur, n) {
			break
		}
	}
	// Minimal work — synchronous per-call sleep to simulate real TEI latency.
	time.Sleep(2 * time.Millisecond)
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{float32(i)}
	}
	return out, nil
}

func TestCoalescingEmbedderBurst(t *testing.T) {
	inner := &fakeInner{}
	co := NewCoalescingEmbedder(inner, 5*time.Millisecond)
	defer co.Close()

	const N = 50
	var wg sync.WaitGroup
	wg.Add(N)
	start := make(chan struct{})

	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			<-start
			texts := []string{
				"alpha",
				"beta",
				"gamma",
			}
			got, err := co.Embed(context.Background(), texts)
			if err != nil {
				t.Errorf("embed err: %v", err)
				return
			}
			if len(got) != 3 {
				t.Errorf("got %d embeddings, want 3", len(got))
			}
		}()
	}
	close(start)
	wg.Wait()

	// All 50 goroutines x 3 texts = 150 inputs. With coalescing on,
	// far fewer downstream calls than N should happen.
	calls := inner.calls.Load()
	if calls >= int64(N) {
		t.Fatalf("coalescing did not happen: %d calls for %d goroutines", calls, N)
	}
	if calls < 1 {
		t.Fatalf("expected at least 1 downstream call, got %d", calls)
	}
	t.Logf("coalesced %d concurrent jobs into %d downstream calls (%d inputs each batch)",
		N, calls, inner.lastBatch.Load())
}

func TestCoalescingEmbedderPassThroughOnZeroWindow(t *testing.T) {
	inner := &fakeInner{}
	co := NewCoalescingEmbedder(inner, 0)
	defer co.Close()

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = co.Embed(context.Background(), []string{"x"})
		}()
	}
	wg.Wait()
	if calls := inner.calls.Load(); calls != 5 {
		t.Fatalf("pass-through calls = %d, want 5 (one per goroutine)", calls)
	}
}

func TestCoalescingEmbedderContextCancel(t *testing.T) {
	inner := &fakeInner{}
	co := NewCoalescingEmbedder(inner, 50*time.Millisecond) // wide window
	defer co.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := co.Embed(ctx, []string{"hi"})
	if err == nil {
		t.Fatal("expected error from cancelled context, got nil")
	}
}

// TEI rejects a request with more than max_client_batch_size inputs, so a
// coalesced batch must never exceed the cap even when the next job would push
// it over the line.
func TestCoalescingEmbedderKeepsBatchWithinTEICap(t *testing.T) {
	inner := &fakeInner{}
	co := NewCoalescingEmbedder(inner, 20*time.Millisecond)
	defer co.Close()

	const jobs, perJob = 3, 20 // 60 inputs in total, cap is 32
	var wg sync.WaitGroup
	wg.Add(jobs)
	start := make(chan struct{})
	for i := 0; i < jobs; i++ {
		go func(jobIdx int) {
			defer wg.Done()
			<-start
			texts := make([]string, perJob)
			for j := range texts {
				texts[j] = fmt.Sprintf("job-%d-text-%d", jobIdx, j)
			}
			got, err := co.Embed(context.Background(), texts)
			if err != nil {
				t.Errorf("embed err: %v", err)
				return
			}
			if len(got) != perJob {
				t.Errorf("got %d embeddings, want %d", len(got), perJob)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := inner.maxBatch.Load(); got > coalesceBatchMaxTexts {
		t.Fatalf("largest downstream batch = %d inputs, want <= %d", got, coalesceBatchMaxTexts)
	}
	if got := inner.maxBatch.Load(); got == 0 {
		t.Fatal("no downstream call was observed")
	}
	if calls := inner.calls.Load(); calls < 2 {
		t.Fatalf("downstream calls = %d, want >= 2 for 60 unique inputs capped at %d", calls, coalesceBatchMaxTexts)
	}
}

func TestCoalescingEmbedderConcurrentCloseNoPanic(t *testing.T) {
	inner := &fakeInner{}
	co := NewCoalescingEmbedder(inner, 5*time.Millisecond)

	const callers = 40
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, _ = co.Embed(ctx, []string{"close-race"})
		}()
	}
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(time.Millisecond)
			co.Close()
		}()
	}
	close(start)
	wg.Wait()
	co.Close()
}

type blockingInner struct {
	firstStarted  chan struct{}
	releaseFirst  chan struct{}
	secondStarted chan struct{}
	calls         atomic.Int32
}

func (b *blockingInner) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	call := b.calls.Add(1)
	switch call {
	case 1:
		close(b.firstStarted)
		select {
		case <-b.releaseFirst:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case 2:
		close(b.secondStarted)
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{float32(call), float32(i)}
	}
	return out, nil
}

func TestCoalescingEmbedderNoHeadOfLineBlocking(t *testing.T) {
	inner := &blockingInner{
		firstStarted:  make(chan struct{}),
		releaseFirst:  make(chan struct{}),
		secondStarted: make(chan struct{}),
	}
	co := NewCoalescingEmbedder(inner, 2*time.Millisecond)
	defer co.Close()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := co.Embed(context.Background(), []string{"slow-batch-1"})
		if err != nil {
			t.Errorf("batch 1 err: %v", err)
		}
	}()

	select {
	case <-inner.firstStarted:
	case <-time.After(time.Second):
		t.Fatal("batch 1 did not reach inner embedder")
	}

	batch2Done := make(chan error, 1)
	go func() {
		_, err := co.Embed(context.Background(), []string{"fast-batch-2"})
		batch2Done <- err
	}()

	select {
	case <-inner.secondStarted:
	case <-time.After(time.Second):
		close(inner.releaseFirst)
		t.Fatal("batch 2 was head-of-line blocked by in-flight batch 1")
	}

	if err := <-batch2Done; err != nil {
		close(inner.releaseFirst)
		t.Fatalf("batch 2 err: %v", err)
	}
	close(inner.releaseFirst)
	wg.Wait()
}

type recordingCoalesceInner struct {
	mu    sync.Mutex
	calls [][]string
}

func (r *recordingCoalesceInner) Embed(_ context.Context, texts []string) ([][]float32, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), texts...))
	r.mu.Unlock()
	out := make([][]float32, len(texts))
	for i, txt := range texts {
		out[i] = []float32{float32(len(txt)), float32(txt[0])}
	}
	return out, nil
}

func TestCoalescingEmbedderDeduplicatesBatchAndReportsObservers(t *testing.T) {
	inner := &recordingCoalesceInner{}
	var obsMu sync.Mutex
	var totalJobs, totalRaw, totalUnique int
	co := NewCoalescingEmbedderWithObservers(inner, 40*time.Millisecond, CoalesceObservers{
		OnBatchFlush: func(jobs, rawInputs, uniqueInputs int) {
			obsMu.Lock()
			totalJobs += jobs
			totalRaw += rawInputs
			totalUnique += uniqueInputs
			obsMu.Unlock()
		},
	})
	defer co.Close()

	inputs := [][]string{
		{"alpha", "beta"},
		{"beta", "gamma"},
		{"alpha", "gamma"},
		{"beta", "alpha"},
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, batch := range inputs {
		wg.Add(1)
		go func(texts []string) {
			defer wg.Done()
			<-start
			got, err := co.Embed(context.Background(), texts)
			if err != nil {
				t.Errorf("Embed err: %v", err)
				return
			}
			if len(got) != len(texts) {
				t.Errorf("len(got) = %d, want %d", len(got), len(texts))
				return
			}
			for i, txt := range texts {
				want0, want1 := float32(len(txt)), float32(txt[0])
				if got[i][0] != want0 || got[i][1] != want1 {
					t.Errorf("text %q got %v, want [%v %v]", txt, got[i], want0, want1)
				}
			}
		}(batch)
	}
	close(start)
	wg.Wait()

	inner.mu.Lock()
	sentUnique := 0
	for _, c := range inner.calls {
		sentUnique += len(c)
	}
	inner.mu.Unlock()

	if sentUnique >= 8 {
		t.Fatalf("expected deduplication to send < 8 inputs, sent %d", sentUnique)
	}
	obsMu.Lock()
	defer obsMu.Unlock()
	if totalJobs != 4 || totalRaw != 8 || totalUnique != sentUnique {
		t.Fatalf("observer totals = (jobs=%d raw=%d unique=%d), want (4, 8, %d)", totalJobs, totalRaw, totalUnique, sentUnique)
	}
}

type shortCountInner struct{}

func (shortCountInner) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, ErrWrongEmbeddingCount
	}
	return [][]float32{}, nil
}

func TestCoalescingEmbedderEmptyInputAndWrongCountSafety(t *testing.T) {
	co := NewCoalescingEmbedder(shortCountInner{}, 5*time.Millisecond)
	defer co.Close()

	if _, err := co.Embed(context.Background(), nil); err == nil {
		t.Fatal("expected error for empty input passthrough")
	}

	_, err := co.Embed(context.Background(), []string{"a", "b"})
	if err == nil {
		t.Fatal("expected error on short embedding count from inner")
	}
}

func TestCoalescingEmbedderMidBatchCancelIsolatesSibling(t *testing.T) {
	inner := &blockingInner{
		firstStarted:  make(chan struct{}),
		releaseFirst:  make(chan struct{}),
		secondStarted: make(chan struct{}),
	}
	co := NewCoalescingEmbedder(inner, 25*time.Millisecond)
	defer co.Close()

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	sliceA := []string{"shared-a"}
	errACh := make(chan error, 1)
	resBCh := make(chan error, 1)

	go func() {
		_, err := co.Embed(ctxA, sliceA)
		errACh <- err
	}()
	go func() {
		got, err := co.Embed(context.Background(), []string{"shared-b"})
		if err == nil && len(got) != 1 {
			err = fmt.Errorf("len(got) = %d, want 1", len(got))
		}
		resBCh <- err
	}()

	select {
	case <-inner.firstStarted:
	case <-time.After(time.Second):
		t.Fatal("batch did not start")
	}

	cancelA()
	sliceA[0] = "mutated-after-cancel"
	if err := <-errACh; !errors.Is(err, context.Canceled) {
		close(inner.releaseFirst)
		t.Fatalf("caller A err = %v, want context.Canceled", err)
	}

	close(inner.releaseFirst)
	if err := <-resBCh; err != nil {
		t.Fatalf("sibling caller B failed after caller A cancelled: %v", err)
	}
}

func TestCoalescingEmbedderRespectsDynamicMaxBatchTextsFn(t *testing.T) {
	inner := &fakeInner{}
	co := NewCoalescingEmbedderWithOptions(inner, 25*time.Millisecond, CoalesceOptions{
		MaxBatchTextsFn: func() int { return 4 },
	})
	defer co.Close()

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			got, err := co.Embed(context.Background(), []string{fmt.Sprintf("item-%d", id)})
			if err != nil {
				t.Errorf("Embed(%d) error: %v", id, err)
				return
			}
			if len(got) != 1 {
				t.Errorf("Embed(%d) len = %d, want 1", id, len(got))
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if calls := inner.calls.Load(); calls < 2 {
		t.Fatalf("expected >= 2 downstream batches for 6 unique inputs with cap 4, got %d", calls)
	}
	if maxBatch := inner.maxBatch.Load(); maxBatch > 4 {
		t.Fatalf("max downstream batch = %d, exceeds dynamic cap 4", maxBatch)
	}
}

type ctxCancelObserverInner struct {
	started     chan struct{}
	ctxCanceled chan error
	calls       atomic.Int32
	lastTexts   []string
	mu          sync.Mutex
}

func (i *ctxCancelObserverInner) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	i.calls.Add(1)
	i.mu.Lock()
	i.lastTexts = append([]string(nil), texts...)
	i.mu.Unlock()
	if i.started != nil {
		select {
		case <-i.started:
		default:
			close(i.started)
		}
	}
	<-ctx.Done()
	if i.ctxCanceled != nil {
		i.ctxCanceled <- ctx.Err()
	}
	return nil, ctx.Err()
}

func TestCoalescingEmbedderSoleCallerCancelCancelsInner(t *testing.T) {
	inner := &ctxCancelObserverInner{
		started:     make(chan struct{}),
		ctxCanceled: make(chan error, 1),
	}
	co := NewCoalescingEmbedder(inner, 10*time.Millisecond)
	defer co.Close()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := co.Embed(ctx, []string{"sole-cancel"})
		errCh <- err
	}()

	select {
	case <-inner.started:
	case <-time.After(time.Second):
		t.Fatal("inner Embed did not start")
	}

	cancel()
	select {
	case err := <-inner.ctxCanceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("inner ctx err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceling sole caller did not cancel inner Embed ctx")
	}
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller err = %v, want context.Canceled", err)
	}
}

func TestCoalescingEmbedderAllCallersCancelCancelsInner(t *testing.T) {
	inner := &ctxCancelObserverInner{
		started:     make(chan struct{}),
		ctxCanceled: make(chan error, 1),
	}
	co := NewCoalescingEmbedder(inner, 30*time.Millisecond)
	defer co.Close()

	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	errACh := make(chan error, 1)
	errBCh := make(chan error, 1)
	go func() { _, err := co.Embed(ctxA, []string{"all-a"}); errACh <- err }()
	go func() { _, err := co.Embed(ctxB, []string{"all-b"}); errBCh <- err }()

	select {
	case <-inner.started:
	case <-time.After(time.Second):
		t.Fatal("inner Embed did not start")
	}

	cancelA()
	select {
	case err := <-inner.ctxCanceled:
		t.Fatalf("inner canceled prematurely after only one of two callers canceled: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	cancelB()
	select {
	case err := <-inner.ctxCanceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("inner ctx err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceling all callers did not cancel inner Embed ctx")
	}
	if err := <-errACh; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller A err = %v, want context.Canceled", err)
	}
	if err := <-errBCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller B err = %v, want context.Canceled", err)
	}
}

func TestCoalescingEmbedderPreCanceledJobSkippedInFlush(t *testing.T) {
	inner := &recordingCoalesceInner{}
	co := NewCoalescingEmbedder(inner, 0)
	defer co.Close()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	resCanceled := make(chan coalescedResult, 1)
	resLive := make(chan coalescedResult, 1)
	co.flushBatch([]coalescedJob{
		{ctx: canceledCtx, texts: []string{"skip-me"}, result: resCanceled},
		{ctx: context.Background(), texts: []string{"keep-me"}, result: resLive},
	})
	if r := <-resCanceled; !errors.Is(r.err, context.Canceled) {
		t.Fatalf("canceled job err = %v, want context.Canceled", r.err)
	}
	if r := <-resLive; r.err != nil || len(r.embeddings) != 1 {
		t.Fatalf("live job result = %+v, want 1 embedding and nil err", r)
	}
	inner.mu.Lock()
	defer inner.mu.Unlock()
	if len(inner.calls) != 1 || len(inner.calls[0]) != 1 || inner.calls[0][0] != "keep-me" {
		t.Fatalf("inner calls = %v, want [[keep-me]]", inner.calls)
	}

	// All pre-canceled: inner must not be called at all.
	resOnly := make(chan coalescedResult, 1)
	co.flushBatch([]coalescedJob{
		{ctx: canceledCtx, texts: []string{"skip-only"}, result: resOnly},
	})
	if r := <-resOnly; !errors.Is(r.err, context.Canceled) {
		t.Fatalf("only canceled job err = %v, want context.Canceled", r.err)
	}
	if len(inner.calls) != 1 {
		t.Fatalf("inner calls = %d, want 1 (all-canceled flush must skip inner)", len(inner.calls))
	}
}

type sharedStatsInner struct {
	mu         sync.Mutex
	calls      int
	requestIDs []string
}

func (s *sharedStatsInner) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	reqctx.RecordTEIAttempt(ctx, 12*time.Millisecond)
	reqctx.RecordTEIAttempt(ctx, 8*time.Millisecond)
	s.mu.Lock()
	s.calls++
	s.requestIDs = append(s.requestIDs, reqctx.RequestIDFromContext(ctx))
	s.mu.Unlock()
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{float32(i)}
	}
	return out, nil
}

func TestCoalescingEmbedderDistributesTEIStatsAcrossSharedBatch(t *testing.T) {
	inner := &sharedStatsInner{}
	co := NewCoalescingEmbedder(inner, 50*time.Millisecond)
	defer co.Close()

	statsA, statsB := reqctx.NewRequestStats(), reqctx.NewRequestStats()
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	ctxA = reqctx.WithRequestStats(reqctx.WithRequestID(ctxA, "req-a"), statsA)
	ctxB = reqctx.WithRequestStats(reqctx.WithRequestID(ctxB, "req-b"), statsB)

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, err := co.Embed(ctxA, []string{"alpha"})
		errs <- err
	}()
	go func() {
		defer wg.Done()
		<-start
		_, err := co.Embed(ctxB, []string{"beta"})
		errs <- err
	}()
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Embed err = %v", err)
		}
	}

	inner.mu.Lock()
	calls := inner.calls
	requestIDs := append([]string(nil), inner.requestIDs...)
	inner.mu.Unlock()
	if calls != 1 {
		t.Fatalf("downstream calls = %d, want 1 coalesced batch", calls)
	}
	for _, requestID := range requestIDs {
		if requestID != "" {
			t.Fatalf("batch context request_id = %q, want empty (never copy a foreign caller ID)", requestID)
		}
	}
	for name, stats := range map[string]*reqctx.RequestStats{"A": statsA, "B": statsB} {
		_, attempts, duration := stats.Snapshot()
		if attempts != 2 || duration != 20*time.Millisecond {
			t.Fatalf("caller %s TEI stats = (%d attempts, %s), want (2, 20ms)", name, attempts, duration)
		}
	}
}

type testCtxKey string

type valueCaptureInner struct {
	mu          sync.Mutex
	gotVal      any
	started     chan struct{}
	ctxCanceled chan error
	block       bool
}

func (v *valueCaptureInner) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	v.mu.Lock()
	v.gotVal = ctx.Value(testCtxKey("req-id"))
	v.mu.Unlock()
	if v.started != nil {
		close(v.started)
	}
	if v.block {
		<-ctx.Done()
		v.ctxCanceled <- ctx.Err()
		return nil, ctx.Err()
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{1}
	}
	return out, nil
}

func TestCoalescingEmbedderSingleCallerPreservesContextValues(t *testing.T) {
	inner := &valueCaptureInner{}
	co := NewCoalescingEmbedder(inner, 10*time.Millisecond)
	defer co.Close()

	callerCtx := context.WithValue(context.Background(), testCtxKey("req-id"), "req-abc-123")
	got, err := co.Embed(callerCtx, []string{"with-val"})
	if err != nil || len(got) != 1 {
		t.Fatalf("Embed err=%v len=%d, want nil/1", err, len(got))
	}
	inner.mu.Lock()
	gotVal := inner.gotVal
	inner.mu.Unlock()
	if gotVal != "req-abc-123" {
		t.Fatalf("inner ctx value = %v, want %q", gotVal, "req-abc-123")
	}

	// Single caller derived ctx must still cancel on Close.
	blocking := &valueCaptureInner{
		started:     make(chan struct{}),
		ctxCanceled: make(chan error, 1),
		block:       true,
	}
	co2 := NewCoalescingEmbedder(blocking, 10*time.Millisecond)
	go func() {
		_, _ = co2.Embed(callerCtx, []string{"close-cancels-sole"})
	}()
	select {
	case <-blocking.started:
	case <-time.After(time.Second):
		t.Fatal("blocking inner Embed did not start")
	}
	co2.Close()
	select {
	case err := <-blocking.ctxCanceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("inner ctx err on Close = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel single-caller inner Embed ctx")
	}
}

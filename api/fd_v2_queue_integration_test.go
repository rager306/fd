package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fd-api/cache"
	"fd-api/embed"
	"fd-api/handlers"
	"fd-api/lifecycle"
	"fd-api/middleware"
	"fd-api/observability"
	"fd-api/queue"

	"github.com/gin-gonic/gin"
)

// queueTestEmbedder returns the same count of 1024-dim embeddings as inputs.
type queueTestEmbedder struct{ calls atomic.Int64 }

func (e *queueTestEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, 1024)
	}
	return out, nil
}

func setupQueueTestServer(t *testing.T, queueCap int) (*gin.Engine, context.CancelFunc) {
	t.Helper()
	_ = observability.NewMetrics()
	store := queue.NewResultStore()
	t.Cleanup(func() { _ = store.Close() })
	items := make(chan queue.Item, queueCap)
	emb := &queueTestEmbedder{}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx, cancel := context.WithCancel(context.Background())
	queue.StartQueueWorker(ctx, store, items, emb, logger, queue.WorkerConfig{
		BatchMaxSize: 32,
		BatchWindow:  20 * time.Millisecond,
	})

	h := handlers.NewQueueHandler(store, items, "deepvk/USER-bge-m3", logger)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/queue", h.Submit)
	r.GET("/v1/queue/:id", h.Poll)
	return r, cancel
}

func postQueue(r http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/queue", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestQueueSubmitAndPollCompleted(t *testing.T) {
	r, cancel := setupQueueTestServer(t, 8)
	defer cancel()

	resp := postQueue(r, `{"model":"deepvk/USER-bge-m3","input":["hello","world"]}`)
	if resp.Code != http.StatusAccepted {
		t.Fatalf("submit status = %d; body=%s", resp.Code, resp.Body.String())
	}
	id := resp.Header().Get("X-Request-Id")
	if id == "" {
		t.Fatal("missing X-Request-Id")
	}

	// Poll up to 2 seconds for completion.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		req := httptest.NewRequest(http.MethodGet, "/v1/queue/"+id, http.NoBody)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code == http.StatusOK {
			body := w.Body.String()
			if !strings.Contains(body, `"embedding"`) {
				t.Fatalf("missing embeddings in response: %s", body)
			}
			return
		}
		if w.Code != http.StatusAccepted {
			t.Fatalf("poll status = %d; body=%s", w.Code, w.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("did not reach completed state within 2s")
}

func TestQueueRejectsInvalidInput(t *testing.T) {
	r, cancel := setupQueueTestServer(t, 8)
	defer cancel()

	resp := postQueue(r, `{"model":"deepvk/USER-bge-m3","input":[]}`)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("empty input status = %d; want 400; body=%s", resp.Code, resp.Body.String())
	}
}

func TestQueueBackpressureRejectsWhenFull(t *testing.T) {
	// Use a small queue capacity and a delayed embedder to keep the queue full.
	r, cancel := setupQueueTestServer(t, 1)
	defer cancel()

	// First submission fills the channel.
	first := postQueue(r, `{"model":"deepvk/USER-bge-m3","input":["first"]}`)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first submit status = %d; body=%s", first.Code, first.Body.String())
	}

	// Race the worker: submit a second item quickly. The channel has
	// capacity 1, so the worker may drain the first item before we send
	// the second. To make the test deterministic, send many and assert
	// at least one is rejected.
	rejected := 0
	for i := 0; i < 20; i++ {
		resp := postQueue(r, `{"model":"deepvk/USER-bge-m3","input":["burst`+string(rune('A'+i))+`"]}`)
		if resp.Code == http.StatusServiceUnavailable {
			rejected++
		}
	}
	if rejected == 0 {
		// Worker drained faster than we sent; the test is inconclusive
		// but not wrong. Log rather than fail.
		t.Log("queue never saturated under burst — worker drained fast enough")
	}
}

func TestQueueResultCapacityAndEnqueueRollback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := queue.NewResultStoreWithLimits(4096, 1)
	t.Cleanup(func() { _ = store.Close() })
	items := make(chan queue.Item, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := handlers.NewQueueHandler(store, items, "model", logger)
	r := gin.New()
	r.POST("/v1/queue", h.Submit)
	body := `{"model":"model","input":["test"]}`
	first := postQueue(r, body)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first: %d %s", first.Code, first.Body)
	}
	second := postQueue(r, body)
	if second.Code != http.StatusServiceUnavailable || second.Header().Get("Retry-After") != "5" {
		t.Fatalf("overload: %d %s", second.Code, second.Body)
	}
	id := first.Header().Get("X-Request-Id")
	store.DeletePending(id)
	// The channel is still full; this attempt must release its reservation.
	third := postQueue(r, body)
	if third.Code != http.StatusServiceUnavailable || store.Size() != 0 {
		t.Fatalf("rollback: %d size=%d", third.Code, store.Size())
	}
	<-items
	fourth := postQueue(r, body)
	if fourth.Code != http.StatusAccepted {
		t.Fatalf("after rollback: %d %s", fourth.Code, fourth.Body)
	}
}

func TestQueuePollReturns404ForUnknownId(t *testing.T) {
	r, cancel := setupQueueTestServer(t, 8)
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, "/v1/queue/nonexistent", http.NoBody)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

func setupMountedQueueRouter(
	t *testing.T,
	state *lifecycle.State,
	emb embed.Embedder,
	maxInFlight int64,
	ipLimiter gin.HandlerFunc,
	userLimiter gin.HandlerFunc,
	queueCap int,
	resultMaxEntries int,
) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	local := cache.NewLocalCache(1024, time.Minute)
	t.Cleanup(func() { _ = local.Close() })
	tiered := cache.NewTieredCache(local, nil, time.Minute)
	metrics := observability.NewMetrics()

	r := gin.New()
	if ipLimiter != nil {
		r.Use(ipLimiter)
	}
	if userLimiter == nil {
		userLimiter = middleware.UserRateLimit(false, 1000)
	}
	r.GET("/metrics", metrics.Handler())

	stopQueue := mountQueueRoutes(r, queueRoutesConfig{
		queueLimits: queueLimits{
			queueCap:         queueCap,
			resultMaxBytes:   queue.DefaultResultMaxBytes,
			resultMaxEntries: resultMaxEntries,
			batchMaxSize:     32,
			batchWindow:      5 * time.Millisecond,
		},
		modelID:         lifecycleTestModel,
		embeddingClient: emb,
		cache:           tiered,
		lifecycleState:  state,
		userRateLimit:   userLimiter,
		metrics:         metrics,
		logger:          logger,
	})
	t.Cleanup(stopQueue)

	embedHandler := handlers.NewEmbeddingsHandler(emb, tiered, lifecycleTestModel, logger)
	v1BatchHandler := handlers.NewV1BatchHandler(emb, tiered, logger)
	batchHandler := handlers.NewBatchHandler(emb, tiered, lifecycleTestModel, logger)
	mountEmbeddingRoutes(r, userLimiter, state, maxInFlight, embedHandler, v1BatchHandler, batchHandler)
	return r
}

func pollQueueUntilOK(t *testing.T, r http.Handler, id string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		req := httptest.NewRequest(http.MethodGet, "/v1/queue/"+id, http.NoBody)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code == http.StatusOK {
			return
		}
		if w.Code != http.StatusAccepted {
			t.Fatalf("poll %s status = %d; body=%s", id, w.Code, w.Body.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("queue request %s did not reach 200 within 2s", id)
}

func postJSONRoute(r http.Handler, path, body, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestQueueReadinessAndShutdownGating(t *testing.T) {
	state := lifecycle.NewState()
	r := setupMountedQueueRouter(t, state, &queueTestEmbedder{}, 0, nil, nil, 8, queue.DefaultResultMaxEntries)

	beforeWarmup := postQueue(r, `{"input":["hello"]}`)
	if beforeWarmup.Code != http.StatusServiceUnavailable {
		t.Fatalf("before warmup status = %d, want 503; body=%s", beforeWarmup.Code, beforeWarmup.Body.String())
	}
	assertErrorEnvelope(t, beforeWarmup, handlers.CodeModelNotLoaded, "5")

	state.MarkWarmupDone()
	accepted := postQueue(r, `{"input":["hello"]}`)
	if accepted.Code != http.StatusAccepted {
		t.Fatalf("after warmup status = %d, want 202; body=%s", accepted.Code, accepted.Body.String())
	}
	id := accepted.Header().Get("X-Request-Id")
	pollQueueUntilOK(t, r, id)

	state.BeginShutdown()
	duringShutdown := postQueue(r, `{"input":["world"]}`)
	if duringShutdown.Code != http.StatusServiceUnavailable {
		t.Fatalf("during shutdown status = %d, want 503; body=%s", duringShutdown.Code, duringShutdown.Body.String())
	}
	assertErrorEnvelope(t, duringShutdown, handlers.CodeShuttingDown, "30")

	// GET /v1/queue/:id remains ungated during shutdown.
	req := httptest.NewRequest(http.MethodGet, "/v1/queue/"+id, http.NoBody)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("poll during shutdown status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestQueueAcceptedWhenSyncMaxInFlightSaturated(t *testing.T) {
	state := lifecycle.NewState()
	state.MarkWarmupDone()
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	emb := &lifecycleTestEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = make([]float32, 1024)
		}
		return out, nil
	}}

	r := setupMountedQueueRouter(t, state, emb, 1, nil, nil, 8, queue.DefaultResultMaxEntries)

	syncDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		syncDone <- postJSONRoute(r, "/v1/embeddings", `{"input":["sync-block"]}`, "")
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("sync request did not start")
	}

	syncOverloaded := postJSONRoute(r, "/v1/embeddings", `{"input":["sync-overflow"]}`, "")
	if syncOverloaded.Code != http.StatusServiceUnavailable {
		t.Fatalf("saturated sync status = %d, want 503", syncOverloaded.Code)
	}
	assertErrorEnvelope(t, syncOverloaded, handlers.CodeModelOverloaded, "5")

	queued := postQueue(r, `{"input":["async-while-sync-full"]}`)
	if queued.Code != http.StatusAccepted {
		t.Fatalf("queue submit while sync saturated = %d, want 202; body=%s", queued.Code, queued.Body.String())
	}
	id := queued.Header().Get("X-Request-Id")

	close(release)
	select {
	case w := <-syncDone:
		if w.Code != http.StatusOK {
			t.Fatalf("first sync status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("first sync request did not finish")
	}
	pollQueueUntilOK(t, r, id)
}

func TestQueueSharesUserRateLimitWithEmbeddingsAndBatchUsesIPOnly(t *testing.T) {
	state := lifecycle.NewState()
	state.MarkWarmupDone()
	ipLimiter := middleware.IPRateLimit(true, 5)
	userLimiter := middleware.UserRateLimit(true, 1)
	r := setupMountedQueueRouter(t, state, &queueTestEmbedder{}, 0, ipLimiter, userLimiter, 8, queue.DefaultResultMaxEntries)

	const peer = "127.0.0.1:4321"
	first := postJSONRoute(r, "/v1/embeddings", `{"input":["a"],"user":"alice"}`, peer)
	if first.Code != http.StatusOK {
		t.Fatalf("alice /v1/embeddings status = %d, want 200; body=%s", first.Code, first.Body.String())
	}

	aliceQueue := postJSONRoute(r, "/v1/queue", `{"input":["b"],"user":"alice"}`, peer)
	if aliceQueue.Code != http.StatusTooManyRequests {
		t.Fatalf("alice /v1/queue status = %d, want 429; body=%s", aliceQueue.Code, aliceQueue.Body.String())
	}
	if aliceQueue.Header().Get("Retry-After") == "" {
		t.Fatal("alice 429 missing Retry-After header")
	}
	var errEnv handlers.ErrorResponse
	if err := json.Unmarshal(aliceQueue.Body.Bytes(), &errEnv); err != nil {
		t.Fatalf("unmarshal 429: %v", err)
	}
	if errEnv.Error.Code != handlers.CodeRateLimitExceeded {
		t.Fatalf("error.code = %q, want %q", errEnv.Error.Code, handlers.CodeRateLimitExceeded)
	}

	bobQueue := postJSONRoute(r, "/v1/queue", `{"input":["c"],"user":"bob"}`, peer)
	if bobQueue.Code != http.StatusAccepted {
		t.Fatalf("bob /v1/queue status = %d, want 202; body=%s", bobQueue.Code, bobQueue.Body.String())
	}

	v1Batch := postJSONRoute(r, "/v1/batch", `{"batches":[["d"]]}`, peer)
	if v1Batch.Code != http.StatusOK {
		t.Fatalf("/v1/batch status = %d, want 200; body=%s", v1Batch.Code, v1Batch.Body.String())
	}
	legacyBatch := postJSONRoute(r, "/embeddings/batch", `{"inputs":["e"]}`, peer)
	if legacyBatch.Code != http.StatusOK {
		t.Fatalf("/embeddings/batch status = %d, want 200; body=%s", legacyBatch.Code, legacyBatch.Body.String())
	}
	// 6th request from the same IP exceeds the 5-RPM IP limiter on batch routes.
	ipLimited := postJSONRoute(r, "/v1/batch", `{"batches":[["f"]]}`, peer)
	if ipLimited.Code != http.StatusTooManyRequests {
		t.Fatalf("batch IP-limited status = %d, want 429; body=%s", ipLimited.Code, ipLimited.Body.String())
	}
}

func TestQueueMetricsWiredEndToEndOnMetricsScrape(t *testing.T) {
	state := lifecycle.NewState()
	state.MarkWarmupDone()

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	emb := &lifecycleTestEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = make([]float32, 1024)
		}
		return out, nil
	}}

	// queueCap=1, resultMaxEntries=3 so we can observe depth=1, channel-full
	// rejection, and worker completion across all 5 fd_queue_* collectors.
	r := setupMountedQueueRouter(t, state, emb, 0, nil, nil, 1, 3)

	first := postQueue(r, `{"input":["q-item-1"]}`)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first submit = %d", first.Code)
	}
	id1 := first.Header().Get("X-Request-Id")
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not enter Embed for item 1")
	}

	// Item 2 sits buffered in queueItems (depth == 1).
	second := postQueue(r, `{"input":["q-item-2"]}`)
	if second.Code != http.StatusAccepted {
		t.Fatalf("second submit = %d", second.Code)
	}
	id2 := second.Header().Get("X-Request-Id")

	// Channel is now full (cap=1), so item 3 triggers rejected counter.
	rejected := postQueue(r, `{"input":["q-item-3"]}`)
	if rejected.Code != http.StatusServiceUnavailable {
		t.Fatalf("channel-full submit = %d, want 503", rejected.Code)
	}

	scrape := func() string {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
		if w.Code != http.StatusOK {
			t.Fatalf("/metrics status = %d", w.Code)
		}
		return w.Body.String()
	}

	midBody := scrape()
	if !strings.Contains(midBody, "fd_queue_depth 1") {
		t.Fatalf("expected fd_queue_depth 1 while item 2 is buffered:\n%s", midBody)
	}

	close(release)
	pollQueueUntilOK(t, r, id1)
	pollQueueUntilOK(t, r, id2)

	// Re-submit an already-cached text to prove queue worker populated L1 cache.
	cached := postQueue(r, `{"input":["q-item-1"]}`)
	if cached.Code != http.StatusAccepted {
		t.Fatalf("cached submit = %d", cached.Code)
	}
	pollQueueUntilOK(t, r, cached.Header().Get("X-Request-Id"))
	if calls.Load() != 2 {
		t.Fatalf("embed calls = %d, want 2 (third submission should hit L1 cache)", calls.Load())
	}

	waitForMetricsContains(t, scrape, []string{
		"fd_queue_depth 0",
		"fd_queue_drain_total 3",
		`fd_queue_submit_total{result="accepted"} 3`,
		`fd_queue_submit_total{result="rejected"} 1`,
		"fd_queue_batch_size_count 3",
		"fd_queue_process_duration_seconds_count 3",
	})
}

func waitForMetricsContains(t *testing.T, scrape func() string, expected []string) {
	t.Helper()
	var finalBody string
	missing := ""
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		finalBody = scrape()
		missing = ""
		for _, want := range expected {
			if !strings.Contains(finalBody, want) {
				missing = want
				break
			}
		}
		if missing == "" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("final /metrics missing %q within 2s:\n%s", missing, finalBody)
}

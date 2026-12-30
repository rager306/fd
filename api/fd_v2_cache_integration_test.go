package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fd-api/cache"
	"fd-api/handlers"
	"fd-api/middleware"
	"fd-api/observability"

	"github.com/gin-gonic/gin"
)

const testVectorCacheTTL = time.Hour

type localVectorCache struct {
	local   *cache.LocalCache
	metrics *observability.Metrics
}

func newLocalVectorCache(maxSize int, metrics *observability.Metrics) *localVectorCache {
	return &localVectorCache{local: cache.NewLocalCache(maxSize, 0), metrics: metrics}
}

func (c *localVectorCache) GetIfPresent(ctx context.Context, key string, dim int) ([]float32, bool) {
	vec, ok := c.local.Get(ctx, cache.TextDigest(key))
	if !ok || dim <= 0 || len(vec) < dim {
		c.observeCacheResult("miss")
		return nil, false
	}
	c.observeCacheResult("hit")
	return vec[:dim:dim], true
}

func (c *localVectorCache) GetManyIfPresent(ctx context.Context, keys []string, dim int) map[int][]float32 {
	hits := make(map[int][]float32)
	for i, key := range keys {
		if vec, ok := c.GetIfPresent(ctx, key, dim); ok {
			hits[i] = vec
		}
	}
	return hits
}

func (c *localVectorCache) Set(ctx context.Context, key string, _ int, emb []float32) {
	cp := make([]float32, len(emb))
	copy(cp, emb)
	c.local.Set(ctx, cache.TextDigest(key), cp, testVectorCacheTTL)
}

func (c *localVectorCache) SetMany(ctx context.Context, keys []string, dim int, embs [][]float32) {
	n := min(len(keys), len(embs))
	for i := 0; i < n; i++ {
		c.Set(ctx, keys[i], dim, embs[i])
	}
}

func (c *localVectorCache) GetOrLoad(ctx context.Context, key string, dim int, loader func(context.Context) ([]float32, error)) ([]float32, error) {
	if vec, ok := c.GetIfPresent(ctx, key, dim); ok {
		return vec, nil
	}
	vec, err := loader(ctx)
	if err != nil {
		return nil, err
	}
	c.Set(ctx, key, dim, vec)
	if dim > 0 && len(vec) >= dim {
		return vec[:dim:dim], nil
	}
	return vec, nil
}

func (c *localVectorCache) Close() error { return c.local.Close() }

func (c *localVectorCache) observeCacheResult(result string) {
	if c.metrics != nil {
		c.metrics.ObserveCacheResult(result)
	}
}

func newCacheTestRouter(tb testing.TB) (*gin.Engine, *atomic.Int64) {
	tb.Helper()
	metrics := observability.NewMetrics()
	vectorCache := newLocalVectorCache(100, metrics)
	tb.Cleanup(func() { _ = vectorCache.Close() })
	var calls atomic.Int64
	embedder := &lifecycleTestEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
		calls.Add(1)
		embeddings := make([][]float32, len(texts))
		for i := range texts {
			embedding := make([]float32, 1024)
			embedding[0] = 1
			embeddings[i] = embedding
		}
		return embeddings, nil
	}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	embedHandler := handlers.NewEmbeddingsHandler(embedder, vectorCache, lifecycleTestModel, logger)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/embeddings", middleware.ValidateEmbeddingsRequest(), embedHandler.CreateEmbedding)
	r.GET("/metrics", metrics.Handler())
	return r, &calls
}

func TestFdV2CacheMissThenHit(t *testing.T) {
	r, calls := newCacheTestRouter(t)

	first := postCacheEmbedding(t, r)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want %d; body=%s", first.Code, http.StatusOK, first.Body.String())
	}
	if got := first.Header().Get(handlers.HeaderCache); got != "MISS" {
		t.Fatalf("first X-Cache = %q, want MISS", got)
	}

	second := postCacheEmbedding(t, r)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, want %d; body=%s", second.Code, http.StatusOK, second.Body.String())
	}
	if got := second.Header().Get(handlers.HeaderCache); got != "HIT" {
		t.Fatalf("second X-Cache = %q, want HIT", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("embedder calls = %d, want 1", got)
	}

	metricsResponse := httptest.NewRecorder()
	r.ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	if !strings.Contains(metricsResponse.Body.String(), `fd_cache_hits_total{result="hit",tier="all"} 1`) {
		t.Fatalf("metrics missing hit counter:\n%s", metricsResponse.Body.String())
	}
}

func BenchmarkFdV2CacheHit(b *testing.B) {
	r, calls := newCacheTestRouter(b)

	warm := postCacheEmbedding(b, r)
	if warm.Code != http.StatusOK {
		b.Fatalf("warm status = %d, want %d; body=%s", warm.Code, http.StatusOK, warm.Body.String())
	}
	if got := calls.Load(); got != 1 {
		b.Fatalf("embedder calls after warm = %d, want 1", got)
	}
	if got := warm.Header().Get(handlers.HeaderCache); got != "MISS" {
		b.Fatalf("warm X-Cache = %q, want MISS", got)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, newCacheEmbeddingRequest())
		if w.Code != http.StatusOK {
			b.Fatalf("hit status = %d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		if got := w.Header().Get(handlers.HeaderCache); got != "HIT" {
			b.Fatalf("hit X-Cache = %q, want HIT", got)
		}
	}
	if got := calls.Load(); got != 1 {
		b.Fatalf("embedder calls after cache hits = %d, want 1", got)
	}
}

func postCacheEmbedding(tb testing.TB, r http.Handler) *httptest.ResponseRecorder {
	tb.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, newCacheEmbeddingRequest())
	return w
}

func newCacheEmbeddingRequest() *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"test","input":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	return req
}

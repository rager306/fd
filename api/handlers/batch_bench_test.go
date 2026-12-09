package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fd-api/cache"

	"github.com/gin-gonic/gin"
)

const (
	benchEmbeddingsPath  = "/v1/embeddings"
	benchV1BatchPath     = "/v1/batch"
	benchContentTypeJSON = "application/json"
	benchModelID         = "deepvk/USER-bge-m3"
	benchEmbeddingDim    = 1024
)

type benchEmbedder struct {
	calls atomic.Int64
	texts atomic.Int64
}

func (e *benchEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	e.texts.Add(int64(len(texts)))
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec := make([]float32, benchEmbeddingDim)
		vec[0] = float32(len(text))
		vec[1] = 0.5
		out[i] = vec
	}
	return out, nil
}

// discardResponseWriter implements http.ResponseWriter without buffering the
// full response body into a growing bytes.Buffer on each benchmark iteration.
type discardResponseWriter struct {
	header http.Header
	code   int
}

func (w *discardResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header, 4)
	}
	return w.header
}

func (w *discardResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return len(p), nil
}

func (w *discardResponseWriter) WriteHeader(statusCode int) {
	w.code = statusCode
}

// benchSplitTieredCache wraps two real TieredCache instances: read holds the
// fixed pre-warmed L1 set so every benchmark iteration exercises the exact
// partial-hit mix, while write executes real L1 backfill writes without
// polluting read across iterations.
type benchSplitTieredCache struct {
	read         *cache.TieredCache
	write        *cache.TieredCache
	cacheLookups atomic.Int64
	cacheWrites  atomic.Int64
}

func newBenchSplitTieredCache(b *testing.B, cachedTexts []string) *benchSplitTieredCache {
	b.Helper()
	readLocal := cache.NewLocalCache(len(cachedTexts)*2+32, 0)
	writeLocal := cache.NewLocalCache(256, 0)
	b.Cleanup(func() {
		_ = readLocal.Close()
		_ = writeLocal.Close()
	})
	readTiered := cache.NewTieredCacheWithLogger(readLocal, nil, time.Hour, testLogger())
	writeTiered := cache.NewTieredCacheWithLogger(writeLocal, nil, time.Hour, testLogger())

	ctx := context.Background()
	for i, text := range cachedTexts {
		vec := make([]float32, benchEmbeddingDim)
		vec[0] = float32(i + 1)
		vec[1] = 0.25
		readTiered.Set(ctx, text, benchEmbeddingDim, vec)
	}
	return &benchSplitTieredCache{
		read:  readTiered,
		write: writeTiered,
	}
}

func (c *benchSplitTieredCache) GetIfPresent(ctx context.Context, key string, dim int) ([]float32, bool) {
	c.cacheLookups.Add(1)
	return c.read.GetIfPresent(ctx, key, dim)
}

func (c *benchSplitTieredCache) GetManyIfPresent(ctx context.Context, keys []string, dim int) map[int][]float32 {
	c.cacheLookups.Add(1)
	return c.read.GetManyIfPresent(ctx, keys, dim)
}

func (c *benchSplitTieredCache) Set(ctx context.Context, key string, dim int, emb []float32) {
	c.cacheWrites.Add(1)
	c.write.Set(ctx, key, dim, emb)
}

func (c *benchSplitTieredCache) SetMany(ctx context.Context, keys []string, dim int, embs [][]float32) {
	c.cacheWrites.Add(1)
	c.write.SetMany(ctx, keys, dim, embs)
}

func (c *benchSplitTieredCache) GetOrLoad(ctx context.Context, key string, dim int, loader func(context.Context) ([]float32, error)) ([]float32, error) {
	c.cacheLookups.Add(1)
	return c.read.GetOrLoad(ctx, key, dim, loader)
}

func buildPartialHit128Fixture() (cachedTexts, inputs []string) {
	const (
		totalChunks     = 4
		cachedPerChunk  = 25
		missesPerChunk  = 7
		uniqueMissCount = 18
		dupMissCount    = 10
	)
	cachedTexts = make([]string, totalChunks*cachedPerChunk)
	for i := range cachedTexts {
		cachedTexts[i] = fmt.Sprintf("cached-doc-%03d", i)
	}
	uniqueMisses := make([]string, uniqueMissCount)
	for i := range uniqueMisses {
		uniqueMisses[i] = fmt.Sprintf("miss-%02d-", i) + strings.Repeat("x", (uniqueMissCount-i)*24)
	}
	allMisses := make([]string, 0, uniqueMissCount+dupMissCount)
	allMisses = append(allMisses, uniqueMisses...)
	allMisses = append(allMisses, uniqueMisses[:dupMissCount]...)

	inputs = make([]string, 0, totalChunks*(cachedPerChunk+missesPerChunk))
	cachedIdx := 0
	for chunk := 0; chunk < totalChunks; chunk++ {
		for i := 0; i < cachedPerChunk; i++ {
			inputs = append(inputs, cachedTexts[cachedIdx])
			cachedIdx++
		}
		for m := 0; m < missesPerChunk; m++ {
			inputs = append(inputs, allMisses[m*totalChunks+chunk])
		}
	}
	return cachedTexts, inputs
}

func buildV1Batch20x4Fixture() (cachedTexts []string, batches [][]string) {
	const (
		groupCount      = 20
		groupSize       = 4
		cachedCount     = 50
		uniqueMissCount = 20
	)
	cachedTexts = make([]string, cachedCount)
	for i := range cachedTexts {
		cachedTexts[i] = fmt.Sprintf("v1batch-cached-%02d", i)
	}
	uniqueMisses := make([]string, uniqueMissCount)
	for i := range uniqueMisses {
		uniqueMisses[i] = fmt.Sprintf("v1batch-miss-%02d-", i) + strings.Repeat("y", (uniqueMissCount-i)*20)
	}

	batches = make([][]string, 0, groupCount)
	firstMisses := uniqueMisses[:10]
	secondMisses := uniqueMisses[10:]
	remCached := cachedTexts
	for g := range firstMisses {
		group := make([]string, 0, groupSize)
		group = append(group, remCached[0], remCached[1], firstMisses[g], secondMisses[g])
		remCached = remCached[2:]
		batches = append(batches, group)
	}
	for g := range firstMisses {
		group := make([]string, 0, groupSize)
		group = append(group, remCached[0], remCached[1], remCached[2], firstMisses[g])
		remCached = remCached[3:]
		batches = append(batches, group)
	}
	return cachedTexts, batches
}

func reportOrchestrationMetrics(b *testing.B, embedder *benchEmbedder, countingCache *benchSplitTieredCache) {
	b.Helper()
	n := float64(b.N)
	b.ReportMetric(float64(embedder.calls.Load())/n, "embed_calls/op")
	b.ReportMetric(float64(embedder.texts.Load())/n, "embed_texts/op")
	b.ReportMetric(float64(countingCache.cacheLookups.Load())/n, "cache_lookups/op")
	b.ReportMetric(float64(countingCache.cacheWrites.Load())/n, "cache_writes/op")
}

func BenchmarkBatchOrchestration_PartialHit128(b *testing.B) {
	gin.SetMode(gin.TestMode)
	cachedTexts, inputs := buildPartialHit128Fixture()
	countingCache := newBenchSplitTieredCache(b, cachedTexts)
	embedder := &benchEmbedder{}
	handler := NewEmbeddingsHandler(embedder, countingCache, benchModelID, testLogger())
	ctx := context.Background()
	c, _ := gin.CreateTestContext(&discardResponseWriter{})

	embedder.calls.Store(0)
	embedder.texts.Store(0)
	countingCache.cacheLookups.Store(0)
	countingCache.cacheWrites.Store(0)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		embs, _, status, ok := handler.embeddingsFromCacheOrModel(ctx, inputs, benchEmbeddingDim, c)
		if !ok || status != cacheMiss || len(embs) != len(inputs) {
			b.Fatalf("ok=%v status=%q len=%d", ok, status, len(embs))
		}
	}
	b.StopTimer()

	reportOrchestrationMetrics(b, embedder, countingCache)
}

func BenchmarkCreateEmbedding_PartialHit128(b *testing.B) {
	gin.SetMode(gin.TestMode)
	cachedTexts, inputs := buildPartialHit128Fixture()
	payload, err := json.Marshal(testEmbeddingsPayload{
		Model: benchModelID,
		Input: inputs,
	})
	if err != nil {
		b.Fatalf("marshal payload: %v", err)
	}

	countingCache := newBenchSplitTieredCache(b, cachedTexts)
	embedder := &benchEmbedder{}
	handler := NewEmbeddingsHandler(embedder, countingCache, benchModelID, testLogger())
	router := gin.New()
	router.POST(benchEmbeddingsPath, handler.CreateEmbedding)

	embedder.calls.Store(0)
	embedder.texts.Store(0)
	countingCache.cacheLookups.Store(0)
	countingCache.cacheWrites.Store(0)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, benchEmbeddingsPath, bytes.NewReader(payload))
		req.Header.Set("Content-Type", benchContentTypeJSON)
		w := &discardResponseWriter{}
		router.ServeHTTP(w, req)
		if w.code != http.StatusOK {
			b.Fatalf("status = %d, want 200", w.code)
		}
	}
	b.StopTimer()

	reportOrchestrationMetrics(b, embedder, countingCache)
}

func BenchmarkV1Batch_PartialHit20x4(b *testing.B) {
	gin.SetMode(gin.TestMode)
	cachedTexts, batches := buildV1Batch20x4Fixture()
	payload, err := json.Marshal(v1BatchRequest{
		Batches: batches,
	})
	if err != nil {
		b.Fatalf("marshal payload: %v", err)
	}

	countingCache := newBenchSplitTieredCache(b, cachedTexts)
	embedder := &benchEmbedder{}
	handler := NewV1BatchHandler(embedder, countingCache, testLogger())
	router := gin.New()
	router.POST(benchV1BatchPath, handler.CreateBatch)

	embedder.calls.Store(0)
	embedder.texts.Store(0)
	countingCache.cacheLookups.Store(0)
	countingCache.cacheWrites.Store(0)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, benchV1BatchPath, bytes.NewReader(payload))
		req.Header.Set("Content-Type", benchContentTypeJSON)
		w := &discardResponseWriter{}
		router.ServeHTTP(w, req)
		if w.code != http.StatusOK {
			b.Fatalf("status = %d, want 200", w.code)
		}
	}
	b.StopTimer()

	reportOrchestrationMetrics(b, embedder, countingCache)
}

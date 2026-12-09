package cache

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

var benchmarkTieredHits map[int][]float32

func BenchmarkLocalCacheGetHit(b *testing.B) {
	c := NewLocalCache(1000, 0)
	b.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	hotKey := TextDigest("hot")
	c.Set(ctx, hotKey, make([]float32, 1024), time.Minute)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := c.Get(ctx, hotKey); !ok {
			b.Fatal("unexpected cache miss")
		}
	}
}

func BenchmarkLocalCacheSet(b *testing.B) {
	c := NewLocalCache(1000, 0)
	b.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	keys := make([][32]byte, 256)
	for i := range keys {
		keys[i] = TextDigest(fmt.Sprintf("key-%d", i))
	}
	value := make([]float32, 1024)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Set(ctx, keys[i%len(keys)], value, time.Minute)
	}
}

func newClosedBenchValkeyCache(b *testing.B, prefix string) *ValkeyCache {
	b.Helper()
	// Attach a closed Valkey client with MinIdleConns=0 only so pre-edit
	// TieredCache.Set does not nil-panic during setup without spawning background
	// dial retries; the timed loop is 100% L1 hits and never touches Valkey.
	valkeyStub := &ValkeyCache{
		client:      redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MinIdleConns: 0, MaxRetries: -1}),
		prefix:      prefix,
		namespace:   "v2",
		ttl:         time.Hour,
		keyFastPath: true,
	}
	_ = valkeyStub.Close()
	b.Cleanup(func() { _ = valkeyStub.Close() })
	return valkeyStub
}

func benchmarkTieredCacheGetManyIfPresentL1Hit(b *testing.B, inputs []string) {
	b.Helper()
	local := NewLocalCache(len(inputs)*2, 0)
	b.Cleanup(func() { _ = local.Close() })
	valkeyStub := newClosedBenchValkeyCache(b, "tiered-bench:")
	tc := NewTieredCacheWithLogger(local, valkeyStub, time.Hour, newDiscardLogger())

	ctx := context.Background()
	setupCtx, cancelSetup := context.WithCancel(ctx)
	cancelSetup()
	vec := make([]float32, 1024)
	for i := range vec {
		vec[i] = float32(i) * 0.001
	}
	for _, text := range inputs {
		tc.Set(setupCtx, text, 1024, vec)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hits := tc.GetManyIfPresent(ctx, inputs, 1024)
		if len(hits) != len(inputs) {
			b.Fatalf("hits = %d, want %d", len(hits), len(inputs))
		}
		benchmarkTieredHits = hits
	}
	b.StopTimer()

	residentBytes := local.totalBytes()
	b.ReportMetric(float64(residentBytes)/float64(len(inputs)), "resident-B/entry")
}

func BenchmarkTieredCacheGetManyIfPresent_L1HitShort(b *testing.B) {
	inputs := make([]string, 128)
	for i := range inputs {
		inputs[i] = fmt.Sprintf("short-cache-query-%03d-sample-txt", i)
	}
	benchmarkTieredCacheGetManyIfPresentL1Hit(b, inputs)
}

func BenchmarkTieredCacheGetManyIfPresent_L1HitLegalArticle8KB(b *testing.B) {
	inputs := make([]string, 32)
	for i := range inputs {
		prefix := fmt.Sprintf("article-%03d:", i)
		inputs[i] = prefix + strings.Repeat("a", 8192-len(prefix))
	}
	benchmarkTieredCacheGetManyIfPresentL1Hit(b, inputs)
}

func BenchmarkLocalCacheGetSetParallel(b *testing.B) {
	const keyCount = 2048
	c := NewLocalCache(keyCount*2, 0)
	b.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	keys := make([][32]byte, keyCount)
	vec := make([]float32, 1024)
	for i := range keys {
		keys[i] = TextDigest(fmt.Sprintf("parallel-key-%04d", i))
		c.Set(ctx, keys[i], vec, time.Hour)
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			k := keys[i%keyCount]
			if i%8 == 0 {
				c.Set(ctx, k, vec, time.Hour)
			} else if _, ok := c.Get(ctx, k); !ok {
				b.Errorf("unexpected miss")
				return
			}
			i++
		}
	})
}

func BenchmarkTieredCacheGetManyIfPresentParallel(b *testing.B) {
	const totalKeys = 2048
	local := NewLocalCache(totalKeys*2, 0)
	b.Cleanup(func() { _ = local.Close() })
	valkeyStub := newClosedBenchValkeyCache(b, "tiered-par-bench:")
	tc := NewTieredCacheWithLogger(local, valkeyStub, time.Hour, newDiscardLogger())

	ctx := context.Background()
	setupCtx, cancelSetup := context.WithCancel(ctx)
	cancelSetup()
	vec := make([]float32, 1024)
	batches := make([][]string, 16)
	for bi := range batches {
		batches[bi] = make([]string, 64)
		for j := range batches[bi] {
			text := fmt.Sprintf("parallel-batch-%02d-item-%03d", bi, j)
			batches[bi][j] = text
			tc.Set(setupCtx, text, 1024, vec)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			hits := tc.GetManyIfPresent(ctx, batches[i%len(batches)], 1024)
			if len(hits) != 64 {
				b.Errorf("hits = %d, want 64", len(hits))
				return
			}
			i++
		}
	})
}

func newBenchFakeValkeyCache(b *testing.B, prefix string) *ValkeyCache {
	b.Helper()
	srv := newFakeRESPServer(b)
	srv.skipRecord = true
	valkey, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions(prefix, 4))
	if err != nil {
		b.Fatalf("NewValkeyCacheWithOptions: %v", err)
	}
	b.Cleanup(func() { _ = valkey.Close() })
	return valkey
}

func BenchmarkTieredCacheGetSingleL2Hit(b *testing.B) {
	valkey := newBenchFakeValkeyCache(b, "bench-l2:")
	ctx := context.Background()
	vec := make([]float32, canonicalEmbeddingDim)
	for i := range vec {
		vec[i] = float32(i) * 0.001
	}
	const key = "single-l2-hit-key"
	if err := valkey.Set(ctx, key, vec, canonicalEmbeddingDim); err != nil {
		b.Fatalf("seed valkey: %v", err)
	}
	local := NewLocalCache(1024, 0)
	b.Cleanup(func() { _ = local.Close() })
	tc := NewTieredCacheWithLogger(local, valkey, time.Hour, newDiscardLogger())
	digest := TextDigest(key)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		local.Delete(ctx, digest)
		hits := tc.GetManyIfPresent(ctx, []string{key}, canonicalEmbeddingDim)
		if len(hits) != 1 {
			b.Fatalf("hits = %d, want 1", len(hits))
		}
		benchmarkTieredHits = hits
	}
}

func BenchmarkTieredCacheBackfillFromL2_64(b *testing.B) {
	valkey := newBenchFakeValkeyCache(b, "bench-l2-64:")
	ctx := context.Background()
	vec := make([]float32, canonicalEmbeddingDim)
	for i := range vec {
		vec[i] = float32(i) * 0.001
	}
	keys := make([]string, 64)
	vecs := make([][]float32, 64)
	for i := range keys {
		keys[i] = fmt.Sprintf("l2-backfill-key-%03d", i)
		vecs[i] = vec
	}
	if err := valkey.SetMany(ctx, keys, vecs); err != nil {
		b.Fatalf("seed valkey batch: %v", err)
	}
	local := NewLocalCache(2048, 0)
	b.Cleanup(func() { _ = local.Close() })
	tc := NewTieredCacheWithLogger(local, valkey, time.Hour, newDiscardLogger())

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		local.Flush(ctx)
		b.StartTimer()
		hits := tc.GetManyIfPresent(ctx, keys, canonicalEmbeddingDim)
		if len(hits) != len(keys) {
			b.Fatalf("hits = %d, want %d", len(hits), len(keys))
		}
		benchmarkTieredHits = hits
	}
}

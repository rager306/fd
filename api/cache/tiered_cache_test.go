package cache

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testCanonicalDim = 1024

func makeTestVector(dim int, base float32) []float32 {
	emb := make([]float32, dim)
	for i := range emb {
		emb[i] = base + float32(i)
	}
	return emb
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newDiscardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestTieredCache_GetOrLoad_SharesCanonicalEmbeddingAcrossDimensions(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(100, time.Minute)
	defer func() { assert.NoError(t, local.Close()) }()
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 2))
	require.NoError(t, err)
	defer func() { assert.NoError(t, valkeyCache.Close()) }()
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, newDiscardLogger())

	loads := 0
	loader := func(callCtx context.Context) ([]float32, error) {
		if err := callCtx.Err(); err != nil {
			return nil, err
		}
		loads++
		return makeTestVector(testCanonicalDim, 0), nil
	}

	// Cold 512 followed by hot 1024 reuses the canonical 1024-d entry.
	got512, err := tc.GetOrLoad(ctx, "same text", 512, loader)
	require.NoError(t, err, "512d GetOrLoad")
	assert.Len(t, got512, 512)
	assert.Equal(t, 512, cap(got512))

	got1024, err := tc.GetOrLoad(ctx, "same text", 1024, loader)
	require.NoError(t, err, "1024d GetOrLoad")
	assert.Len(t, got1024, 1024)
	assert.Equal(t, 1024, cap(got1024))
	assert.Equal(t, 1, loads, "loader should run once across 512 and 1024 dimensions")
	assert.Equal(t, got1024[:512], got512)

	// Cold 1024 followed by hot 512 also hits L1 with zero L2 or loader calls.
	loads = 0
	gotFull, err := tc.GetOrLoad(ctx, "reverse text", 1024, loader)
	require.NoError(t, err)
	assert.Len(t, gotFull, 1024)
	srv.ResetCommands()

	gotHalf, err := tc.GetOrLoad(ctx, "reverse text", 512, loader)
	require.NoError(t, err)
	assert.Len(t, gotHalf, 512)
	assert.Equal(t, 512, cap(gotHalf))
	assert.Equal(t, gotFull[:512], gotHalf)
	assert.Equal(t, 1, loads)
	assert.Empty(t, srv.Commands(), "512d read after 1024d store should hit L1 with zero Valkey traffic")

	// Delete with dim=512 evicts canonical L1 plus both :d1024 and legacy :d512 Valkey keys.
	legacyBlob, err := marshalEmbedding(makeTestVector(512, 1), 512)
	require.NoError(t, err)
	srv.SetRaw(valkeyCache.key("reverse text", 512), legacyBlob)
	require.NoError(t, tc.Delete(ctx, "reverse text", 512))
	_, still1024 := srv.GetRaw(valkeyCache.key("reverse text", 1024))
	_, still512 := srv.GetRaw(valkeyCache.key("reverse text", 512))
	assert.False(t, still1024, ":d1024 key should be evicted")
	assert.False(t, still512, "legacy :d512 key should be evicted")
	_, ok := tc.GetIfPresent(ctx, "reverse text", 1024)
	assert.False(t, ok, "canonical L1 entry should be evicted")
}

func TestTieredCache_GetOrLoad_SingleflightMixedDimensions(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(100, time.Minute)
	defer func() { assert.NoError(t, local.Close()) }()
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 2))
	require.NoError(t, err)
	defer func() { assert.NoError(t, valkeyCache.Close()) }()
	var logs syncLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, logger)

	loaderEntered := make(chan struct{})
	releaseLoader := make(chan struct{})
	var loads atomic.Int32
	loader := func(callCtx context.Context) ([]float32, error) {
		if err := callCtx.Err(); err != nil {
			return nil, err
		}
		if loads.Add(1) == 1 {
			close(loaderEntered)
			<-releaseLoader
		}
		return makeTestVector(testCanonicalDim, 10), nil
	}

	var (
		got512  []float32
		err512  error
		got1024 []float32
		err1024 error
		wg      sync.WaitGroup
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		got512, err512 = tc.GetOrLoad(ctx, "race-key", 512, loader)
	}()

	<-loaderEntered

	wg.Add(1)
	go func() {
		defer wg.Done()
		got1024, err1024 = tc.GetOrLoad(ctx, "race-key", 1024, loader)
	}()

	// Give the 1024-d follower a moment to park on singleflight.Do before releasing.
	time.Sleep(25 * time.Millisecond)
	close(releaseLoader)
	wg.Wait()

	require.NoError(t, err512)
	require.NoError(t, err1024)
	assert.Equal(t, int32(1), loads.Load(), "singleflight should coalesce 512 and 1024 callers")
	assert.Contains(t, logs.String(), "cache_singleflight_shared", "follower must actually coalesce via singleflight rather than hitting L1 after completion")
	require.Len(t, got512, 512)
	assert.Equal(t, 512, cap(got512))
	require.Len(t, got1024, 1024)
	assert.Equal(t, 1024, cap(got1024))
	assert.Equal(t, got1024[:512], got512)
	assert.Equal(t, float32(10+1023), got1024[1023])
}

func TestTieredCache_ReturnedSlicesAreCapClippedAndImmutable(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(100, time.Minute)
	defer func() { assert.NoError(t, local.Close()) }()
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 2))
	require.NoError(t, err)
	defer func() { assert.NoError(t, valkeyCache.Close()) }()
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, newDiscardLogger())

	oversized := make([]float32, testCanonicalDim, 1344)
	for i := range oversized {
		oversized[i] = float32(i + 1)
	}
	tc.Set(ctx, "immutable-key", 1024, oversized)
	// Mutating the caller's slice after Set must never corrupt L1.
	oversized[0] = -777

	got512, ok := tc.GetIfPresent(ctx, "immutable-key", 512)
	require.True(t, ok, "512d hit after 1024d Set")
	require.Len(t, got512, 512)
	assert.Equal(t, 512, cap(got512), "returned 512d view must be cap-clipped")

	// Concurrent append on returned 512d views must never race with or corrupt cached 1024d data.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v512, hit := tc.GetIfPresent(ctx, "immutable-key", 512)
			if hit {
				v512 = append(v512, 999)
				if v512[512] != 999 {
					t.Errorf("appended value = %v, want 999", v512[512])
				}
			}
			v1024, hit := tc.GetIfPresent(ctx, "immutable-key", 1024)
			if hit && v1024[512] != 513 {
				t.Errorf("cached index 512 corrupted to %v, want 513", v1024[512])
			}
		}()
	}
	wg.Wait()

	got1024, ok := tc.GetIfPresent(ctx, "immutable-key", 1024)
	require.True(t, ok)
	require.Len(t, got1024, 1024)
	assert.Equal(t, 1024, cap(got1024), "stored L1 vector must have exact capacity 1024")
	assert.Equal(t, float32(1), got1024[0], "caller mutation after Set must not affect L1")
	assert.Equal(t, float32(513), got1024[512], "append on 512d view must not overwrite index 512")
}

func TestTieredCache_L2CooldownSkipsValkeyAfterTransportError(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(100, time.Minute)
	defer func() { assert.NoError(t, local.Close()) }()
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 2))
	require.NoError(t, err)
	defer func() { assert.NoError(t, valkeyCache.Close()) }()
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, newDiscardLogger())

	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdGet || cmd[0] == respCmdMGet {
			return []byte("-ERR valkey transport failure\r\n"), true
		}
		return nil, false
	})

	hits := tc.GetManyIfPresent(ctx, []string{"cold-1"}, 1024)
	assert.Empty(t, hits)

	// Clear recorded commands and restore healthy replies; cooldown should suppress L2 reads/writes.
	srv.SetHandler(nil)
	srv.ResetCommands()

	hits = tc.GetManyIfPresent(ctx, []string{"cold-2"}, 1024)
	assert.Empty(t, hits)
	tc.Set(ctx, "local-during-cooldown", 1024, makeTestVector(testCanonicalDim, 5))

	for _, cmd := range srv.Commands() {
		assert.NotEqual(t, respCmdGet, cmd[0], "GET should be skipped during L2 cooldown")
		assert.NotEqual(t, respCmdMGet, cmd[0], "MGET should be skipped during L2 cooldown")
		assert.NotEqual(t, respCmdSet, cmd[0], "SET should be skipped during L2 cooldown")
	}

	got, ok := tc.GetIfPresent(ctx, "local-during-cooldown", 512)
	require.True(t, ok, "L1 must remain active during L2 cooldown")
	assert.Len(t, got, 512)

	// Management/invalidation operations must never be suppressed by L2 cooldown.
	require.NoError(t, tc.Ping(ctx))
	require.NoError(t, tc.Delete(ctx, "local-during-cooldown", 1024))
	_, err = tc.Flush(ctx)
	require.NoError(t, err)
	_ = tc.ValkeySize(ctx)

	var seenPing, seenDel, seenScan bool
	for _, cmd := range srv.Commands() {
		switch cmd[0] {
		case respCmdPing:
			seenPing = true
		case respCmdDel:
			seenDel = true
		case respCmdScan:
			seenScan = true
		}
	}
	assert.True(t, seenPing, "Ping must bypass L2 cooldown")
	assert.True(t, seenDel, "Delete must bypass L2 cooldown")
	assert.True(t, seenScan, "Flush/ValkeySize must bypass L2 cooldown")
}

func TestTieredCache_L2CooldownExpiresAndIgnoresContextCancellation(t *testing.T) {
	srv := newFakeRESPServer(t)
	local := NewLocalCache(100, time.Minute)
	defer func() { assert.NoError(t, local.Close()) }()
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 2))
	require.NoError(t, err)
	defer func() { assert.NoError(t, valkeyCache.Close()) }()
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, newDiscardLogger())

	clock := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	tc.now = func() time.Time { return clock }

	// Caller context cancellation must not trip the global L2 cooldown.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = tc.GetManyIfPresent(canceledCtx, []string{"cancel-key"}, 1024)
	assert.False(t, tc.inL2ReadCooldown(), "context cancellation must not trip L2 read cooldown")
	assert.False(t, tc.inL2WriteCooldown(), "context cancellation must not trip L2 write cooldown")

	// Transport error trips both read and write cooldowns until clock advances past defaultL2Cooldown.
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdGet || cmd[0] == respCmdMGet {
			return []byte("-ERR temporary blip\r\n"), true
		}
		return nil, false
	})
	_ = tc.GetManyIfPresent(context.Background(), []string{"blip-key"}, 1024)
	assert.True(t, tc.inL2ReadCooldown())
	assert.True(t, tc.inL2WriteCooldown())

	srv.SetHandler(nil)
	srv.ResetCommands()
	clock = clock.Add(defaultL2Cooldown + time.Millisecond)
	assert.False(t, tc.inL2ReadCooldown(), "read cooldown should expire once deadline passes")
	assert.False(t, tc.inL2WriteCooldown(), "write cooldown should expire once deadline passes")

	_ = tc.GetManyIfPresent(context.Background(), []string{"after-cooldown"}, 1024)
	require.Len(t, srv.Commands(), 1)
	assert.Equal(t, respCmdGet, srv.Commands()[0][0])
}

func TestTieredCache_GetOrLoad_ShortMockVectorPassesThroughUncached(t *testing.T) {
	ctx := context.Background()
	local := NewLocalCache(100, time.Minute)
	defer func() { assert.NoError(t, local.Close()) }()
	tc := NewTieredCacheWithLogger(local, nil, time.Minute, newDiscardLogger())

	got, err := tc.GetOrLoad(ctx, "mock", 3, func(context.Context) ([]float32, error) {
		return []float32{1, 2, 3, 4}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, []float32{1, 2, 3}, got)
	assert.Equal(t, 3, cap(got))
	assert.Equal(t, 0, local.Size(), "non-1024 vector must not enter canonical L1")
}

func TestTieredCache_GetOrLoad_ReturnsErrorForShortEmbedding(t *testing.T) {
	ctx := context.Background()
	local := NewLocalCache(100, time.Minute)
	valkey := NewValkeyCache("127.0.0.1:0", "test:", 1)
	defer func() { assert.NoError(t, valkey.Close()) }()
	tc := NewTieredCacheWithLogger(local, valkey, time.Minute, newDiscardLogger())

	_, err := tc.GetOrLoad(ctx, "short text", 512, func(context.Context) ([]float32, error) {
		return make([]float32, 128), nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shorter than requested dimension")
}

func TestTieredCache_GetOrLoad_EmitsDebugCachePathWithoutRawKey(t *testing.T) {
	ctx := context.Background()
	local := NewLocalCache(100, time.Minute)
	valkey := NewValkeyCache("127.0.0.1:0", "test:", 1)
	defer func() { assert.NoError(t, valkey.Close()) }()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	tc := NewTieredCacheWithLogger(local, valkey, time.Minute, logger)

	const rawText = "sensitive benchmark text"
	loader := func(context.Context) ([]float32, error) {
		return make([]float32, 1024), nil
	}

	_, err := tc.GetOrLoad(ctx, rawText, 1024, loader)
	require.NoError(t, err, "first GetOrLoad")
	_, err = tc.GetOrLoad(ctx, rawText, 1024, loader)
	require.NoError(t, err, "second GetOrLoad")

	got := logs.String()
	for _, event := range []string{"cache_miss_load", "cache_l1_hit"} {
		assert.Contains(t, got, event)
	}
	assert.NotContains(t, got, rawText, "cache logs should not leak raw key text")
}

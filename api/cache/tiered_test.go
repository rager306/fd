package cache

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func floatsToBytes(t *testing.T, emb []float32) []byte {
	t.Helper()
	buf := new(bytes.Buffer)
	require.NoError(t, binary.Write(buf, binary.LittleEndian, emb))
	return buf.Bytes()
}

func TestTieredCacheDeleteRemovesLocalEntryWithoutValkey(t *testing.T) {
	ctx := context.Background()
	local := NewLocalCache(100, time.Minute)
	defer func() { require.NoError(t, local.Close()) }()
	tc := NewTieredCacheWithLogger(local, nil, time.Minute, newDiscardLogger())
	vec := make([]float32, canonicalEmbeddingDim)
	vec[0] = 42
	digest := TextDigest("hello")
	local.Set(ctx, digest, vec, time.Minute)

	require.NoError(t, tc.Delete(ctx, "hello", 512))
	if _, ok := local.Get(ctx, digest); ok {
		t.Fatal("local entry survived tiered delete")
	}
}

func TestTieredCacheFlushRemovesLocalEntriesWithoutValkey(t *testing.T) {
	ctx := context.Background()
	local := NewLocalCache(100, time.Minute)
	defer func() { require.NoError(t, local.Close()) }()
	tc := NewTieredCacheWithLogger(local, nil, time.Minute, newDiscardLogger())
	local.Set(ctx, TextDigest("a"), makeTestVector(canonicalEmbeddingDim, 1), time.Minute)
	local.Set(ctx, TextDigest("b"), makeTestVector(canonicalEmbeddingDim, 2), time.Minute)

	deleted, err := tc.Flush(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), deleted)
	assert.Equal(t, 0, local.currentSize())
}

func TestTieredCacheLocalSizeReportsLocalEntries(t *testing.T) {
	ctx := context.Background()
	local := NewLocalCache(100, time.Minute)
	defer func() { require.NoError(t, local.Close()) }()
	tc := NewTieredCacheWithLogger(local, nil, time.Minute, newDiscardLogger())
	local.Set(ctx, TextDigest("a"), makeTestVector(canonicalEmbeddingDim, 1), time.Minute)
	if got := tc.LocalSize(); got != 1 {
		t.Fatalf("LocalSize = %d, want 1", got)
	}
}

func TestTieredCacheGetManyIfPresentUsesLocalHitsByIndex(t *testing.T) {
	ctx := context.Background()
	local := NewLocalCache(100, time.Minute)
	defer func() { require.NoError(t, local.Close()) }()
	tc := NewTieredCacheWithLogger(local, nil, time.Minute, newDiscardLogger())

	vecA := makeTestVector(canonicalEmbeddingDim, 1)
	vecC := makeTestVector(canonicalEmbeddingDim, 3)
	local.Set(ctx, TextDigest("a"), vecA, time.Minute)
	local.Set(ctx, TextDigest("c"), vecC, time.Minute)

	hits := tc.GetManyIfPresent(ctx, []string{"a", "b", "c"}, 1024)
	require.Len(t, hits, 2)
	assert.Equal(t, float32(1), hits[0][0])
	_, ok := hits[1]
	assert.False(t, ok, "middle miss should be omitted")
	assert.Equal(t, float32(3), hits[2][0])
}

func TestRespBulkBytes(t *testing.T) {
	data := []byte{1, 2, 3}
	got, ok := respBulkBytes(string(data))
	require.True(t, ok)
	assert.Equal(t, data, got)
	got, ok = respBulkBytes(data)
	require.True(t, ok)
	assert.Equal(t, data, got)
	_, ok = respBulkBytes(nil)
	assert.False(t, ok)
	_, ok = respBulkBytes(123)
	assert.False(t, ok)
}

func TestFloatsToBytes_RoundTrip(t *testing.T) {
	original := []float32{1.5, 2.5, -0.5, 1024.0}
	data := floatsToBytes(t, original)

	var restored []float32
	for i := 0; i < len(original); i++ {
		var v float32
		require.NoError(t, binary.Read(bytes.NewReader(data[i*4:]), binary.LittleEndian, &v))
		restored = append(restored, v)
	}

	require.Len(t, restored, len(original))
	for i := range restored {
		assert.Equal(t, original[i], restored[i], "mismatch at index %d", i)
	}
}

func TestFloatsToBytes_512d(t *testing.T) {
	emb := make([]float32, 512)
	for i := range emb {
		emb[i] = float32(i) * 0.001
	}
	data := floatsToBytes(t, emb)
	assert.Len(t, data, 512*4)
}

func TestTieredCache_GetManyIfPresent_DeduplicatesAndCountsOriginalSlots(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(100, time.Minute)
	defer func() { require.NoError(t, local.Close()) }()
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 2))
	require.NoError(t, err)
	defer func() { require.NoError(t, valkeyCache.Close()) }()
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, newDiscardLogger())

	const (
		dupKeyA  = "dup-a"
		missKeyB = "miss-b"
	)
	vecA := makeTestVector(testCanonicalDim, 7)
	require.NoError(t, valkeyCache.Set(ctx, dupKeyA, vecA, 1024))
	srv.ResetCommands()

	counts := map[string]int{}
	tc.SetCacheObserver(func(tier string, _ bool) {
		counts[tier]++
	})

	inputs := []string{dupKeyA, dupKeyA, missKeyB, missKeyB, dupKeyA}
	hits := tc.GetManyIfPresent(ctx, inputs, 512)

	require.Len(t, hits, 3)
	for _, idx := range []int{0, 1, 4} {
		require.Len(t, hits[idx], 512)
		assert.Equal(t, 512, cap(hits[idx]))
		assert.Equal(t, float32(7), hits[idx][0])
	}
	assert.Equal(t, 0, counts["l1"])
	assert.Equal(t, 3, counts["l2"], "each original slot resolved from L2 must be observed")
	assert.Equal(t, 2, counts["miss"], "each original missing slot must be observed")

	cmds := srv.Commands()
	require.Len(t, cmds, 1, "expected exactly one MGET command")
	assert.Equal(t, respCmdMGet, cmds[0][0])
	assert.Len(t, cmds[0][1:], 2, "MGET must only query deduplicated unique keys")

	// Second call resolves dup-a from L1 and queries only miss-b in L2.
	srv.ResetCommands()
	counts = map[string]int{}
	hits = tc.GetManyIfPresent(ctx, inputs, 1024)
	require.Len(t, hits, 3)
	assert.Equal(t, 3, counts["l1"])
	assert.Equal(t, 0, counts["l2"])
	assert.Equal(t, 2, counts["miss"])
	cmds = srv.Commands()
	require.Len(t, cmds, 1)
	assert.Equal(t, respCmdMGet, cmds[0][0])
	assert.Len(t, cmds[0][1:], 1, "MGET must skip unique keys already satisfied by L1")
}

func TestTieredCache_GetManyIfPresent_BackfillsPartialL2HitsOnChunkError(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(500, time.Minute)
	defer func() { require.NoError(t, local.Close()) }()
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 2))
	require.NoError(t, err)
	defer func() { require.NoError(t, valkeyCache.Close()) }()
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, newDiscardLogger())

	const total = 300
	texts := make([]string, total)
	for i := 0; i < total; i++ {
		texts[i] = fmt.Sprintf("partial-%03d", i)
		blob, marshalErr := marshalEmbedding(makeTestVector(testCanonicalDim, float32(i)), testCanonicalDim)
		require.NoError(t, marshalErr)
		srv.SetRaw(valkeyCache.key(texts[i], testCanonicalDim), blob)
	}
	srv.ResetCommands()

	var mgets atomic.Int32
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdMGet && mgets.Add(1) == 2 {
			return []byte("-ERR chunk2 boom\r\n"), true
		}
		return nil, false
	})

	hits := tc.GetManyIfPresent(ctx, texts, 512)
	assert.Len(t, hits, 128, "chunk 1 hits must be returned despite chunk 2 error")
	assert.Equal(t, 128, local.Size(), "chunk 1 hits must be backfilled into L1")
	assert.Len(t, srv.Commands(), 2, "chunk 3 must be skipped after chunk 2 error")

	// Chunk 1 entries are now served directly from L1 even while L2 is in cooldown.
	srv.ResetCommands()
	secondHits := tc.GetManyIfPresent(ctx, texts[:128], 1024)
	assert.Len(t, secondHits, 128)
	assert.Empty(t, srv.Commands())
}

func TestTieredCache_SetAndSetManyWithoutValkeyDoNotPanic(t *testing.T) {
	ctx := context.Background()
	local := NewLocalCache(100, time.Minute)
	defer func() { require.NoError(t, local.Close()) }()
	tc := NewTieredCacheWithLogger(local, nil, time.Minute, newDiscardLogger())

	tc.Set(ctx, "local-only", 1024, makeTestVector(testCanonicalDim, 3))
	tc.SetMany(ctx, []string{"batch-1", "batch-short", "batch-2"}, 1024, [][]float32{
		makeTestVector(testCanonicalDim, 11),
		makeTestVector(16, 0), // non-canonical mock vector must be skipped
		makeTestVector(testCanonicalDim, 22),
	})

	got, ok := tc.GetIfPresent(ctx, "local-only", 512)
	require.True(t, ok)
	require.Len(t, got, 512)
	assert.Equal(t, 512, cap(got))
	assert.Equal(t, float32(3), got[0])

	hits := tc.GetManyIfPresent(ctx, []string{"batch-1", "batch-short", "batch-2"}, 512)
	require.Len(t, hits, 2)
	assert.Equal(t, float32(11), hits[0][0])
	_, hasShort := hits[1]
	assert.False(t, hasShort, "non-1024 vector must not enter canonical cache")
	assert.Equal(t, float32(22), hits[2][0])
}

func TestTieredCache_SetMany_PipelinesCanonicalWritesAndHonorsCooldown(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(200, time.Minute)
	defer func() { require.NoError(t, local.Close()) }()
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 1))
	require.NoError(t, err)
	defer func() { require.NoError(t, valkeyCache.Close()) }()
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, newDiscardLogger())

	const count = 32
	keys := make([]string, count)
	embs := make([][]float32, count)
	for i := 0; i < count; i++ {
		keys[i] = fmt.Sprintf("pipe-%02d", i)
		v := make([]float32, testCanonicalDim, 1344)
		v[0] = float32(i + 1)
		embs[i] = v
	}

	srv.ResetCommands()
	srv.RequirePipelinedSets(count)
	tc.SetMany(ctx, keys, 512, embs)
	// Mutating caller slices after SetMany must not affect L1.
	embs[0][0] = -999

	cmds := srv.Commands()
	require.Len(t, cmds, count)
	for _, cmd := range cmds {
		assert.Equal(t, respCmdSet, cmd[0])
		assert.True(t, strings.HasSuffix(cmd[1], ":d1024"), "SetMany must store canonical :d1024 key, got %q", cmd[1])
	}
	got0, ok := tc.GetIfPresent(ctx, keys[0], 1024)
	require.True(t, ok)
	assert.Equal(t, 1024, cap(got0), "L1 vector stored by SetMany must have exact cap 1024")
	assert.Equal(t, float32(1), got0[0], "caller mutation after SetMany must not affect L1")

	// A transport error during SetMany trips cooldown and suppresses follow-up L2 writes.
	srv.RequirePipelinedSets(0)
	srv.ResetCommands()
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdSet {
			return []byte("-ERR valkey write down\r\n"), true
		}
		return nil, false
	})
	tc.SetMany(ctx, []string{"err-1"}, 1024, [][]float32{makeTestVector(testCanonicalDim, 1)})
	srv.SetHandler(nil)
	srv.ResetCommands()

	tc.SetMany(ctx, []string{"during-cooldown"}, 1024, [][]float32{makeTestVector(testCanonicalDim, 42)})
	assert.Empty(t, srv.Commands(), "SetMany must skip Valkey during L2 write cooldown")
	gotCool, ok := tc.GetIfPresent(ctx, "during-cooldown", 512)
	require.True(t, ok, "SetMany must still populate L1 during L2 write cooldown")
	assert.Equal(t, float32(42), gotCool[0])
}

func TestTieredCache_WriteOnlyL2ErrorDoesNotDisableReads(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(100, time.Minute)
	defer func() { require.NoError(t, local.Close()) }()
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 2))
	require.NoError(t, err)
	defer func() { require.NoError(t, valkeyCache.Close()) }()
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, newDiscardLogger())

	require.NoError(t, valkeyCache.Set(ctx, "warm-l2-only", makeTestVector(testCanonicalDim, 77), 1024))

	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdSet {
			return []byte("-MISCONF Valkey is configured to save RDB snapshots\r\n"), true
		}
		return nil, false
	})
	tc.SetMany(ctx, []string{"write-fail-key"}, 1024, [][]float32{makeTestVector(testCanonicalDim, 1)})
	assert.True(t, tc.inL2WriteCooldown(), "write error should arm L2 write cooldown")
	assert.False(t, tc.inL2ReadCooldown(), "write-only Valkey error must not disable L2 reads")

	srv.ResetCommands()
	var tiers []string
	tc.SetCacheObserver(func(tier string, hit bool) {
		if hit {
			tiers = append(tiers, tier)
		}
	})
	got, ok := tc.GetIfPresent(ctx, "warm-l2-only", 512)
	require.True(t, ok, "L2 reads must remain active during write-only Valkey fault")
	require.Len(t, got, 512)
	assert.Equal(t, 512, cap(got))
	assert.Equal(t, float32(77), got[0])
	assert.Equal(t, []string{"l2"}, tiers)

	srv.ResetCommands()
	gotL1, ok := tc.GetIfPresent(ctx, "warm-l2-only", 1024)
	require.True(t, ok)
	require.Len(t, gotL1, 1024)
	assert.Equal(t, 1024, cap(gotL1))
	assert.Empty(t, srv.Commands(), "single-key L2 hit must backfill L1")
	assert.Equal(t, []string{"l2", "l1"}, tiers)
}

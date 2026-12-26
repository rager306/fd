package cache

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newFencingTestCache(t *testing.T) (*TieredCache, *ValkeyCache, *fakeRESPServer) {
	t.Helper()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(200, time.Minute)
	t.Cleanup(func() { assert.NoError(t, local.Close()) })
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 4))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, valkeyCache.Close()) })
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, newDiscardLogger())
	return tc, valkeyCache, srv
}

func assertChannelPending(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s completed while blocking barrier was held", label)
	case <-time.After(25 * time.Millisecond):
	}
}

func awaitDone(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func blockCommand(t *testing.T, srv *fakeRESPServer, targetCmd string) (entered <-chan struct{}, release func()) {
	t.Helper()
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(releaseCh) }) }
	t.Cleanup(release)
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == targetCmd {
			enteredOnce.Do(func() { close(enteredCh) })
			<-releaseCh
		}
		return nil, false
	})
	return enteredCh, release
}

func TestTieredCache_SetManyVsFlush_FlushWins(t *testing.T) {
	ctx := context.Background()
	tc, valkeyCache, srv := newFencingTestCache(t)
	const key = "fence-setmany-flush"

	setEntered := make(chan struct{})
	releaseSet := make(chan struct{})
	var enteredOnce sync.Once
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdSet {
			enteredOnce.Do(func() { close(setEntered) })
			<-releaseSet
		}
		return nil, false
	})

	setDone := make(chan struct{})
	go func() {
		defer close(setDone)
		tc.SetMany(ctx, []string{key}, testCanonicalDim, [][]float32{makeTestVector(testCanonicalDim, 1)})
	}()
	awaitDone(t, setEntered, "SET entering fake server")

	flushDone := make(chan struct{})
	var flushErr error
	go func() {
		defer close(flushDone)
		_, flushErr = tc.Flush(ctx)
	}()
	assertChannelPending(t, flushDone, "Flush")

	close(releaseSet)
	awaitDone(t, setDone, "SetMany completion")
	awaitDone(t, flushDone, "Flush completion")

	require.NoError(t, flushErr)
	assert.Equal(t, 0, tc.LocalSize())
	_, exists := srv.GetRaw(valkeyCache.key(key, testCanonicalDim))
	assert.False(t, exists, "L2 key must be absent after Flush wins over SetMany")
}

func TestTieredCache_SetManyVsDelete_DeleteWins(t *testing.T) {
	ctx := context.Background()
	tc, valkeyCache, srv := newFencingTestCache(t)
	const key = "fence-setmany-delete"

	setEntered := make(chan struct{})
	releaseSet := make(chan struct{})
	var enteredOnce sync.Once
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdSet {
			enteredOnce.Do(func() { close(setEntered) })
			<-releaseSet
		}
		return nil, false
	})

	setDone := make(chan struct{})
	go func() {
		defer close(setDone)
		tc.SetMany(ctx, []string{key}, testCanonicalDim, [][]float32{makeTestVector(testCanonicalDim, 2)})
	}()
	awaitDone(t, setEntered, "SET entering fake server")

	deleteDone := make(chan struct{})
	var deleteErr error
	go func() {
		defer close(deleteDone)
		deleteErr = tc.Delete(ctx, key, testCanonicalDim)
	}()
	assertChannelPending(t, deleteDone, "Delete")

	close(releaseSet)
	awaitDone(t, setDone, "SetMany completion")
	awaitDone(t, deleteDone, "Delete completion")

	require.NoError(t, deleteErr)
	assert.Equal(t, 0, tc.LocalSize())
	_, exists := srv.GetRaw(valkeyCache.key(key, testCanonicalDim))
	assert.False(t, exists, "L2 key must be absent after Delete wins over SetMany")
}

func TestTieredCache_L2GetHitOverlappingFlushSkipsBackfill(t *testing.T) {
	ctx := context.Background()
	tc, valkeyCache, srv := newFencingTestCache(t)
	const key = "fence-get-flush"
	vec := makeTestVector(testCanonicalDim, 9)
	require.NoError(t, valkeyCache.Set(ctx, key, vec, testCanonicalDim))
	fullKey := valkeyCache.key(key, testCanonicalDim)
	blob, ok := srv.GetRaw(fullKey)
	require.True(t, ok)

	getEntered := make(chan struct{})
	releaseGet := make(chan struct{})
	var enteredOnce sync.Once
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdGet && len(cmd) > 1 && cmd[1] == fullKey {
			enteredOnce.Do(func() { close(getEntered) })
			<-releaseGet
			return encodeBulkBytes(blob), true
		}
		return nil, false
	})

	getDone := make(chan struct{})
	var (
		got []float32
		hit bool
	)
	go func() {
		defer close(getDone)
		got, hit = tc.GetIfPresent(ctx, key, testCanonicalDim)
	}()
	awaitDone(t, getEntered, "GET entering fake server")

	_, err := tc.Flush(ctx)
	require.NoError(t, err)

	close(releaseGet)
	awaitDone(t, getDone, "GetIfPresent completion")

	assert.True(t, hit, "caller must still receive L2 hit read before Flush")
	require.Len(t, got, testCanonicalDim)
	assert.Equal(t, float32(9), got[0])
	assert.Equal(t, 0, tc.LocalSize(), "stale L2 hit must not backfill L1 after Flush")
	_, exists := srv.GetRaw(fullKey)
	assert.False(t, exists, "L2 key must remain absent after Flush")
}

func encodeMGetReply(keys []string, blobs map[string][]byte) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "*%d\r\n", len(keys))
	for _, key := range keys {
		if blob, ok := blobs[key]; ok {
			buf.Write(encodeBulkBytes(blob))
		} else {
			buf.WriteString("$-1\r\n")
		}
	}
	return buf.Bytes()
}

func TestTieredCache_L2MGetHitOverlappingFlushSkipsBackfill(t *testing.T) {
	ctx := context.Background()
	tc, valkeyCache, srv := newFencingTestCache(t)
	keys := []string{"fence-mget-flush-0", "fence-mget-flush-1"}
	bases := []float32{11, 22}
	blobs := make(map[string][]byte, len(keys))
	fullKeys := make([]string, len(keys))

	for i, key := range keys {
		require.NoError(t, valkeyCache.Set(ctx, key, makeTestVector(testCanonicalDim, bases[i]), testCanonicalDim))
		fullKey := valkeyCache.key(key, testCanonicalDim)
		blob, ok := srv.GetRaw(fullKey)
		require.True(t, ok)
		fullKeys[i] = fullKey
		blobs[fullKey] = blob
	}

	mgetEntered := make(chan struct{})
	releaseMGet := make(chan struct{})
	var enteredOnce sync.Once
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdMGet {
			enteredOnce.Do(func() { close(mgetEntered) })
			<-releaseMGet
			return encodeMGetReply(cmd[1:], blobs), true
		}
		return nil, false
	})

	getDone := make(chan struct{})
	var hits map[int][]float32
	go func() {
		defer close(getDone)
		hits = tc.GetManyIfPresent(ctx, keys, testCanonicalDim)
	}()
	awaitDone(t, mgetEntered, "MGET entering fake server")

	_, err := tc.Flush(ctx)
	require.NoError(t, err)

	close(releaseMGet)
	awaitDone(t, getDone, "GetManyIfPresent completion")

	require.Len(t, hits, 2, "caller must still receive both L2 hits read before Flush")
	for i, base := range bases {
		require.Len(t, hits[i], testCanonicalDim)
		assert.Equal(t, base, hits[i][0])
	}
	assert.Equal(t, 0, tc.LocalSize(), "stale L2 MGET hits must not backfill L1 after Flush")
	for _, fullKey := range fullKeys {
		_, exists := srv.GetRaw(fullKey)
		assert.False(t, exists, "L2 key %q must remain absent after Flush", fullKey)
	}
}

func TestTieredCache_GetOrLoadOverlappingFlushSkipsRepopulation(t *testing.T) {
	ctx := context.Background()
	tc, valkeyCache, srv := newFencingTestCache(t)
	const key = "fence-load-flush"
	fullKey := valkeyCache.key(key, testCanonicalDim)

	loaderEntered := make(chan struct{})
	releaseLoader := make(chan struct{})
	loader := func(context.Context) ([]float32, error) {
		close(loaderEntered)
		<-releaseLoader
		return makeTestVector(testCanonicalDim, 13), nil
	}

	loadDone := make(chan struct{})
	var (
		got     []float32
		loadErr error
	)
	go func() {
		defer close(loadDone)
		got, loadErr = tc.GetOrLoad(ctx, key, testCanonicalDim, loader)
	}()
	awaitDone(t, loaderEntered, "loader entry")

	_, err := tc.Flush(ctx)
	require.NoError(t, err)

	close(releaseLoader)
	awaitDone(t, loadDone, "GetOrLoad completion")

	require.NoError(t, loadErr)
	require.Len(t, got, testCanonicalDim)
	assert.Equal(t, float32(13), got[0])
	assert.Equal(t, 0, tc.LocalSize(), "loader completing after Flush must not repopulate L1")
	_, exists := srv.GetRaw(fullKey)
	assert.False(t, exists, "loader completing after Flush must not repopulate L2")
}

func TestTieredCache_ConcurrentSetManyAndInvalidationsEndClean(t *testing.T) {
	ctx := context.Background()
	tc, valkeyCache, srv := newFencingTestCache(t)
	keys := []string{"race-0", "race-1", "race-2", "race-3"}
	vec := makeTestVector(testCanonicalDim, 5)

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				k := keys[(id+i)%len(keys)]
				tc.SetMany(ctx, []string{k}, testCanonicalDim, [][]float32{vec})
			}
		}(w)
	}
	for inv := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 15 {
				if (id+i)%2 == 0 {
					_, _ = tc.Flush(ctx)
				} else {
					_ = tc.Delete(ctx, keys[i%len(keys)], testCanonicalDim)
				}
			}
		}(inv)
	}
	wg.Wait()

	_, err := tc.Flush(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, tc.LocalSize())
	for _, k := range keys {
		_, exists := srv.GetRaw(valkeyCache.key(k, testCanonicalDim))
		assert.False(t, exists, "L2 key %q must be absent after final Flush", k)
	}
}

func TestTieredCache_CooldownObserverAndLogging(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	local := NewLocalCache(100, time.Minute)
	t.Cleanup(func() { assert.NoError(t, local.Close()) })
	valkeyCache, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions("test:", 2))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, valkeyCache.Close()) })

	var logs syncLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	tc := NewTieredCacheWithLogger(local, valkeyCache, time.Minute, logger)

	clock := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	tc.now = func() time.Time { return clock }

	var (
		mu     sync.Mutex
		scopes []string
	)
	recordScope := func(scope string) {
		mu.Lock()
		scopes = append(scopes, scope)
		mu.Unlock()
	}
	tc.SetL2CooldownObserver(recordScope)

	readActive, writeActive := tc.L2CooldownState()
	assert.False(t, readActive)
	assert.False(t, writeActive)

	var failReads atomic.Bool
	failReads.Store(true)
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if failReads.Load() && (cmd[0] == respCmdGet || cmd[0] == respCmdMGet) {
			return []byte("-ERR read boom\r\n"), true
		}
		if cmd[0] == respCmdSet {
			return []byte("-ERR write boom\r\n"), true
		}
		return nil, false
	})

	// First read error arms read then write once each.
	_ = tc.GetManyIfPresent(ctx, []string{"miss-1"}, testCanonicalDim)
	assert.Equal(t, []string{"read", "write"}, scopes)
	readActive, writeActive = tc.L2CooldownState()
	assert.True(t, readActive)
	assert.True(t, writeActive)

	logText := logs.String()
	assert.Equal(t, 2, strings.Count(logText, "cache_l2_cooldown_armed"))
	assert.Contains(t, logText, "scope=read")
	assert.Contains(t, logText, "scope=write")

	// Repeated error while active extends deadline without re-notifying.
	clock = clock.Add(time.Second)
	tc.noteL2ReadError(ctx, assert.AnError)
	assert.Equal(t, []string{"read", "write"}, scopes)

	// Expire both cooldowns; subsequent read error re-notifies both scopes.
	clock = clock.Add(defaultL2Cooldown + time.Millisecond)
	readActive, writeActive = tc.L2CooldownState()
	assert.False(t, readActive)
	assert.False(t, writeActive)
	_ = tc.GetManyIfPresent(ctx, []string{"miss-2"}, testCanonicalDim)
	assert.Equal(t, []string{"read", "write", "read", "write"}, scopes)

	// Expire again and trigger write-only error: notifies write only, state false/true.
	clock = clock.Add(defaultL2Cooldown + time.Millisecond)
	failReads.Store(false)
	mu.Lock()
	scopes = nil
	mu.Unlock()
	tc.Set(ctx, "write-only", testCanonicalDim, makeTestVector(testCanonicalDim, 3))
	assert.Equal(t, []string{"write"}, scopes)
	readActive, writeActive = tc.L2CooldownState()
	assert.False(t, readActive)
	assert.True(t, writeActive)
}

func TestTieredCache_GetIfPresentBlockedUntilFlushUnlinkCompletes(t *testing.T) {
	ctx := context.Background()
	tc, valkeyCache, srv := newFencingTestCache(t)
	const key = "fence-unlink-get"
	require.NoError(t, valkeyCache.Set(ctx, key, makeTestVector(testCanonicalDim, 7), testCanonicalDim))
	fullKey := valkeyCache.key(key, testCanonicalDim)

	unlinkEntered, releaseUnlink := blockCommand(t, srv, respCmdUnlink)

	flushDone := make(chan struct{})
	var flushErr error
	go func() {
		defer close(flushDone)
		_, flushErr = tc.Flush(ctx)
	}()
	awaitDone(t, unlinkEntered, "UNLINK entering fake server")

	getDone := make(chan struct{})
	var hit bool
	go func() {
		defer close(getDone)
		_, hit = tc.GetIfPresent(ctx, key, testCanonicalDim)
	}()
	assertChannelPending(t, getDone, "GetIfPresent")

	releaseUnlink()
	awaitDone(t, flushDone, "Flush completion")
	awaitDone(t, getDone, "GetIfPresent completion")

	require.NoError(t, flushErr)
	assert.False(t, hit, "GetIfPresent must wait for Flush and observe the flushed key as absent")
	assert.Equal(t, 0, tc.LocalSize())
	_, exists := srv.GetRaw(fullKey)
	assert.False(t, exists, "L2 key must remain absent after Flush")
}

func TestTieredCache_GetOrLoadBlockedUntilFlushUnlinkCompletes(t *testing.T) {
	ctx := context.Background()
	tc, valkeyCache, srv := newFencingTestCache(t)
	const key = "fence-unlink-load"
	require.NoError(t, valkeyCache.Set(ctx, key, makeTestVector(testCanonicalDim, 7), testCanonicalDim))

	unlinkEntered, releaseUnlink := blockCommand(t, srv, respCmdUnlink)

	flushDone := make(chan struct{})
	var flushErr error
	go func() {
		defer close(flushDone)
		_, flushErr = tc.Flush(ctx)
	}()
	awaitDone(t, unlinkEntered, "UNLINK entering fake server")

	var loads atomic.Int32
	loadDone := make(chan struct{})
	var (
		got     []float32
		loadErr error
	)
	go func() {
		defer close(loadDone)
		got, loadErr = tc.GetOrLoad(ctx, key, testCanonicalDim, func(context.Context) ([]float32, error) {
			loads.Add(1)
			return makeTestVector(testCanonicalDim, 42), nil
		})
	}()
	assertChannelPending(t, loadDone, "GetOrLoad")

	releaseUnlink()
	awaitDone(t, flushDone, "Flush completion")
	awaitDone(t, loadDone, "GetOrLoad completion")

	require.NoError(t, flushErr)
	require.NoError(t, loadErr)
	assert.Equal(t, int32(1), loads.Load(), "loader must run once after Flush instead of returning stale L2 data")
	require.Len(t, got, testCanonicalDim)
	assert.Equal(t, float32(42), got[0])
	assert.Equal(t, 1, tc.LocalSize())
}

func TestTieredCache_GetManyIfPresentBlockedUntilFlushUnlinkCompletes(t *testing.T) {
	ctx := context.Background()
	tc, valkeyCache, srv := newFencingTestCache(t)
	keys := []string{"fence-unlink-mget-0", "fence-unlink-mget-1"}
	fullKeys := make([]string, len(keys))
	for i, key := range keys {
		require.NoError(t, valkeyCache.Set(ctx, key, makeTestVector(testCanonicalDim, float32(i+1)), testCanonicalDim))
		fullKeys[i] = valkeyCache.key(key, testCanonicalDim)
	}

	unlinkEntered, releaseUnlink := blockCommand(t, srv, respCmdUnlink)

	flushDone := make(chan struct{})
	var flushErr error
	go func() {
		defer close(flushDone)
		_, flushErr = tc.Flush(ctx)
	}()
	awaitDone(t, unlinkEntered, "UNLINK entering fake server")

	getDone := make(chan struct{})
	var hits map[int][]float32
	go func() {
		defer close(getDone)
		hits = tc.GetManyIfPresent(ctx, keys, testCanonicalDim)
	}()
	assertChannelPending(t, getDone, "GetManyIfPresent")

	releaseUnlink()
	awaitDone(t, flushDone, "Flush completion")
	awaitDone(t, getDone, "GetManyIfPresent completion")

	require.NoError(t, flushErr)
	assert.Empty(t, hits, "GetManyIfPresent must wait for Flush and return no stale L2 hits")
	assert.Equal(t, 0, tc.LocalSize(), "no stale entries may be backfilled into L1 after Flush")
	for _, fullKey := range fullKeys {
		_, exists := srv.GetRaw(fullKey)
		assert.False(t, exists, "L2 key %q must remain absent after Flush", fullKey)
	}
}

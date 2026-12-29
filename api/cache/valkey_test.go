package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testValkeyPrefix = "embed:cache:"

func clearValkeyCacheEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"VALKEY_CACHE_TTL",
		"VALKEY_CACHE_NO_EXPIRE",
		"VALKEY_CACHE_KEY_FASTPATH",
		"REDIS_CACHE_TTL",
		"REDIS_CACHE_NO_EXPIRE",
		"REDIS_CACHE_KEY_FASTPATH",
		"EMBEDDING_CACHE_VERSION",
		"EMBEDDING_MODEL_ID",
		"EMBEDDING_MODEL_REVISION",
		"EMBEDDING_TOKENIZER_VERSION",
		"EMBEDDING_CHUNKING_VERSION",
	} {
		t.Setenv(key, "")
	}
}

func closeValkeyCache(t *testing.T, c *ValkeyCache) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Fatalf("close cache: %v", err)
	}
}

func TestHashText(t *testing.T) {
	c := &ValkeyCache{prefix: "test:", namespace: "v2"}

	hash1 := c.HashText("hello")
	hash2 := c.HashText("hello")
	hash3 := c.HashText("world")

	if hash1 != hash2 {
		t.Errorf("same text should produce same hash")
	}
	if hash1 == hash3 {
		t.Errorf("different text should produce different hash")
	}
	if len(hash1) != 64 { // SHA256 hex length
		t.Errorf("expected 64 char hash, got %d", len(hash1))
	}
}

func TestHashTextMatchesSHA256(t *testing.T) {
	c := &ValkeyCache{}
	for _, text := range []string{"", "hello", "unicode: 世界", strings.Repeat("x", 1024)} {
		sum := sha256.Sum256([]byte(text))
		if got, want := c.HashText(text), hex.EncodeToString(sum[:]); got != want {
			t.Errorf("HashText(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestHashText_Deterministic(t *testing.T) {
	c := &ValkeyCache{prefix: testValkeyPrefix, namespace: "v2"}
	text := "test text for hashing"

	hash1 := c.HashText(text)
	hash2 := c.HashText(text)

	if hash1 != hash2 {
		t.Errorf("hash not deterministic: %s != %s", hash1, hash2)
	}
}

func TestValkeyCacheNamespacePatternIsScoped(t *testing.T) {
	c := &ValkeyCache{prefix: testValkeyPrefix, namespace: "v2:mabc"}
	if got, want := c.namespacePattern(), testValkeyPrefix+"v2:mabc:*"; got != want {
		t.Fatalf("namespacePattern = %q, want %q", got, want)
	}
}

func TestValkeyCacheDeleteUsesDimensionedKey(t *testing.T) {
	c := &ValkeyCache{prefix: testValkeyPrefix, namespace: "v2"}
	key := c.key("hello", 512)
	if !strings.HasPrefix(key, testValkeyPrefix+"v2:") || !strings.HasSuffix(key, ":d512") {
		t.Fatalf("key = %q, want namespace and dimension scoped key", key)
	}
}

func TestValkeyCacheDefaultOptionsPreserveLegacyKey(t *testing.T) {
	opts := DefaultValkeyCacheOptions("embed:cache:", 50)
	c, err := NewValkeyCacheWithOptions("127.0.0.1:0", opts)
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, c)

	key := c.key("hello", 1024)
	wantPrefix := "embed:cache:v2:"
	if !strings.HasPrefix(key, wantPrefix) {
		t.Fatalf("key %q should preserve prefix %q", key, wantPrefix)
	}
	if !strings.HasSuffix(key, ":d1024") {
		t.Fatalf("key %q should include dimension suffix", key)
	}
	if c.expiration() != 24*time.Hour {
		t.Fatalf("expiration=%s, want 24h", c.expiration())
	}
}

func TestValkeyCacheNamespaceIncludesConfiguredFields(t *testing.T) {
	opts := DefaultValkeyCacheOptions("embed:cache:", 50)
	opts.Namespace.ModelID = "deepvk/USER-bge-m3"
	opts.Namespace.ModelRevision = "rev-1"
	opts.Namespace.TokenizerVersion = "tok-1"
	opts.Namespace.ChunkingVersion = "chunk-1"

	c, err := NewValkeyCacheWithOptions("127.0.0.1:0", opts)
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, c)

	key := c.key("hello", 1024)
	if !strings.HasPrefix(key, "embed:cache:v2:m") {
		t.Fatalf("key %q should include model namespace hash", key)
	}
	for _, raw := range []string{"deepvk/USER-bge-m3", "rev-1", "tok-1", "chunk-1"} {
		if strings.Contains(key, raw) {
			t.Fatalf("key %q should not contain raw namespace value %q", key, raw)
		}
	}
	if key == (&ValkeyCache{prefix: "embed:cache:", namespace: "v2"}).key("hello", 1024) {
		t.Fatalf("configured namespace should change key")
	}
}

func TestValkeyCacheOptionsFromEnvDefaults(t *testing.T) {
	clearValkeyCacheEnv(t)

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if opts.TTL != 24*time.Hour {
		t.Fatalf("TTL=%s, want 24h", opts.TTL)
	}
	if opts.NoExpire {
		t.Fatalf("NoExpire should default false")
	}
	if opts.Namespace.CacheVersion != "v2" {
		t.Fatalf("CacheVersion=%q, want v2", opts.Namespace.CacheVersion)
	}
	if opts.Namespace.ModelID != "" {
		t.Fatalf("ModelID=%q, want empty", opts.Namespace.ModelID)
	}
	if got := opts.Namespace.String(); got != "v2" {
		t.Fatalf("Namespace.String()=%q, want v2", got)
	}
}

func TestValkeyCacheOptionsFromEnvTTL(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("VALKEY_CACHE_TTL", "168h")

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if opts.TTL != 168*time.Hour {
		t.Fatalf("TTL=%s, want 168h", opts.TTL)
	}
}

func TestValkeyCacheOptionsFromEnvNoExpire(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("VALKEY_CACHE_NO_EXPIRE", "true")

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if !opts.NoExpire {
		t.Fatalf("NoExpire should be true")
	}
	c, err := NewValkeyCacheWithOptions("127.0.0.1:0", opts)
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, c)
	if c.expiration() != 0 {
		t.Fatalf("expiration=%s, want no expiration", c.expiration())
	}
}

func TestValkeyCacheOptionsFromEnvLegacyRedisFallbackAndPrecedence(t *testing.T) {
	t.Run("legacy_redis_fallback", func(t *testing.T) {
		clearValkeyCacheEnv(t)
		t.Setenv("REDIS_CACHE_TTL", "48h")
		t.Setenv("REDIS_CACHE_KEY_FASTPATH", "false")

		opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
		if err != nil {
			t.Fatalf("options: %v", err)
		}
		if opts.TTL != 48*time.Hour {
			t.Fatalf("TTL=%s, want 48h from legacy REDIS_CACHE_TTL", opts.TTL)
		}
		if opts.KeyFastPath {
			t.Fatal("KeyFastPath should be false from legacy REDIS_CACHE_KEY_FASTPATH")
		}
	})

	t.Run("valkey_overrides_legacy_redis", func(t *testing.T) {
		clearValkeyCacheEnv(t)
		t.Setenv("REDIS_CACHE_NO_EXPIRE", "true")
		t.Setenv("VALKEY_CACHE_NO_EXPIRE", "false")
		t.Setenv("REDIS_CACHE_TTL", "48h")
		t.Setenv("VALKEY_CACHE_TTL", "12h")
		t.Setenv("REDIS_CACHE_KEY_FASTPATH", "false")
		t.Setenv("VALKEY_CACHE_KEY_FASTPATH", "true")

		opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
		if err != nil {
			t.Fatalf("options: %v", err)
		}
		if opts.NoExpire {
			t.Fatal("VALKEY_CACHE_NO_EXPIRE=false should override legacy REDIS_CACHE_NO_EXPIRE=true")
		}
		if opts.TTL != 12*time.Hour {
			t.Fatalf("TTL=%s, want 12h from VALKEY_CACHE_TTL", opts.TTL)
		}
		if !opts.KeyFastPath {
			t.Fatal("VALKEY_CACHE_KEY_FASTPATH=true should override legacy REDIS_CACHE_KEY_FASTPATH=false")
		}
	})
}

func TestValkeyCacheOptionsFromEnvRejectsTTLWithNoExpire(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("VALKEY_CACHE_NO_EXPIRE", "true")
	t.Setenv("VALKEY_CACHE_TTL", "168h")

	_, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err == nil {
		t.Fatal("expected conflict error")
	}
	if !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValkeyCacheOptionsFromEnvRejectsInvalidTTL(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("VALKEY_CACHE_TTL", "not-a-duration")

	_, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err == nil {
		t.Fatal("expected invalid TTL error")
	}
}

func TestValkeyCacheKeyFastPathDefaultsOn(t *testing.T) {
	clearValkeyCacheEnv(t)

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if !opts.KeyFastPath {
		t.Fatal("KeyFastPath should default true")
	}
}

func TestValkeyCacheOptionsFromEnvKeyFastPathOff(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("VALKEY_CACHE_KEY_FASTPATH", "false")

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if opts.KeyFastPath {
		t.Fatal("KeyFastPath should be false when VALKEY_CACHE_KEY_FASTPATH=false")
	}
}

func TestValkeyCacheOptionsFromEnvKeyFastPathInvalid(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("VALKEY_CACHE_KEY_FASTPATH", "not-a-bool")

	_, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err == nil {
		t.Fatal("expected invalid key fastpath error")
	}
}

func TestValkeyCacheOptionsFromEnvBooleanTokenParity(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("VALKEY_CACHE_NO_EXPIRE", " yes ")
	t.Setenv("VALKEY_CACHE_KEY_FASTPATH", " on ")

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if !opts.NoExpire || !opts.KeyFastPath {
		t.Fatalf("NoExpire=%v KeyFastPath=%v, want both true", opts.NoExpire, opts.KeyFastPath)
	}
}

func TestValkeyCacheKeyFastPathMatchesGeneric(t *testing.T) {
	// The fast path must produce byte-identical keys to the generic
	// strconv.Itoa branch: toggling the flag must never invalidate
	// or split the cache population.
	texts := []string{"hello", "", "long text with spaces and punctuation — тест"}
	dims := []int{1024, 512, 256, 0, -1}
	for _, prefix := range []string{testValkeyPrefix, "other:"} {
		for _, namespace := range []string{"v2", "v2:mabc123def"} {
			fast := &ValkeyCache{prefix: prefix, namespace: namespace, keyFastPath: true}
			generic := &ValkeyCache{prefix: prefix, namespace: namespace, keyFastPath: false}
			for _, text := range texts {
				for _, dim := range dims {
					if got, want := fast.key(text, dim), generic.key(text, dim); got != want {
						t.Fatalf("key mismatch for text=%q dim=%d: fast=%q generic=%q", text, dim, got, want)
					}
				}
			}
		}
	}
}

func TestValkeyCacheOptionsFromEnvNamespace(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("EMBEDDING_CACHE_VERSION", "v3")
	t.Setenv("EMBEDDING_MODEL_ID", "deepvk/USER-bge-m3")
	t.Setenv("EMBEDDING_MODEL_REVISION", "main")
	t.Setenv("EMBEDDING_TOKENIZER_VERSION", "tokenizer-sha")
	t.Setenv("EMBEDDING_CHUNKING_VERSION", "chunk-v1")

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if opts.Namespace.CacheVersion != "v3" {
		t.Fatalf("CacheVersion=%q, want v3", opts.Namespace.CacheVersion)
	}
	if opts.Namespace.ModelID == "" || opts.Namespace.TokenizerVersion == "" || opts.Namespace.ChunkingVersion == "" {
		t.Fatalf("namespace fields not populated: %+v", opts.Namespace)
	}
}

func TestValkeyCacheOptionsFromEnvModelIDFallbackPopulatesNamespace(t *testing.T) {
	clearValkeyCacheEnv(t)

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "deepvk/USER-bge-m3")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if opts.Namespace.ModelID != "deepvk/USER-bge-m3" {
		t.Fatalf("ModelID=%q, want %q", opts.Namespace.ModelID, "deepvk/USER-bge-m3")
	}
	ns := opts.Namespace.String()
	if !strings.HasPrefix(ns, "v2:m") {
		t.Fatalf("Namespace.String()=%q, want prefix v2:m", ns)
	}
	if strings.Contains(ns, "deepvk/USER-bge-m3") {
		t.Fatalf("Namespace.String()=%q should hash model ID instead of embedding raw value", ns)
	}
	c, err := NewValkeyCacheWithOptions("127.0.0.1:0", opts)
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, c)
	key := c.key("hello", 1024)
	if !strings.HasPrefix(key, "embed:cache:v2:m") {
		t.Fatalf("key=%q, want prefix embed:cache:v2:m", key)
	}
	if key == (&ValkeyCache{prefix: "embed:cache:", namespace: "v2", keyFastPath: true}).key("hello", 1024) {
		t.Fatalf("fallback model ID should isolate key from legacy v2 namespace")
	}
}

func TestValkeyCacheOptionsFromEnvModelIDFallbackTrimsWhitespace(t *testing.T) {
	clearValkeyCacheEnv(t)

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "  deepvk/USER-bge-m3  ")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if opts.Namespace.ModelID != "deepvk/USER-bge-m3" {
		t.Fatalf("ModelID=%q, want trimmed %q", opts.Namespace.ModelID, "deepvk/USER-bge-m3")
	}
	wantNS := (&ValkeyCacheNamespace{CacheVersion: "v2", ModelID: "deepvk/USER-bge-m3"}).String()
	if got := opts.Namespace.String(); got != wantNS {
		t.Fatalf("Namespace.String()=%q, want %q", got, wantNS)
	}
}

func TestValkeyCacheOptionsFromEnvModelIDExplicitEnvWins(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("EMBEDDING_MODEL_ID", "custom/override-model")

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "deepvk/USER-bge-m3")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if opts.Namespace.ModelID != "custom/override-model" {
		t.Fatalf("ModelID=%q, want %q", opts.Namespace.ModelID, "custom/override-model")
	}
	wantNS := (&ValkeyCacheNamespace{CacheVersion: "v2", ModelID: "custom/override-model"}).String()
	if got := opts.Namespace.String(); got != wantNS {
		t.Fatalf("Namespace.String()=%q, want %q", got, wantNS)
	}
}

func TestValkeyCacheOptionsFromEnvModelIDWhitespaceEnvFallsBack(t *testing.T) {
	clearValkeyCacheEnv(t)
	t.Setenv("EMBEDDING_MODEL_ID", "   ")

	opts, err := ValkeyCacheOptionsFromEnv("embed:cache:", 50, "  fallback-model  ")
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	if opts.Namespace.ModelID != "fallback-model" {
		t.Fatalf("ModelID=%q, want %q", opts.Namespace.ModelID, "fallback-model")
	}
}

func seedCanonicalValkeyTexts(t *testing.T, srv *fakeRESPServer, vc *ValkeyCache, total int) []string {
	t.Helper()
	texts := make([]string, total)
	for i := 0; i < total; i++ {
		texts[i] = fmt.Sprintf("chunk-text-%03d", i)
		blob, err := marshalEmbedding(makeTestVector(testCanonicalDim, float32(i)), testCanonicalDim)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		srv.SetRaw(vc.key(texts[i], testCanonicalDim), blob)
	}
	srv.ResetCommands()
	return texts
}

func assertMGetChunks(t *testing.T, cmds [][]string, wantChunkLens []int) {
	t.Helper()
	if len(cmds) != len(wantChunkLens) {
		t.Fatalf("MGET commands = %d, want %d", len(cmds), len(wantChunkLens))
	}
	for i, wantLen := range wantChunkLens {
		if cmds[i][0] != respCmdMGet {
			t.Fatalf("cmd[%d] = %q, want %s", i, cmds[i][0], respCmdMGet)
		}
		if gotLen := len(cmds[i]) - 1; gotLen != wantLen {
			t.Fatalf("MGET chunk %d keys = %d, want %d", i, gotLen, wantLen)
		}
		for _, k := range cmds[i][1:] {
			if !strings.HasSuffix(k, ":d1024") {
				t.Fatalf("MGET key %q should use canonical :d1024 suffix", k)
			}
		}
	}
}

func TestValkeyCache_GetMany_ChunksAt128AndFailsFastWithPartialHits(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	vc, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions(testValkeyPrefix, 2))
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, vc)

	const total = 300
	texts := seedCanonicalValkeyTexts(t, srv, vc, total)

	hits, err := vc.GetMany(ctx, texts, 512)
	if err != nil {
		t.Fatalf("GetMany full hit error: %v", err)
	}
	if len(hits) != total {
		t.Fatalf("hits = %d, want %d", len(hits), total)
	}
	assertMGetChunks(t, srv.Commands(), []int{128, 128, 44})

	// Fail chunk 2 and ensure chunk 3 is skipped while chunk 1's 128 hits survive.
	srv.ResetCommands()
	var mgetCount atomic.Int32
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if cmd[0] == respCmdMGet && mgetCount.Add(1) == 2 {
			return []byte("-ERR simulated chunk2 error\r\n"), true
		}
		return nil, false
	})

	partialHits, err := vc.GetMany(ctx, texts, testCanonicalDim)
	if err == nil {
		t.Fatal("expected error when chunk 2 fails")
	}
	if len(partialHits) != 128 {
		t.Fatalf("partialHits = %d, want 128 from chunk 1", len(partialHits))
	}
	if gotCmds := len(srv.Commands()); gotCmds != 2 {
		t.Fatalf("MGET commands after chunk 2 error = %d, want 2 (fail-fast)", gotCmds)
	}
}

func TestValkeyCache_Delete_EvictsBoth1024AndLegacy512Keys(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	vc, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions(testValkeyPrefix, 2))
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, vc)

	k1024 := vc.key("legacy-delete-target", 1024)
	k512 := vc.key("legacy-delete-target", 512)
	srv.SetRaw(k1024, []byte("v1024"))
	srv.SetRaw(k512, []byte("v512"))
	srv.ResetCommands()

	if err := vc.Delete(ctx, "legacy-delete-target", 512); err != nil {
		t.Fatalf("Delete error: %v", err)
	}

	cmds := srv.Commands()
	if len(cmds) != 1 || cmds[0][0] != respCmdDel {
		t.Fatalf("commands = %v, want single DEL", cmds)
	}
	if len(cmds[0])-1 != 2 {
		t.Fatalf("DEL arg count = %d, want 2 (%v)", len(cmds[0])-1, cmds[0])
	}
	if _, ok := srv.GetRaw(k1024); ok {
		t.Fatal(":d1024 key was not deleted")
	}
	if _, ok := srv.GetRaw(k512); ok {
		t.Fatal("legacy :d512 key was not deleted")
	}
}

func TestValkeyCache_SetMany_PipelinesCanonical1024Entries(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	vc, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions(testValkeyPrefix, 1))
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, vc)

	const count = 32
	texts := make([]string, count+1)
	embs := make([][]float32, count+1)
	for i := 0; i < count; i++ {
		texts[i] = fmt.Sprintf("setmany-%02d", i)
		embs[i] = makeTestVector(testCanonicalDim, float32(i+1))
	}
	// Non-1024 entry must be skipped without breaking the pipeline.
	texts[count] = "non-canonical"
	embs[count] = makeTestVector(512, 99)

	srv.ResetCommands()
	srv.RequirePipelinedSets(count)
	if err := vc.SetMany(ctx, texts, embs); err != nil {
		t.Fatalf("SetMany error: %v", err)
	}
	cmds := srv.Commands()
	if len(cmds) != count {
		t.Fatalf("SET commands = %d, want %d", len(cmds), count)
	}
	for _, cmd := range cmds {
		if cmd[0] != respCmdSet {
			t.Fatalf("unexpected command %q, want %s", cmd[0], respCmdSet)
		}
		if !strings.HasSuffix(cmd[1], ":d1024") {
			t.Fatalf("key %q should end with :d1024", cmd[1])
		}
	}

	srv.RequirePipelinedSets(0)
	hits, err := vc.GetMany(ctx, texts, 1024)
	if err != nil {
		t.Fatalf("GetMany error: %v", err)
	}
	if len(hits) != count {
		t.Fatalf("hits = %d, want %d", len(hits), count)
	}
	if _, ok := hits[count]; ok {
		t.Fatal("non-canonical 512d vector should not have been stored by SetMany")
	}
}

func TestValkeyCache_RejectsNonCanonicalAndTruncatedPayloads(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	vc, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions(testValkeyPrefix, 2))
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, vc)

	validKey := "valid-1024"
	short512Key := "legacy-512-under-d1024"
	truncatedKey := "truncated-payload"

	validBlob, err := marshalEmbedding(makeTestVector(testCanonicalDim, 7), testCanonicalDim)
	if err != nil {
		t.Fatalf("marshal valid: %v", err)
	}
	legacy512Blob, err := marshalEmbedding(makeTestVector(512, 3), 512)
	if err != nil {
		t.Fatalf("marshal 512: %v", err)
	}
	srv.SetRaw(vc.key(validKey, 1024), validBlob)
	srv.SetRaw(vc.key(short512Key, 1024), legacy512Blob)
	srv.SetRaw(vc.key(truncatedKey, 1024), []byte{0x00, 0x04, 0x01})

	if _, found, err := vc.Get(ctx, short512Key, 1024); err != nil || found {
		t.Fatalf("Get(512-d blob under :d1024) = (found=%v, err=%v), want (false, nil)", found, err)
	}
	if _, found, err := vc.Get(ctx, truncatedKey, 1024); err != nil || found {
		t.Fatalf("Get(truncated blob) = (found=%v, err=%v), want (false, nil)", found, err)
	}

	hits, err := vc.GetMany(ctx, []string{validKey, short512Key, truncatedKey}, 1024)
	if err != nil {
		t.Fatalf("GetMany error: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("GetMany hits = %d, want 1 (only valid canonical 1024-d entry)", len(hits))
	}
	if got := hits[0]; len(got) != testCanonicalDim || got[0] != 7 {
		t.Fatalf("hits[0] len=%d first=%v, want len=1024 first=7", len(got), got[0])
	}
}

func TestValkeyCache_GetMany_StopsOnCanceledContext(t *testing.T) {
	srv := newFakeRESPServer(t)
	vc, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions(testValkeyPrefix, 2))
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, vc)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	srv.ResetCommands()

	hits, err := vc.GetMany(ctx, []string{"a", "b"}, 1024)
	if err == nil {
		t.Fatal("expected context canceled error")
	}
	if len(hits) != 0 {
		t.Fatalf("hits = %d, want 0", len(hits))
	}
	if got := len(srv.Commands()); got != 0 {
		t.Fatalf("commands sent on canceled context = %d, want 0", got)
	}
}

func TestValkeyCache_FlushNamespace_UsesUnlink(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	vc, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions(testValkeyPrefix, 2))
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, vc)

	ownedKeys := []string{
		vc.key("alpha", 1024),
		vc.key("beta", 1024),
		vc.key("gamma", 512),
	}
	for _, k := range ownedKeys {
		srv.SetRaw(k, []byte("val"))
	}
	unrelatedKey := "other:ns:keep"
	srv.SetRaw(unrelatedKey, []byte("keep"))
	srv.ResetCommands()

	deleted, err := vc.FlushNamespace(ctx)
	if err != nil {
		t.Fatalf("FlushNamespace error: %v", err)
	}
	if deleted != int64(len(ownedKeys)) {
		t.Fatalf("deleted = %d, want %d", deleted, len(ownedKeys))
	}

	var sawScan, sawUnlink bool
	for _, cmd := range srv.Commands() {
		switch cmd[0] {
		case respCmdScan:
			sawScan = true
		case respCmdUnlink:
			sawUnlink = true
		case respCmdDel:
			t.Fatalf("FlushNamespace issued blocking DEL instead of UNLINK: %v", cmd)
		}
	}
	if !sawScan || !sawUnlink {
		t.Fatalf("expected SCAN and UNLINK commands, got %v", srv.Commands())
	}
	for _, k := range ownedKeys {
		if _, ok := srv.GetRaw(k); ok {
			t.Fatalf("namespace key %q was not unlinked", k)
		}
	}
	if _, ok := srv.GetRaw(unrelatedKey); !ok {
		t.Fatalf("unrelated key %q must not be deleted", unrelatedKey)
	}
}

func TestValkeyCache_Size_CountsNamespaceAndSurfacesScanError(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRESPServer(t)
	vc, err := NewValkeyCacheWithOptions(srv.Addr(), DefaultValkeyCacheOptions(testValkeyPrefix, 2))
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer closeValkeyCache(t, vc)

	srv.SetRaw(vc.key("alpha", 1024), []byte("v1"))
	srv.SetRaw(vc.key("beta", 1024), []byte("v2"))
	srv.SetRaw("other:ns:ignored", []byte("keep"))

	// Multi-page SCAN happy path: page 1 returns cursor "1" with one key,
	// page 2 returns cursor "0" with the second key.
	alphaKey := vc.key("alpha", 1024)
	betaKey := vc.key("beta", 1024)
	scanPage := 0
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if len(cmd) == 0 || cmd[0] != respCmdScan {
			return nil, false
		}
		scanPage++
		if scanPage == 1 {
			return encodeRespScanPage("1", []string{alphaKey}), true
		}
		return encodeRespScanPage("0", []string{betaKey}), true
	})

	got, err := vc.Size(ctx)
	if err != nil {
		t.Fatalf("Size multi-page error: %v", err)
	}
	if got != 2 {
		t.Fatalf("Size multi-page = %d, want 2", got)
	}

	// Mid-scan error path: page 1 yields cursor "1" with one key, page 2 fails;
	// Size must return (0, err) instead of leaking the partial count 1.
	errPage := 0
	srv.SetHandler(func(cmd []string) ([]byte, bool) {
		if len(cmd) == 0 || cmd[0] != respCmdScan {
			return nil, false
		}
		errPage++
		if errPage == 1 {
			return encodeRespScanPage("1", []string{alphaKey}), true
		}
		return []byte("-ERR scan failed\r\n"), true
	})
	if count, err := vc.Size(ctx); err == nil || count != 0 {
		t.Fatalf("Size on mid-scan error = (%d, %v), want (0, non-nil error)", count, err)
	}
	if errPage != 2 {
		t.Fatalf("mid-scan error SCAN calls = %d, want 2", errPage)
	}
}

func encodeRespScanPage(cursor string, keys []string) []byte {
	var b strings.Builder
	b.WriteString("*2\r\n")
	b.WriteString("$")
	b.WriteString(strconv.Itoa(len(cursor)))
	b.WriteString("\r\n")
	b.WriteString(cursor)
	b.WriteString("\r\n*")
	b.WriteString(strconv.Itoa(len(keys)))
	b.WriteString("\r\n")
	for _, k := range keys {
		b.WriteString("$")
		b.WriteString(strconv.Itoa(len(k)))
		b.WriteString("\r\n")
		b.WriteString(k)
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

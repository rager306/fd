package cache

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	defaultRedisCacheTTL  = 24 * time.Hour
	canonicalEmbeddingDim = 1024
	legacyEmbeddingDim    = 512
	redisMGetChunkSize    = 128
)

// RedisCacheNamespace controls correctness-affecting Redis key namespace fields.
// Optional values are hashed before they are included in keys so model/tokenizer
// identifiers do not make keys overly long or leak raw names through Redis scans.
type RedisCacheNamespace struct {
	CacheVersion     string
	ModelID          string
	ModelRevision    string
	TokenizerVersion string
	ChunkingVersion  string
}

// RedisCacheOptions controls Redis client, key namespace, and retention behavior.
type RedisCacheOptions struct {
	Prefix    string
	PoolSize  int
	TTL       time.Duration
	NoExpire  bool
	Namespace RedisCacheNamespace
	// KeyFastPath bypasses strconv.Itoa for the closed dimensions set
	// (1024/512, enforced by validation) using string literals. The key
	// format is unchanged; only one heap allocation per key is saved.
	// Enabled by default, REDIS_CACHE_KEY_FASTPATH=false disables it.
	KeyFastPath bool
}

// RedisCache is the L2 cache backed by a Redis cluster. It speaks the
// OpenAI-compatible embedding-cache protocol (sha256-keyed binary blobs
// with a dim prefix) so that L1 (LocalCache) and L2 (Redis) can
// exchange values.
type RedisCache struct {
	client      *redis.Client
	prefix      string
	ttl         time.Duration
	noExpire    bool
	namespace   string
	keyFastPath bool
}

// DefaultRedisCacheOptions returns sane defaults for a production fd
// deployment: 24h TTL, no no-expire flag, prefix=prefix, poolSize=poolSize.
// Caller can override individual fields before passing to NewRedisCacheWithOptions.
func DefaultRedisCacheOptions(prefix string, poolSize int) RedisCacheOptions {
	return RedisCacheOptions{
		Prefix:      prefix,
		PoolSize:    poolSize,
		TTL:         defaultRedisCacheTTL,
		KeyFastPath: true,
		Namespace: RedisCacheNamespace{
			CacheVersion: "v2",
		},
	}
}

// RedisCacheOptionsFromEnv reads EMBEDDING_CACHE_VERSION, EMBEDDING_MODEL_ID,
// EMBEDDING_MODEL_REVISION, EMBEDDING_TOKENIZER_VERSION, EMBEDDING_CHUNKING_VERSION,
// REDIS_CACHE_NO_EXPIRE, REDIS_CACHE_TTL, REDIS_CACHE_KEY_FASTPATH from the
// process environment and overlays them onto DefaultRedisCacheOptions.
// Returns an error if REDIS_CACHE_NO_EXPIRE, REDIS_CACHE_TTL or
// REDIS_CACHE_KEY_FASTPATH are set but unparseable.
//
// The namespace fields are critical for isolating TEI vs ONNX cache keys
// (per M040/M041 gotcha: cross-backend cache pollution silently produces
// false-positive equivalence).
func RedisCacheOptionsFromEnv(prefix string, poolSize int) (RedisCacheOptions, error) {
	opts := DefaultRedisCacheOptions(prefix, poolSize)

	if v := strings.TrimSpace(os.Getenv("EMBEDDING_CACHE_VERSION")); v != "" {
		opts.Namespace.CacheVersion = v
	}
	opts.Namespace.ModelID = strings.TrimSpace(os.Getenv("EMBEDDING_MODEL_ID"))
	opts.Namespace.ModelRevision = strings.TrimSpace(os.Getenv("EMBEDDING_MODEL_REVISION"))
	opts.Namespace.TokenizerVersion = strings.TrimSpace(os.Getenv("EMBEDDING_TOKENIZER_VERSION"))
	opts.Namespace.ChunkingVersion = strings.TrimSpace(os.Getenv("EMBEDDING_CHUNKING_VERSION"))

	if v := strings.TrimSpace(os.Getenv("REDIS_CACHE_NO_EXPIRE")); v != "" {
		parsed, err := strconv.ParseBool(v)
		if err != nil {
			return RedisCacheOptions{}, fmt.Errorf("invalid REDIS_CACHE_NO_EXPIRE %q: %w", v, err)
		}
		opts.NoExpire = parsed
	}

	if v := strings.TrimSpace(os.Getenv("REDIS_CACHE_KEY_FASTPATH")); v != "" {
		parsed, err := strconv.ParseBool(v)
		if err != nil {
			return RedisCacheOptions{}, fmt.Errorf("invalid REDIS_CACHE_KEY_FASTPATH %q: %w", v, err)
		}
		opts.KeyFastPath = parsed
	}

	if v := strings.TrimSpace(os.Getenv("REDIS_CACHE_TTL")); v != "" {
		if opts.NoExpire {
			return RedisCacheOptions{}, fmt.Errorf("REDIS_CACHE_TTL and REDIS_CACHE_NO_EXPIRE=true are mutually exclusive")
		}
		parsed, err := time.ParseDuration(v)
		if err != nil {
			return RedisCacheOptions{}, fmt.Errorf("invalid REDIS_CACHE_TTL %q: %w", v, err)
		}
		if parsed <= 0 {
			return RedisCacheOptions{}, fmt.Errorf("REDIS_CACHE_TTL must be positive, got %s", v)
		}
		opts.TTL = parsed
	}

	return opts, nil
}

// NewRedisCache connects to Redis at addr with default options. Panics
// if the connection fails — startup is a programmer error, not a runtime
// degradation. For env-driven configuration use NewRedisCacheWithOptions
// + RedisCacheOptionsFromEnv.
func NewRedisCache(addr, prefix string, poolSize int) *RedisCache {
	cache, err := NewRedisCacheWithOptions(addr, DefaultRedisCacheOptions(prefix, poolSize))
	if err != nil {
		panic(err)
	}
	return cache
}

// NewRedisCacheWithOptions connects to Redis at addr using the supplied
// opts. Returns an error if Prefix is empty, PoolSize is non-positive,
// or TTL is non-positive when no-expire is disabled. Caller is responsible
// for calling Close to release the connection pool.
func NewRedisCacheWithOptions(addr string, opts RedisCacheOptions) (*RedisCache, error) {
	if opts.Prefix == "" {
		return nil, fmt.Errorf("redis cache prefix must not be empty")
	}
	if opts.PoolSize <= 0 {
		return nil, fmt.Errorf("redis pool size must be positive, got %d", opts.PoolSize)
	}
	if !opts.NoExpire && opts.TTL <= 0 {
		return nil, fmt.Errorf("redis cache TTL must be positive unless no-expire mode is enabled")
	}

	return &RedisCache{
		client: redis.NewClient(&redis.Options{
			Addr:         addr,
			PoolSize:     opts.PoolSize,
			DialTimeout:  5 * time.Second,
			ReadTimeout:  3 * time.Second,
			WriteTimeout: 3 * time.Second,
			PoolTimeout:  4 * time.Second,
			MinIdleConns: 10,
		}),
		prefix:      opts.Prefix,
		ttl:         opts.TTL,
		noExpire:    opts.NoExpire,
		namespace:   opts.Namespace.String(),
		keyFastPath: opts.KeyFastPath,
	}, nil
}

func (n RedisCacheNamespace) String() string {
	cacheVersion := strings.TrimSpace(n.CacheVersion)
	if cacheVersion == "" {
		cacheVersion = "v2"
	}
	parts := []string{cacheVersion}
	if n.ModelID != "" {
		parts = append(parts, "m"+shortHash(n.ModelID))
	}
	if n.ModelRevision != "" {
		parts = append(parts, "r"+shortHash(n.ModelRevision))
	}
	if n.TokenizerVersion != "" {
		parts = append(parts, "t"+shortHash(n.TokenizerVersion))
	}
	if n.ChunkingVersion != "" {
		parts = append(parts, "c"+shortHash(n.ChunkingVersion))
	}
	return strings.Join(parts, ":")
}

func (c *RedisCache) expiration() time.Duration {
	if c.noExpire {
		return 0
	}
	return c.ttl
}

func (c *RedisCache) keyFromDigest(digest [32]byte, dim int) string {
	// Fast path for the closed dimensions set (1024/512, enforced by
	// validation): string literals let the compiler fold the whole
	// concatenation into a single allocation, saving the strconv.Itoa
	// heap allocation for integers above its 0-99 cache. The key format
	// is identical to the generic branch, so on/off produces equal keys.
	hashHex := hexDigest(digest)
	if c.keyFastPath {
		if dim == canonicalEmbeddingDim {
			return c.prefix + c.namespace + ":" + hashHex + ":d1024"
		}
		if dim == legacyEmbeddingDim {
			return c.prefix + c.namespace + ":" + hashHex + ":d512"
		}
	}
	return c.prefix + c.namespace + ":" + hashHex + ":d" + strconv.Itoa(dim)
}

func (c *RedisCache) key(text string, dim int) string {
	return c.keyFromDigest(TextDigest(text), dim)
}

func (c *RedisCache) namespacePattern() string {
	return c.prefix + c.namespace + ":*"
}

// marshalEmbedding encodes [dim:uint16][float32*dim] — 2+4*dim bytes.
// Replaces JSON (~8KB for 1024d → 4098 bytes).
func marshalEmbedding(embedding []float32, dim int) ([]byte, error) {
	if dim <= 0 {
		return nil, fmt.Errorf("dimension must be positive, got %d", dim)
	}
	if dim > maxUint16 {
		// Stored as uint16 in the cache blob (2-byte dim prefix + dim*4 bytes
		// of float32 LE). fd's model only supports 512/1024 today, but the
		// limit exists so future larger models fail loudly instead of
		// silently truncating.
		return nil, fmt.Errorf("dimension %d exceeds cache uint16 capacity %d", dim, maxUint16)
	}
	if len(embedding) < dim {
		return nil, fmt.Errorf("embedding length %d shorter than requested dimension %d", len(embedding), dim)
	}

	buf := make([]byte, 2+dim*4)
	binary.LittleEndian.PutUint16(buf[0:2], uint16(dim)) //nolint:gosec // G115: bounds-checked above
	for i := 0; i < dim; i++ {
		binary.LittleEndian.PutUint32(buf[2+i*4:2+(i+1)*4], math.Float32bits(embedding[i]))
	}
	return buf, nil
}

// maxUint16 is the upper bound for the cached dim prefix (uint16). Set as
// a constant so the bound is explicit at the call site and the gosec
// G115 suppression carries meaning.
const maxUint16 = 0xFFFF

// unmarshalEmbedding decodes binary format back to []float32.
func unmarshalEmbedding(data []byte) (embedding []float32, dim int) {
	if len(data) < 2 {
		return nil, 0
	}
	dim = int(binary.LittleEndian.Uint16(data[0:2]))
	if len(data) < 2+dim*4 {
		return nil, 0
	}
	emb := make([]float32, dim)
	for i := 0; i < dim; i++ {
		emb[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[2+i*4 : 2+(i+1)*4]))
	}
	return emb, dim
}

func unmarshalEmbeddingString(data string) (embedding []float32, dim int) {
	if len(data) < 2 {
		return nil, 0
	}
	dim = int(uint16(data[0]) | uint16(data[1])<<8)
	if len(data) < 2+dim*4 {
		return nil, 0
	}
	emb := make([]float32, dim)
	for i := 0; i < dim; i++ {
		off := 2 + i*4
		bits := uint32(data[off]) | uint32(data[off+1])<<8 | uint32(data[off+2])<<16 | uint32(data[off+3])<<24
		emb[i] = math.Float32frombits(bits)
	}
	return emb, dim
}

// HashText returns the sha256-hex digest of text. Used as the cache key
// component for the embedding text (the dim and prefix are added by
// the key() method to form the full Redis key).
func (c *RedisCache) HashText(text string) string {
	return hexDigest(TextDigest(text))
}

// Get retrieves the canonical 1024-dimension cached embedding vector for text.
// Returns (nil, false, nil) on miss or non-canonical stored payload, and the
// error from Redis on transport failure.
func (c *RedisCache) Get(ctx context.Context, text string, _ int) (embedding []float32, found bool, err error) {
	return c.getByDigest(ctx, TextDigest(text))
}

func (c *RedisCache) getByDigest(ctx context.Context, digest [32]byte) (embedding []float32, found bool, err error) {
	data, err := c.client.Get(ctx, c.keyFromDigest(digest, canonicalEmbeddingDim)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	emb, gotDim := unmarshalEmbeddingString(data)
	if gotDim != canonicalEmbeddingDim {
		return nil, false, nil
	}
	return emb, true, nil
}

// GetMany retrieves canonical 1024-dimension cached embeddings for texts using
// bounded Redis MGET chunks of at most 128 keys. Returned hits are keyed by the
// input index. Missing keys, malformed values, and non-canonical payloads are
// omitted. If a chunk fails or ctx is canceled, GetMany stops immediately and
// returns any hits collected from prior chunks alongside the error.
func (c *RedisCache) GetMany(ctx context.Context, texts []string, _ int) (map[int][]float32, error) {
	if len(texts) == 0 {
		return map[int][]float32{}, nil
	}
	digests := make([][32]byte, len(texts))
	for i, text := range texts {
		digests[i] = TextDigest(text)
	}
	return c.getManyByDigests(ctx, digests)
}

func (c *RedisCache) getManyByDigests(ctx context.Context, digests [][32]byte) (map[int][]float32, error) {
	if len(digests) == 0 {
		return map[int][]float32{}, nil
	}
	hits := make(map[int][]float32, len(digests))
	chunkKeys := make([]string, 0, min(len(digests), redisMGetChunkSize))
	for start := 0; start < len(digests); start += redisMGetChunkSize {
		if err := ctx.Err(); err != nil {
			return hits, err
		}
		end := min(start+redisMGetChunkSize, len(digests))
		chunkKeys = chunkKeys[:0]
		for _, digest := range digests[start:end] {
			chunkKeys = append(chunkKeys, c.keyFromDigest(digest, canonicalEmbeddingDim))
		}
		values, err := c.client.MGet(ctx, chunkKeys...).Result()
		if err != nil {
			return hits, err
		}
		decodeMGetChunk(hits, start, values)
	}
	return hits, nil
}

func decodeMGetChunk(hits map[int][]float32, baseIndex int, values []any) {
	for i, raw := range values {
		var (
			emb    []float32
			gotDim int
		)
		if s, ok := raw.(string); ok {
			emb, gotDim = unmarshalEmbeddingString(s)
		} else if data, ok := redisBulkBytes(raw); ok {
			emb, gotDim = unmarshalEmbedding(data)
		} else {
			continue
		}
		if gotDim != canonicalEmbeddingDim {
			continue
		}
		hits[baseIndex+i] = emb
	}
}

func redisBulkBytes(raw any) ([]byte, bool) {
	switch v := raw.(type) {
	case nil:
		return nil, false
	case string:
		return []byte(v), true
	case []byte:
		return v, true
	default:
		return nil, false
	}
}

// Set stores the canonical 1024-dimension embedding vector for text under
// :d1024. If no-expire is configured the value is written without TTL;
// otherwise the configured TTL is applied.
func (c *RedisCache) Set(ctx context.Context, text string, embedding []float32, _ int) error {
	return c.setByDigest(ctx, TextDigest(text), embedding)
}

func (c *RedisCache) setByDigest(ctx context.Context, digest [32]byte, embedding []float32) error {
	if len(embedding) != canonicalEmbeddingDim {
		return fmt.Errorf("canonical embedding length must be %d, got %d", canonicalEmbeddingDim, len(embedding))
	}
	data, err := marshalEmbedding(embedding, canonicalEmbeddingDim)
	if err != nil {
		return err
	}
	return c.client.Set(ctx, c.keyFromDigest(digest, canonicalEmbeddingDim), data, c.expiration()).Err()
}

// SetBytes stores a pre-marshaled canonical binary embedding under :d1024.
func (c *RedisCache) SetBytes(ctx context.Context, text string, data []byte, _ int) error {
	return c.client.Set(ctx, c.keyFromDigest(TextDigest(text), canonicalEmbeddingDim), data, c.expiration()).Err()
}

// SetMany stores canonical 1024-dimension embeddings for texts under :d1024 in
// a single Redis pipeline. Entries whose length is not 1024 are skipped; if no
// valid entries remain, SetMany returns nil without contacting Redis.
func (c *RedisCache) SetMany(ctx context.Context, texts []string, embeddings [][]float32) error {
	n := min(len(texts), len(embeddings))
	if n == 0 {
		return nil
	}
	digests := make([][32]byte, n)
	for i := 0; i < n; i++ {
		digests[i] = TextDigest(texts[i])
	}
	return c.setManyByDigests(ctx, digests, embeddings[:n])
}

func (c *RedisCache) setManyByDigests(ctx context.Context, digests [][32]byte, embeddings [][]float32) error {
	n := min(len(digests), len(embeddings))
	if n == 0 {
		return nil
	}
	pipe := c.client.Pipeline()
	ttl := c.expiration()
	queued := 0
	for i := 0; i < n; i++ {
		if len(embeddings[i]) != canonicalEmbeddingDim {
			continue
		}
		data, err := marshalEmbedding(embeddings[i], canonicalEmbeddingDim)
		if err != nil {
			continue
		}
		pipe.Set(ctx, c.keyFromDigest(digests[i], canonicalEmbeddingDim), data, ttl)
		queued++
	}
	if queued == 0 {
		return nil
	}
	_, err := pipe.Exec(ctx)
	return err
}

// Delete removes both the canonical :d1024 entry and any legacy :d512 entry for
// text in a single Redis DEL command regardless of the requested dimension.
func (c *RedisCache) Delete(ctx context.Context, text string, _ int) error {
	return c.deleteByDigest(ctx, TextDigest(text))
}

func (c *RedisCache) deleteByDigest(ctx context.Context, digest [32]byte) error {
	return c.client.Del(
		ctx,
		c.keyFromDigest(digest, canonicalEmbeddingDim),
		c.keyFromDigest(digest, legacyEmbeddingDim),
	).Err()
}

// FlushNamespace removes only keys in this RedisCache namespace. It never calls
// FLUSHDB, so unrelated Redis data and other embedding namespaces are preserved.
func (c *RedisCache) FlushNamespace(ctx context.Context) (int64, error) {
	iter := c.client.Scan(ctx, 0, c.namespacePattern(), 500).Iterator()
	var keys []string
	var deleted int64
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
		if len(keys) >= 500 {
			n, err := c.deleteKeys(ctx, keys)
			deleted += n
			if err != nil {
				return deleted, err
			}
			keys = keys[:0]
		}
	}
	if err := iter.Err(); err != nil {
		return deleted, err
	}
	if len(keys) > 0 {
		n, err := c.deleteKeys(ctx, keys)
		deleted += n
		if err != nil {
			return deleted, err
		}
	}
	return deleted, nil
}

func (c *RedisCache) deleteKeys(ctx context.Context, keys []string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	return c.client.Del(ctx, keys...).Result()
}

// Ping checks Redis liveness. Used by fd's startup preflight (after the
// constructor) and by TieredCache.Ping.
func (c *RedisCache) Ping(ctx context.Context) error {
	return c.client.Ping(ctx).Err()
}

// Size returns the approximate number of keys in this cache namespace.
// Uses SCAN with the namespace pattern (prefix + namespace + ":*") so it
// counts only keys owned by this RedisCache instance, not unrelated data
// in the same Redis DB. Cost is O(N) over the namespace; callers should
// invoke at scrape cadence (typically every 10-30s) rather than per request.
// Returns 0 and a non-nil error if the scan fails partway; partial counts
// are not returned to keep the metric boolean (0 on error).
func (c *RedisCache) Size(ctx context.Context) (int, error) {
	var count int
	iter := c.client.Scan(ctx, 0, c.namespacePattern(), 500).Iterator()
	for iter.Next(ctx) {
		count++
	}
	if err := iter.Err(); err != nil {
		return 0, err
	}
	return count, nil
}

// Close releases the Redis connection pool. Safe to call multiple times.
func (c *RedisCache) Close() error {
	return c.client.Close()
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fd-api/batch"
	"fd-api/buildinfo"
	"fd-api/cache"
	"fd-api/embed"
	"fd-api/handlers"
	"fd-api/internal/envutil"
	"fd-api/lifecycle"
	"fd-api/middleware"
	"fd-api/observability"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestMountBatchRoutesWiresBatchStorageObserver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	const quota int64 = 4096
	store, err := batch.NewStoreWithQuota(dir, time.Hour, quota)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := batch.NewManager(batch.Config{
		StorageDir:      dir,
		Retention:       time.Hour,
		MaxStorageBytes: quota,
	}, store, nil, nil, nil, nil, logger, batch.MetricsHooks{})
	metrics := observability.NewMetrics()
	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	stop := mountBatchRoutes(r, batchRoutesConfig{
		manager: mgr,
		config:  mgr.Config(),
		metrics: metrics,
		logger:  logger,
	})
	defer stop()

	if _, err := mgr.UploadFile("input.jsonl", batch.FilePurposeBatch, strings.NewReader("{\"custom_id\":\"r1\",\"input\":\"hi\"}\n")); err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	used := store.UsedStorageBytes()
	if used == 0 {
		t.Fatal("store UsedStorageBytes = 0 after upload, test setup did not charge storage")
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		fmt.Sprintf("fd_batch_storage_used_bytes %d", used),
		fmt.Sprintf("fd_batch_storage_quota_bytes %d", quota),
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}
}

func TestRouterDoesNotTrustForwardedForByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	configureTrustedProxies(r)
	r.GET("/client-ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })

	req := httptest.NewRequest(http.MethodGet, "/client-ip", http.NoBody)
	req.RemoteAddr = "198.51.100.10:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.99")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if got := w.Body.String(); got != "198.51.100.10" {
		t.Fatalf("ClientIP = %q, want direct remote address", got)
	}
}

type warmupModelFunc func(ctx context.Context, texts []string) ([][]float32, error)

func (f warmupModelFunc) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return f(ctx, texts)
}

func TestReportHTTPServerErrorIgnoresWrappedServerClosed(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	errCh := make(chan error, 1)

	reportHTTPServerError(logger, "127.0.0.1:0", func() error {
		return fmt.Errorf("wrapped: %w", http.ErrServerClosed)
	}, errCh)

	select {
	case err := <-errCh:
		t.Fatalf("unexpected server error for ErrServerClosed: %v", err)
	default:
	}
}

func TestReportHTTPServerErrorSignalsFatalError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	errCh := make(chan error, 1)
	boom := errors.New("accept failed")

	reportHTTPServerError(logger, "127.0.0.1:0", func() error { return boom }, errCh)

	sigCh := make(chan os.Signal, 1)
	signalName, listenErr := awaitShutdownTrigger(sigCh, errCh)
	if signalName != "server_error" {
		t.Fatalf("signalName = %q, want server_error", signalName)
	}
	if !errors.Is(listenErr, boom) {
		t.Fatalf("listenErr = %v, want wrapped %v", listenErr, boom)
	}
}

func TestNewHTTPServerDefaults(t *testing.T) {
	t.Setenv("FD_HTTP_READ_TIMEOUT", "")
	t.Setenv("FD_HTTP_WRITE_TIMEOUT", "")
	t.Setenv("FD_HTTP_IDLE_TIMEOUT", "")

	handler := http.NewServeMux()
	srv := newHTTPServer("127.0.0.1:8000", handler)
	if srv.Addr != "127.0.0.1:8000" {
		t.Fatalf("Addr = %q, want 127.0.0.1:8000", srv.Addr)
	}
	if srv.Handler != handler {
		t.Fatal("Handler was not attached")
	}
	if srv.ReadHeaderTimeout != defaultHTTPReadHeaderTimeout {
		t.Fatalf("ReadHeaderTimeout = %s, want %s", srv.ReadHeaderTimeout, defaultHTTPReadHeaderTimeout)
	}
	if srv.ReadTimeout != defaultHTTPReadTimeout {
		t.Fatalf("ReadTimeout = %s, want %s", srv.ReadTimeout, defaultHTTPReadTimeout)
	}
	if srv.WriteTimeout != defaultHTTPWriteTimeout {
		t.Fatalf("WriteTimeout = %s, want %s", srv.WriteTimeout, defaultHTTPWriteTimeout)
	}
	if srv.IdleTimeout != defaultHTTPIdleTimeout {
		t.Fatalf("IdleTimeout = %s, want %s", srv.IdleTimeout, defaultHTTPIdleTimeout)
	}
}

func TestNewHTTPServerTimeoutsExceedHandlerBudget(t *testing.T) {
	t.Setenv("FD_HTTP_READ_TIMEOUT", "")
	t.Setenv("FD_HTTP_WRITE_TIMEOUT", "")

	const handlerBudget = 120 * time.Second
	srv := newHTTPServer("127.0.0.1:8000", http.NewServeMux())
	if srv.ReadTimeout != defaultHTTPReadTimeout {
		t.Fatalf("ReadTimeout = %s, want default %s", srv.ReadTimeout, defaultHTTPReadTimeout)
	}
	// Go starts the write deadline after the headers are read, so it must cover
	// a full body read on top of the handler budget; otherwise a slow body read
	// eats into the handler's time.
	if srv.WriteTimeout < srv.ReadTimeout+handlerBudget {
		t.Fatalf("WriteTimeout = %s, want >= ReadTimeout %s + handler budget %s", srv.WriteTimeout, srv.ReadTimeout, handlerBudget)
	}
}

func TestNewHTTPServerEnvOverrides(t *testing.T) {
	t.Setenv("FD_HTTP_READ_TIMEOUT", "45s")
	t.Setenv("FD_HTTP_WRITE_TIMEOUT", "50s")
	t.Setenv("FD_HTTP_IDLE_TIMEOUT", "90s")

	srv := newHTTPServer("127.0.0.1:8000", http.NewServeMux())
	if srv.ReadTimeout != 45*time.Second {
		t.Fatalf("ReadTimeout = %s, want 45s", srv.ReadTimeout)
	}
	if srv.WriteTimeout != 50*time.Second {
		t.Fatalf("WriteTimeout = %s, want 50s", srv.WriteTimeout)
	}
	if srv.IdleTimeout != 90*time.Second {
		t.Fatalf("IdleTimeout = %s, want 90s", srv.IdleTimeout)
	}
}

func TestNewHTTPServerNonPositiveEnvFallsBack(t *testing.T) {
	t.Setenv("FD_HTTP_READ_TIMEOUT", "0s")
	t.Setenv("FD_HTTP_WRITE_TIMEOUT", "-5s")
	t.Setenv("FD_HTTP_IDLE_TIMEOUT", "bogus")

	srv := newHTTPServer("127.0.0.1:8000", http.NewServeMux())
	if srv.ReadTimeout != defaultHTTPReadTimeout {
		t.Fatalf("ReadTimeout = %s, want default %s", srv.ReadTimeout, defaultHTTPReadTimeout)
	}
	if srv.WriteTimeout != defaultHTTPWriteTimeout {
		t.Fatalf("WriteTimeout = %s, want default %s", srv.WriteTimeout, defaultHTTPWriteTimeout)
	}
	if srv.IdleTimeout != defaultHTTPIdleTimeout {
		t.Fatalf("IdleTimeout = %s, want default %s", srv.IdleTimeout, defaultHTTPIdleTimeout)
	}
}

func TestHTTPServerReadTimeoutCutsSlowClient(t *testing.T) {
	t.Setenv("FD_HTTP_READ_TIMEOUT", "150ms")

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	})
	srv := newHTTPServer("127.0.0.1:0", handler)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Announce a 100-byte body, send one byte, and keep the write side open.
	partial := "POST /v1/embeddings HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nx"
	if _, err := io.WriteString(conn, partial); err != nil {
		t.Fatalf("write partial request: %v", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	start := time.Now()
	if _, err := io.Copy(io.Discard, conn); err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatalf("server did not close the slow connection within 3s (waited %s)", time.Since(start))
		}
		// A reset is also an acceptable close.
	}
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Fatalf("slow connection survived %s, want a close near the 150ms read timeout", elapsed)
	}
}

func waitForCondition(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not met within 1s")
}

func TestLoadEmbeddingRuntimeConfigDefaultsToTEI(t *testing.T) {
	t.Setenv("EMBEDDING_BACKEND", "")
	t.Setenv("ONNX_ARTIFACT_MANIFEST", "/tmp/stale-manifest.json")

	config, err := loadEmbeddingRuntimeConfig()
	if err != nil {
		t.Fatalf("loadEmbeddingRuntimeConfig default returned error: %v", err)
	}
	if config.Backend != embeddingBackendTEI {
		t.Fatalf("backend = %q, want %q", config.Backend, embeddingBackendTEI)
	}
}

func TestLoadEmbeddingRuntimeConfigRejectsInvalidBackend(t *testing.T) {
	t.Setenv("EMBEDDING_BACKEND", "candle")

	_, err := loadEmbeddingRuntimeConfig()
	if err == nil {
		t.Fatal("expected invalid backend error")
	}
}

func TestLoadEmbeddingRuntimeConfigRejectsONNXBackend(t *testing.T) {
	t.Setenv("EMBEDDING_BACKEND", "onnx")
	t.Setenv("ONNX_ARTIFACT_MANIFEST", "/tmp/stale-manifest.json")
	t.Setenv("ONNX_RUNTIME_LIBRARY", "/tmp/libonnxruntime.so")
	t.Setenv("ONNX_TOKENIZER_PATH", "/tmp/tokenizer.json")

	_, err := loadEmbeddingRuntimeConfig()
	if err == nil {
		t.Fatal("expected ONNX backend to be disabled")
	}
	if got := err.Error(); !strings.Contains(got, "TEI only") && !strings.Contains(got, "supports TEI only") {
		t.Fatalf("unexpected error: %v", err)
	}
}

const (
	testMainModelID   = "deepvk/USER-bge-m3"
	testMainNamespace = "v2"
	testHealthPath    = "/health"
)

func TestEmbeddingRuntimeConfigHealthReturnsSafeTEIMetadata(t *testing.T) {
	config := &embeddingRuntimeConfig{Backend: embeddingBackendTEI}
	health := config.Health(testMainModelID, testMainNamespace)
	if health == nil {
		t.Fatal("TEI health metadata should not be nil")
	}
	if health.Backend != "tei" {
		t.Fatalf("backend = %q, want tei", health.Backend)
	}
	if health.Model != testMainModelID {
		t.Fatalf("model = %q", health.Model)
	}
	if health.Dimensions != 1024 {
		t.Fatalf("dimensions = %d, want 1024", health.Dimensions)
	}
	if !health.ProductionDefault {
		t.Fatal("production_default should be true for TEI")
	}
	if health.CacheNamespace != testMainNamespace {
		t.Fatalf("cache_namespace = %q", health.CacheNamespace)
	}
}

func TestWarmupTimeoutForTEI(t *testing.T) {
	cases := []struct {
		name       string
		teiTimeout time.Duration
		want       time.Duration
	}{
		{name: "zero uses floor", teiTimeout: 0, want: defaultWarmupTimeout},
		{name: "equal to floor stays floor", teiTimeout: 5 * time.Second, want: 5 * time.Second},
		{name: "default TEI timeout honored", teiTimeout: defaultTEITimeout, want: 120 * time.Second},
		{name: "custom TEI timeout honored", teiTimeout: 45 * time.Second, want: 45 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := warmupTimeoutForTEI(tc.teiTimeout); got != tc.want {
				t.Fatalf("warmupTimeoutForTEI(%s) = %s, want %s", tc.teiTimeout, got, tc.want)
			}
		})
	}
}

func TestDefaultTEITimeoutIs120s(t *testing.T) {
	if defaultTEITimeout != 120*time.Second {
		t.Fatalf("defaultTEITimeout = %s, want 120s", defaultTEITimeout)
	}
}

func TestTEIMaxConcurrencyFromEnv(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{name: "unset falls back to one", raw: "", want: 1},
		{name: "configured two", raw: "2", want: 2},
		{name: "zero falls back", raw: "0", want: 1},
		{name: "negative falls back", raw: "-4", want: 1},
		{name: "malformed falls back", raw: "many", want: 1},
		{name: "above ceiling clamps", raw: "999", want: 32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FD_TEI_MAX_CONCURRENCY", tc.raw)
			if got := teiMaxConcurrencyFromEnv(); got != tc.want {
				t.Fatalf("teiMaxConcurrencyFromEnv(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}
func unsetEnvForTest(t *testing.T, keys ...string) {
	t.Helper()
	for _, key := range keys {
		old, had := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(key, old)
				return
			}
			_ = os.Unsetenv(key)
		})
	}
}

func TestTEIClientOptionsFromEnv(t *testing.T) {
	keys := []string{"FD_TEI_RETRY_ATTEMPTS", "FD_TEI_RETRY_BACKOFF", "FD_TEI_CIRCUIT_THRESHOLD", "FD_TEI_CIRCUIT_COOLDOWN"}
	unsetEnvForTest(t, keys...)
	got, err := teiClientOptionsFromEnv()
	if err != nil {
		t.Fatalf("teiClientOptionsFromEnv defaults: %v", err)
	}
	want := embed.TEIClientOptions{
		RetryMaxAttempts:        embed.DefaultTEIRetryMaxAttempts,
		RetryBaseBackoff:        embed.DefaultTEIRetryBaseBackoff,
		CircuitFailureThreshold: embed.DefaultTEICircuitFailureThreshold,
		CircuitCooldown:         embed.DefaultTEICircuitCooldown,
	}
	if got != want {
		t.Fatalf("default options = %+v, want %+v", got, want)
	}

	t.Setenv("FD_TEI_RETRY_ATTEMPTS", "5")
	t.Setenv("FD_TEI_RETRY_BACKOFF", "25ms")
	t.Setenv("FD_TEI_CIRCUIT_THRESHOLD", "7")
	t.Setenv("FD_TEI_CIRCUIT_COOLDOWN", "30s")
	got, err = teiClientOptionsFromEnv()
	if err != nil {
		t.Fatalf("teiClientOptionsFromEnv configured: %v", err)
	}
	want = embed.TEIClientOptions{RetryMaxAttempts: 5, RetryBaseBackoff: 25 * time.Millisecond, CircuitFailureThreshold: 7, CircuitCooldown: 30 * time.Second}
	if got != want {
		t.Fatalf("configured options = %+v, want %+v", got, want)
	}
}

func TestTEIClientOptionsFromEnvRejectsInvalid(t *testing.T) {
	cases := []struct{ key, value string }{
		{key: "FD_TEI_RETRY_ATTEMPTS", value: "0"},
		{key: "FD_TEI_RETRY_BACKOFF", value: "0s"},
		{key: "FD_TEI_CIRCUIT_THRESHOLD", value: "bad"},
		{key: "FD_TEI_CIRCUIT_COOLDOWN", value: "-1s"},
	}
	for _, tc := range cases {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			t.Setenv("FD_TEI_RETRY_ATTEMPTS", "3")
			t.Setenv("FD_TEI_RETRY_BACKOFF", "10ms")
			t.Setenv("FD_TEI_CIRCUIT_THRESHOLD", "3")
			t.Setenv("FD_TEI_CIRCUIT_COOLDOWN", "5s")
			t.Setenv(tc.key, tc.value)
			if _, err := teiClientOptionsFromEnv(); err == nil {
				t.Fatalf("expected error for %s=%q", tc.key, tc.value)
			}
		})
	}
}

func TestBatchConfigFromEnvIngestCeiling(t *testing.T) {
	unsetEnvForTest(t, "FD_BATCH_MAX_INGEST_BYTES")
	t.Setenv("FD_BATCH_MAX_FILE_BYTES", "1048576")
	cfg, _, err := batchConfigFromEnv("test-model")
	if err != nil {
		t.Fatalf("batchConfigFromEnv derive: %v", err)
	}
	if cfg.MaxIngestBytes != 4<<20 {
		t.Fatalf("derived MaxIngestBytes = %d, want %d", cfg.MaxIngestBytes, 4<<20)
	}

	t.Setenv("FD_BATCH_MAX_INGEST_BYTES", "128")
	cfg, _, err = batchConfigFromEnv("test-model")
	if err != nil {
		t.Fatalf("batchConfigFromEnv configured: %v", err)
	}
	if cfg.MaxIngestBytes != 128 {
		t.Fatalf("configured MaxIngestBytes = %d, want 128", cfg.MaxIngestBytes)
	}

	t.Setenv("FD_BATCH_MAX_INGEST_BYTES", "0")
	if _, _, err := batchConfigFromEnv("test-model"); err == nil {
		t.Fatal("expected error for FD_BATCH_MAX_INGEST_BYTES=0")
	}
}

func TestWarmupRetryPolicyFromEnvDefaultsTo5(t *testing.T) {
	policy := warmupRetryPolicyFromEnv()
	if policy.MaxAttempts != 5 {
		t.Fatalf("MaxAttempts = %d, want 5", policy.MaxAttempts)
	}
	if policy.Backoff(1) != 5*time.Second {
		t.Fatalf("Backoff(1) = %s, want 5s", policy.Backoff(1))
	}
}

func TestCacheConfigFromEnv(t *testing.T) {
	t.Setenv("FD_CACHE_MAX_SIZE", "500")
	t.Setenv("FD_CACHE_MAX_BYTES", "1048576")
	t.Setenv("FD_CACHE_LOCAL_TTL", "10s")

	size := envutil.Int("FD_CACHE_MAX_SIZE", 200000)
	maxBytes := envutil.Int64("FD_CACHE_MAX_BYTES", 512<<20)
	ttl := envutil.DurationOrDefault("FD_CACHE_LOCAL_TTL", 30*time.Second)

	if size != 500 {
		t.Fatalf("FD_CACHE_MAX_SIZE=500, got %d", size)
	}
	if maxBytes != 1048576 {
		t.Fatalf("FD_CACHE_MAX_BYTES=1048576, got %d", maxBytes)
	}
	if ttl != 10*time.Second {
		t.Fatalf("FD_CACHE_LOCAL_TTL=10s, got %s", ttl)
	}
}

func TestCacheConfigDefaultsWithoutEnv(t *testing.T) {
	t.Setenv("FD_CACHE_MAX_SIZE", "")
	t.Setenv("FD_CACHE_MAX_BYTES", "")
	t.Setenv("FD_CACHE_LOCAL_TTL", "")

	size := envutil.Int("FD_CACHE_MAX_SIZE", 200000)
	maxBytes := envutil.Int64("FD_CACHE_MAX_BYTES", 512<<20)
	ttl := envutil.DurationOrDefault("FD_CACHE_LOCAL_TTL", 30*time.Second)

	if size != 200000 {
		t.Fatalf("default FD_CACHE_MAX_SIZE = %d, want 200000", size)
	}
	if maxBytes != 536870912 {
		t.Fatalf("default FD_CACHE_MAX_BYTES = %d, want 536870912", maxBytes)
	}
	if ttl != 30*time.Second {
		t.Fatalf("default FD_CACHE_LOCAL_TTL = %s, want 30s", ttl)
	}
}

func TestLocalCacheWithSmallSize(t *testing.T) {
	c := cache.NewLocalCache(5, 30*time.Second)
	defer func() { _ = c.Close() }()
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		c.Set(ctx, cache.TextDigest(fmt.Sprintf("k%d", i)), []float32{float32(i)}, 30*time.Second)
	}
	if s := c.Size(); s > 5 {
		t.Fatalf("LocalCache size = %d, want <= 5", s)
	}
}

func TestLocalCacheWithZeroSize(t *testing.T) {
	c := cache.NewLocalCache(0, 30*time.Second)
	defer func() { _ = c.Close() }()
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		c.Set(ctx, cache.TextDigest(fmt.Sprintf("k%d", i)), []float32{float32(i)}, 30*time.Second)
	}
	if s := c.Size(); s != 20 {
		t.Fatalf("LocalCache size=%d with maxSize=0, want 20 (unlimited)", s)
	}
}

type fakeMainFlushCache struct {
	count atomic.Int32
}

func (f *fakeMainFlushCache) Delete(_ context.Context, _ string, _ int) error { return nil }

func (f *fakeMainFlushCache) Flush(_ context.Context) (int64, error) {
	n := f.count.Swap(0)
	return int64(n), nil
}

func TestMetricsL2CacheGaugesUseAsyncRefresherWithoutScrapeScan(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fakeStore := &fakeMainFlushCache{}
	fakeStore.count.Store(12)

	var scanCalls atomic.Int32
	refresher := cache.NewValkeySizeRefresherWithIntervals(func(_ context.Context) (int, error) {
		scanCalls.Add(1)
		return int(fakeStore.count.Load()), nil
	}, time.Hour, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer refresher.Stop()

	waitForCondition(t, func() bool { return refresher.CachedSize() == 12 })

	metrics := observability.NewMetrics()
	metrics.SetValkeyCacheSizeObserver(refresher.CachedSize)
	cacheHandler := handlers.NewCacheHandler(fakeStore)
	cacheHandler.SetOnFlush(refresher.OnFlush)

	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	r.POST("/v1/cache/flush", cacheHandler.Flush)

	beforeScrape := scanCalls.Load()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", w.Code)
	}
	if afterScrape := scanCalls.Load(); afterScrape != beforeScrape {
		t.Fatalf("/metrics scrape triggered Valkey SCAN: before=%d after=%d", beforeScrape, afterScrape)
	}
	body := w.Body.String()
	for _, want := range []string{
		`fd_cache_entries{tier="l2"} 12`,
		`fd_cache_memory_bytes{tier="l2"} 49152`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics missing %q:\n%s", want, body)
		}
	}

	flushW := httptest.NewRecorder()
	r.ServeHTTP(flushW, httptest.NewRequest(http.MethodPost, "/v1/cache/flush", http.NoBody))
	if flushW.Code != http.StatusOK {
		t.Fatalf("/v1/cache/flush status = %d, want 200", flushW.Code)
	}

	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	if !strings.Contains(w2.Body.String(), `fd_cache_entries{tier="l2"} 0`) {
		t.Fatalf("after flush expected fd_cache_entries{tier=\"l2\"} 0:\n%s", w2.Body.String())
	}
}

type trackingHealthBody struct {
	reader     io.Reader
	bytesRead  int64
	readClosed bool
}

func (b *trackingHealthBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.bytesRead += int64(n)
	return n, err
}

func (b *trackingHealthBody) Close() error {
	b.readClosed = true
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestNewHealthHandlerDrainsTEIBodyAndReusesKeepAliveConn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tiered := cache.NewTieredCache(nil, nil, time.Second)
	state := lifecycle.NewState()
	state.MarkWarmupDone()

	var (
		newConns atomic.Int32
		addrMu   sync.Mutex
		addrs    []string
	)
	teiSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addrMu.Lock()
		addrs = append(addrs, r.RemoteAddr)
		addrMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("ok"), 4096))
	}))
	teiSrv.Config.ConnState = func(_ net.Conn, cs http.ConnState) {
		if cs == http.StateNew {
			newConns.Add(1)
		}
	}
	teiSrv.Start()
	defer teiSrv.Close()

	httpClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        10,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     30 * time.Second,
		},
	}
	defer httpClient.CloseIdleConnections()

	_, healthHandler := newHealthHandler(healthParams{
		runtimeConfig:   &embeddingRuntimeConfig{Backend: embeddingBackendTEI},
		lifecycleState:  state,
		modelID:         testMainModelID,
		teiURL:          teiSrv.URL,
		valkeyNamespace: testMainNamespace,
		httpClient:      httpClient,
		tiered:          tiered,
		logger:          logger,
	})
	r := gin.New()
	r.GET(testHealthPath, healthHandler)

	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, testHealthPath, http.NoBody))
		if w.Code != http.StatusOK {
			t.Fatalf("health call %d status = %d, want 200", i, w.Code)
		}
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("TEI health opened %d TCP connections across 2 probes, want 1 reused keep-alive connection", got)
	}
	addrMu.Lock()
	if len(addrs) != 2 || addrs[0] != addrs[1] {
		t.Fatalf("TEI health RemoteAddrs = %v, want identical reused connection", addrs)
	}
	addrMu.Unlock()

	// Verify explicit 64 KiB capped drain before Close independent of net/http Transport.
	body := &trackingHealthBody{reader: bytes.NewReader(bytes.Repeat([]byte("z"), maxTEIHealthDrainBytes+512))}
	cappedClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		}),
	}
	_, cappedHandler := newHealthHandler(healthParams{
		runtimeConfig:   &embeddingRuntimeConfig{Backend: embeddingBackendTEI},
		lifecycleState:  state,
		modelID:         testMainModelID,
		teiURL:          "http://tei.local",
		valkeyNamespace: testMainNamespace,
		httpClient:      cappedClient,
		tiered:          tiered,
		logger:          logger,
	})
	r2 := gin.New()
	r2.GET(testHealthPath, cappedHandler)
	w := httptest.NewRecorder()
	r2.ServeHTTP(w, httptest.NewRequest(http.MethodGet, testHealthPath, http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("capped drain health status = %d, want 200", w.Code)
	}
	if !body.readClosed {
		t.Fatal("TEI health response body was not closed")
	}
	if body.bytesRead != maxTEIHealthDrainBytes {
		t.Fatalf("TEI health drained %d bytes, want exact cap %d", body.bytesRead, maxTEIHealthDrainBytes)
	}
}

func TestEmbeddingsHandlerKeeps120sDeadlineIndependentOfWriteTimeout(t *testing.T) {
	t.Setenv("FD_HTTP_READ_TIMEOUT", "")
	t.Setenv("FD_HTTP_WRITE_TIMEOUT", "")

	gin.SetMode(gin.TestMode)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	type observedDeadline struct {
		hasDeadline bool
		remaining   time.Duration
	}
	deadlineCh := make(chan observedDeadline, 1)
	model := warmupModelFunc(func(ctx context.Context, _ []string) ([][]float32, error) {
		deadline, hasDeadline := ctx.Deadline()
		var remaining time.Duration
		if hasDeadline {
			remaining = time.Until(deadline)
		}
		deadlineCh <- observedDeadline{hasDeadline: hasDeadline, remaining: remaining}
		return [][]float32{make([]float32, 1024)}, nil
	})
	r := gin.New()
	embedHandler := handlers.NewEmbeddingsHandler(model, cache.NewTieredCache(nil, nil, time.Second), testMainModelID, logger)
	r.POST("/v1/embeddings", embedHandler.CreateEmbedding)

	srv := newHTTPServer("127.0.0.1:0", r)
	if srv.WriteTimeout != 165*time.Second {
		t.Fatalf("WriteTimeout = %s, want 165s", srv.WriteTimeout)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})

	resp, err := http.Post("http://"+ln.Addr().String()+"/v1/embeddings", "application/json", strings.NewReader(`{"input":"hello"}`))
	if err != nil {
		t.Fatalf("POST /v1/embeddings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	obs := <-deadlineCh
	if !obs.hasDeadline {
		t.Fatal("/v1/embeddings embedder context missing deadline")
	}
	if obs.remaining > 120*time.Second+500*time.Millisecond || obs.remaining < 115*time.Second {
		t.Fatalf("/v1/embeddings remaining deadline = %s, want ~120s independent of 165s WriteTimeout", obs.remaining)
	}
}

func TestMountCacheRoutesEnforcesBodyLimitOnDelete(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	mountCacheRoutes(r, handlers.NewCacheHandler(nil))

	const oversizeBodyLimit = 10*1024*1024 + 1024

	t.Run("declared_oversize", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/cache/delete", strings.NewReader(`{"input":"hello"}`))
		req.ContentLength = oversizeBodyLimit
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413; body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), handlers.CodePayloadTooLarge) {
			t.Fatalf("body missing %q: %s", handlers.CodePayloadTooLarge, w.Body.String())
		}
	})

	t.Run("chunked_oversize", func(t *testing.T) {
		body := io.MultiReader(
			strings.NewReader(`{"input":"`),
			io.LimitReader(bytes.NewReader(bytes.Repeat([]byte("a"), oversizeBodyLimit)), oversizeBodyLimit),
			strings.NewReader(`"}`),
		)
		req := httptest.NewRequest(http.MethodPost, "/v1/cache/delete", body)
		req.ContentLength = -1
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413; body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), handlers.CodePayloadTooLarge) {
			t.Fatalf("body missing %q: %s", handlers.CodePayloadTooLarge, w.Body.String())
		}
	})
}

func TestValkeyEnvHelpersPreferPrimaryAndFallBackToLegacyRedis(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("VALKEY_HOST", "")
		t.Setenv("REDIS_HOST", "")
		t.Setenv("VALKEY_POOL_SIZE", "")
		t.Setenv("REDIS_POOL_SIZE", "")
		if got := valkeyHostFromEnv(); got != defaultValkeyHost {
			t.Fatalf("host = %q, want %s", got, defaultValkeyHost)
		}
		if got := valkeyPoolSizeFromEnv(); got != defaultValkeyPoolSize {
			t.Fatalf("pool = %d, want %d", got, defaultValkeyPoolSize)
		}
	})

	t.Run("legacy_fallback", func(t *testing.T) {
		t.Setenv("VALKEY_HOST", "")
		t.Setenv("REDIS_HOST", "127.0.0.1:6379")
		t.Setenv("VALKEY_POOL_SIZE", "")
		t.Setenv("REDIS_POOL_SIZE", "25")
		if got := valkeyHostFromEnv(); got != "127.0.0.1:6379" {
			t.Fatalf("host = %q, want 127.0.0.1:6379", got)
		}
		if got := valkeyPoolSizeFromEnv(); got != 25 {
			t.Fatalf("pool = %d, want 25", got)
		}
	})

	t.Run("primary_wins", func(t *testing.T) {
		t.Setenv("VALKEY_HOST", defaultValkeyHost)
		t.Setenv("REDIS_HOST", "redis:6379")
		t.Setenv("VALKEY_POOL_SIZE", "80")
		t.Setenv("REDIS_POOL_SIZE", "25")
		if got := valkeyHostFromEnv(); got != defaultValkeyHost {
			t.Fatalf("host = %q, want %s", got, defaultValkeyHost)
		}
		if got := valkeyPoolSizeFromEnv(); got != 80 {
			t.Fatalf("pool = %d, want 80", got)
		}
	})
}

func TestParseCLIArgs(t *testing.T) {
	opts, err := parseCLIArgs(nil)
	if err != nil {
		t.Fatalf("empty args returned error: %v", err)
	}
	if opts.healthcheck || opts.healthcheckURL != "" {
		t.Fatalf("unexpected default opts: %+v", opts)
	}

	opts, err = parseCLIArgs([]string{"-healthcheck", "-healthcheck-url", "http://127.0.0.1:9000/health"})
	if err != nil {
		t.Fatalf("healthcheck flags returned error: %v", err)
	}
	if !opts.healthcheck || opts.healthcheckURL != "http://127.0.0.1:9000/health" {
		t.Fatalf("parsed opts = %+v", opts)
	}

	if _, err := parseCLIArgs([]string{"-unknown-flag"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
	if _, err := parseCLIArgs([]string{"positional"}); err == nil {
		t.Fatal("expected error for positional argument")
	}
	if _, err := parseCLIArgs([]string{"-healthcheck-url", "http://127.0.0.1:8000/health"}); err == nil {
		t.Fatal("expected error when -healthcheck-url is passed without -healthcheck")
	}
}

func TestResolveListenAddrHandlesIPv4AndIPv6(t *testing.T) {
	cases := []struct {
		bindHost string
		port     string
		want     string
	}{
		{"0.0.0.0", "8000", "0.0.0.0:8000"},
		{"::1", "9090", "[::1]:9090"},
		{"[::1]", "9090", "[::1]:9090"},
		{"::", "8000", "[::]:8000"},
	}
	for _, tc := range cases {
		if got := resolveListenAddr(tc.bindHost, tc.port); got != tc.want {
			t.Fatalf("resolveListenAddr(%q, %q) = %q, want %q", tc.bindHost, tc.port, got, tc.want)
		}
	}
}

func TestResolveHealthcheckURL(t *testing.T) {
	t.Run("default_port_and_wildcard_bind_host", func(t *testing.T) {
		t.Setenv("PORT", "")
		t.Setenv("BIND_HOST", "0.0.0.0")
		got, err := resolveHealthcheckURL("")
		if err != nil {
			t.Fatalf("resolveHealthcheckURL: %v", err)
		}
		if got != "http://127.0.0.1:8000/health" {
			t.Fatalf("url = %q, want http://127.0.0.1:8000/health", got)
		}
	})

	t.Run("ipv6_wildcard_and_bracketed_loopback", func(t *testing.T) {
		t.Setenv("PORT", "9090")
		t.Setenv("BIND_HOST", "::")
		got, err := resolveHealthcheckURL("")
		if err != nil || got != "http://[::1]:9090/health" {
			t.Fatalf("ipv6 wildcard = (%q, %v), want http://[::1]:9090/health", got, err)
		}
		t.Setenv("BIND_HOST", "[::1]")
		got, err = resolveHealthcheckURL("")
		if err != nil || got != "http://[::1]:9090/health" {
			t.Fatalf("bracketed ipv6 = (%q, %v), want http://[::1]:9090/health", got, err)
		}
	})

	t.Run("invalid_port_and_bind_host", func(t *testing.T) {
		t.Setenv("PORT", "70000")
		if _, err := resolveHealthcheckURL(""); err == nil {
			t.Fatal("expected error for out-of-range PORT")
		}
		t.Setenv("PORT", "8000")
		t.Setenv("BIND_HOST", "127.0.0.1/evil")
		if _, err := resolveHealthcheckURL(""); err == nil {
			t.Fatal("expected error for malformed BIND_HOST")
		}
	})

	t.Run("explicit_override_valid_and_invalid", func(t *testing.T) {
		got, err := resolveHealthcheckURL("http://127.0.0.1:8123/health")
		if err != nil || got != "http://127.0.0.1:8123/health" {
			t.Fatalf("override = (%q, %v)", got, err)
		}
		for _, bad := range []string{
			"file:///etc/passwd",
			"http://:8000/health",
			"http://user:pass@127.0.0.1:8000/health",
		} {
			if _, err := resolveHealthcheckURL(bad); err == nil {
				t.Fatalf("expected error for invalid probe url %q", bad)
			}
		}
	})
}

func TestRunHealthcheckStatusAndTimeout(t *testing.T) {
	t.Run("ok_200_drains_and_closes_body", func(t *testing.T) {
		body := &trackingHealthBody{reader: bytes.NewReader([]byte(`{"status":"ok"}`))}
		client := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
			}),
		}
		if err := runHealthcheck(context.Background(), "http://127.0.0.1:8000/health", client); err != nil {
			t.Fatalf("runHealthcheck 200 failed: %v", err)
		}
		if !body.readClosed {
			t.Fatal("expected healthcheck response body to be closed")
		}
		if body.bytesRead != int64(len(`{"status":"ok"}`)) {
			t.Fatalf("bytesRead = %d, want full body drained", body.bytesRead)
		}
	})

	t.Run("503_returns_error_without_body_leak", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("internal-secret-body"))
		}))
		defer srv.Close()

		err := runHealthcheck(context.Background(), srv.URL, nil)
		if err == nil {
			t.Fatal("expected error for 503 response")
		}
		if strings.Contains(err.Error(), "internal-secret-body") {
			t.Fatalf("error leaked response body: %v", err)
		}
	})

	t.Run("redirect_not_followed", func(t *testing.T) {
		targetHit := false
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer redirector.Close()

		if err := runHealthcheck(context.Background(), redirector.URL, nil); err == nil {
			t.Fatal("expected 302 redirect to fail healthcheck")
		}
		if targetHit {
			t.Fatal("healthcheck should not follow redirects")
		}
	})

	t.Run("canceled_context_fails_fast", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := runHealthcheck(ctx, "http://127.0.0.1:1/health", nil); err == nil {
			t.Fatal("expected canceled context to fail")
		}
	})
}

func TestCORSPreflightIncludesStandardResponseHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.HeadersMiddleware(buildinfo.Info{Version: "test"}, testMainModelID))
	r.Use(middleware.CORSFromEnv())
	r.POST("/v1/embeddings", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodOptions, "/v1/embeddings", http.NoBody)
	req.Header.Set("Origin", "https://example.test")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", w.Code)
	}
	if !strings.HasPrefix(w.Header().Get("Server"), "fd/") {
		t.Fatalf("Server = %q, want fd/ prefix", w.Header().Get("Server"))
	}
	if w.Header().Get("X-Request-Id") == "" {
		t.Fatal("missing X-Request-Id on OPTIONS preflight")
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Methods"); got == "" {
		t.Fatal("missing Access-Control-Allow-Methods on OPTIONS preflight")
	}
}

func TestTEICapabilitiesAutoDiscovery(t *testing.T) {
	var calls atomic.Int32
	caps := newTEICapabilities(0, 30*time.Second, func(_ context.Context) (embed.TEIInfo, error) {
		calls.Add(1)
		return embed.TEIInfo{
			MaxBatchRequests:   4,
			MaxClientBatchSize: 32,
			MaxBatchTokens:     8192,
			MaxInputLength:     2048,
			Device:             " cuda ",
		}, nil
	}, nil)

	if got := caps.EffectiveSubBatchSize(); got != 32 {
		t.Fatalf("before refresh EffectiveSubBatchSize = %d, want 32", got)
	}
	if !caps.Refresh(context.Background()) {
		t.Fatal("expected Refresh to succeed")
	}
	if !caps.Refresh(context.Background()) || calls.Load() != 1 {
		t.Fatalf("expected second Refresh to be cached no-op; calls=%d", calls.Load())
	}
	if got := caps.EffectiveSubBatchSize(); got != 4 {
		t.Fatalf("after refresh EffectiveSubBatchSize = %d, want 4", got)
	}

	base := &handlers.RuntimeHealth{Backend: "tei", Model: testMainModelID, Dimensions: 1024, ProductionDefault: true}
	rt := caps.RuntimeHealth(base)
	if base.MaxBatchRequests != 0 || base.MaxInputLengthTokens != 0 || base.Device != "" {
		t.Fatal("RuntimeHealth must not mutate base struct")
	}
	want := handlers.RuntimeHealth{
		Backend:                "tei",
		Model:                  testMainModelID,
		Dimensions:             1024,
		ProductionDefault:      true,
		MaxBatchRequests:       4,
		MaxClientBatchSize:     32,
		MaxBatchTokens:         8192,
		MaxInputLengthTokens:   2048,
		Device:                 "cuda",
		RecommendedBatchSize:   4,
		UpstreamTimeoutSeconds: 30,
	}
	if *rt != want {
		t.Fatalf("RuntimeHealth = %+v, want %+v", *rt, want)
	}
}

func TestTEICapabilitiesOverrideAndEnvClamping(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"8", 8},
		{"99", 32},
		{"-5", 0},
	} {
		t.Setenv("FD_TEI_SUB_BATCH_SIZE", tc.raw)
		if got := teiSubBatchSizeFromEnv(); got != tc.want {
			t.Fatalf("teiSubBatchSizeFromEnv(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	caps := newTEICapabilities(8, 45*time.Second, func(_ context.Context) (embed.TEIInfo, error) {
		return embed.TEIInfo{MaxBatchRequests: 4, MaxClientBatchSize: 16}, nil
	}, nil)
	caps.Refresh(context.Background())
	if got := caps.EffectiveSubBatchSize(); got != 8 {
		t.Fatalf("explicit override EffectiveSubBatchSize = %d, want 8", got)
	}
	base := &handlers.RuntimeHealth{Backend: "tei", MaxInputLengthTokens: 4096, Device: "cpu"}
	rt := caps.RuntimeHealth(base)
	if base.MaxInputLengthTokens != 4096 || base.Device != "cpu" {
		t.Fatal("RuntimeHealth must not mutate base struct")
	}
	if rt.RecommendedBatchSize != 8 || rt.UpstreamTimeoutSeconds != 45 || rt.MaxClientBatchSize != 16 || rt.MaxInputLengthTokens != 4096 || rt.Device != "cpu" {
		t.Fatalf("unexpected RuntimeHealth with override: %+v", rt)
	}
}

func TestHealthProbeLazilyDiscoversTEIInfo(t *testing.T) {
	teiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"max_batch_requests":4,"max_client_batch_size":32,"max_batch_tokens":8192,"max_input_length":2048,"device":"cuda"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer teiServer.Close()

	state := lifecycle.NewState()
	state.MarkWarmupDone()
	teiClient := embed.NewTEIClient(teiServer.URL, testMainModelID, teiServer.Client())
	caps := newTEICapabilities(0, 30*time.Second, teiClient.FetchInfo, nil)

	_, healthHandler := newHealthHandler(healthParams{
		runtimeConfig:  &embeddingRuntimeConfig{Backend: embeddingBackendTEI},
		lifecycleState: state,
		modelID:        testMainModelID,
		teiURL:         teiServer.URL,
		httpClient:     teiServer.Client(),
		tiered:         cache.NewTieredCache(cache.NewLocalCache(10, time.Minute), nil, time.Minute),
		teiCaps:        caps,
		logger:         slog.New(slog.DiscardHandler),
	})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/health", healthHandler)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp handlers.DeepHealthResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if resp.Device != "cuda" {
		t.Fatalf("top-level device = %q, want cuda", resp.Device)
	}
	if resp.Runtime == nil || resp.Runtime.MaxBatchRequests != 4 || resp.Runtime.RecommendedBatchSize != 4 || resp.Runtime.MaxBatchTokens != 8192 || resp.Runtime.MaxInputLengthTokens != 2048 || resp.Runtime.Device != "cuda" {
		t.Fatalf("expected lazily discovered runtime capabilities in /health, got %+v", resp.Runtime)
	}
}

func TestTEICapabilitiesTryRefreshNonBlockingAndCooldown(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	caps := newTEICapabilities(0, 30*time.Second, func(_ context.Context) (embed.TEIInfo, error) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-release
			return embed.TEIInfo{}, errors.New("temporary /info error")
		}
		return embed.TEIInfo{MaxBatchRequests: 4, MaxClientBatchSize: 32}, nil
	}, nil)
	caps.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	done := make(chan bool, 1)
	go func() { done <- caps.Refresh(context.Background()) }()
	<-started

	// TryRefresh must return immediately while Refresh holds the lock.
	if caps.TryRefresh(context.Background()) {
		t.Fatal("TryRefresh should return false while another Refresh is in flight")
	}
	close(release)
	if <-done {
		t.Fatal("first Refresh should fail")
	}

	// Within cooldown, TryRefresh must not hammer TEI /info.
	if caps.TryRefresh(context.Background()) || calls.Load() != 1 {
		t.Fatalf("expected cooldown to skip fetch; calls=%d", calls.Load())
	}

	// After cooldown elapses, TryRefresh succeeds.
	nowMu.Lock()
	now = now.Add(teiInfoFailureCooldown + time.Second)
	nowMu.Unlock()
	if !caps.TryRefresh(context.Background()) || calls.Load() != 2 {
		t.Fatalf("expected refresh after cooldown to succeed; calls=%d", calls.Load())
	}
	if got := caps.EffectiveSubBatchSize(); got != 4 {
		t.Fatalf("EffectiveSubBatchSize = %d, want 4", got)
	}
}

func TestNewHTTPServerWithTEITimeoutExpandsDefaultWriteDeadline(t *testing.T) {
	t.Setenv("FD_HTTP_READ_TIMEOUT", "")
	t.Setenv("FD_HTTP_WRITE_TIMEOUT", "")
	t.Setenv("FD_HTTP_IDLE_TIMEOUT", "")

	srvDefault := newHTTPServerWithTEITimeout(":8000", http.NewServeMux(), 30*time.Second, nil)
	if srvDefault.WriteTimeout != 165*time.Second {
		t.Fatalf("default WriteTimeout = %s, want 165s", srvDefault.WriteTimeout)
	}

	srvLongTEI := newHTTPServerWithTEITimeout(":8000", http.NewServeMux(), 180*time.Second, nil)
	if srvLongTEI.WriteTimeout != 225*time.Second {
		t.Fatalf("WriteTimeout with 180s TEI timeout = %s, want 225s (35s+180s+10s)", srvLongTEI.WriteTimeout)
	}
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

type shutdownTestEmbedder struct {
	started chan struct{}
	release chan struct{}
	done    chan struct{}
	block   bool
	ignore  bool
}

func (e *shutdownTestEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if e.started != nil {
		select {
		case <-e.started:
		default:
			close(e.started)
		}
	}
	if e.done != nil {
		defer close(e.done)
	}
	if e.block {
		if e.ignore {
			<-e.release
		} else {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-e.release:
			}
		}
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{1}
	}
	return out, nil
}

func newTestQueueEngine(t *testing.T, emb embed.Embedder, shutdownTimeout time.Duration, logBuf io.Writer) (engine *gin.Engine, stop func()) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	state := lifecycle.NewState()
	state.MarkWarmupDone()
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	stop = mountQueueRoutes(r, queueRoutesConfig{
		queueLimits: queueLimits{
			queueCap:         8,
			resultMaxBytes:   1 << 20,
			resultMaxEntries: 16,
			batchMaxSize:     4,
			batchWindow:      5 * time.Millisecond,
		},
		modelID:         "test-model",
		embeddingClient: emb,
		lifecycleState:  state,
		userRateLimit:   func(c *gin.Context) { c.Next() },
		shutdownTimeout: shutdownTimeout,
		logger:          logger,
	})
	return r, stop
}

func submitQueueTestRequest(t *testing.T, r *gin.Engine) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/queue", strings.NewReader(`{"input":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST /v1/queue status = %d body=%s, want 202", w.Code, w.Body.String())
	}
}

func TestResolveQueueShutdownTimeout(t *testing.T) {
	if got := resolveQueueShutdownTimeout(0); got != defaultTEITimeout {
		t.Fatalf("resolveQueueShutdownTimeout(0) = %s, want %s", got, defaultTEITimeout)
	}
	if got := resolveQueueShutdownTimeout(-time.Second); got != defaultTEITimeout {
		t.Fatalf("resolveQueueShutdownTimeout(-1s) = %s, want %s", got, defaultTEITimeout)
	}
	if got := resolveQueueShutdownTimeout(45 * time.Second); got != 45*time.Second {
		t.Fatalf("resolveQueueShutdownTimeout(45s) = %s, want 45s", got)
	}
}

func TestMountQueueRoutesShutdownWaitsAndLogsConfiguredTimeout(t *testing.T) {
	emb := &shutdownTestEmbedder{
		started: make(chan struct{}),
		release: make(chan struct{}),
		done:    make(chan struct{}),
		block:   true,
		ignore:  true,
	}
	var logBuf syncLogBuffer
	r, stop := newTestQueueEngine(t, emb, 60*time.Millisecond, &logBuf)
	submitQueueTestRequest(t, r)

	<-emb.started
	start := time.Now()
	stop()
	elapsed := time.Since(start)
	close(emb.release)
	<-emb.done

	if elapsed < 50*time.Millisecond {
		t.Fatalf("stop returned after %s, expected to wait for ~60ms shutdownTimeout", elapsed)
	}
	if !strings.Contains(logBuf.String(), "60ms") {
		t.Fatalf("expected timeout warning to include configured timeout 60ms, got log: %s", logBuf.String())
	}
}

func TestMountQueueRoutesShutdownDrainsWithinTimeout(t *testing.T) {
	emb := &shutdownTestEmbedder{
		started: make(chan struct{}),
		release: make(chan struct{}),
		done:    make(chan struct{}),
		block:   true,
		ignore:  false,
	}
	var logBuf syncLogBuffer
	r, stop := newTestQueueEngine(t, emb, 500*time.Millisecond, &logBuf)
	submitQueueTestRequest(t, r)

	<-emb.started
	stop()
	<-emb.done

	if strings.Contains(logBuf.String(), "did not stop within shutdown timeout") {
		t.Fatalf("unexpected shutdown timeout warning: %s", logBuf.String())
	}
}

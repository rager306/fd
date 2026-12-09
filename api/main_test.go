package main

import (
	"bytes"
	"context"
	"errors"
	"fd-api/cache"
	"fd-api/handlers"
	"fd-api/internal/envutil"
	"fd-api/lifecycle"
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

func TestStartModelWarmupMarksStateReady(t *testing.T) {
	state := lifecycle.NewState()
	model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		return [][]float32{{1}}, nil
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	startModelWarmup(logger, state, model, time.Second)
	waitForCondition(t, state.IsReady)
}

func TestStartModelWarmupStoresError(t *testing.T) {
	state := lifecycle.NewState()
	boom := errors.New("boom")
	model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		return nil, boom
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	startModelWarmup(logger, state, model, time.Second)
	waitForCondition(t, func() bool {
		return errors.Is(state.LastError(), boom)
	})
	if state.IsReady() {
		t.Fatal("state should not be ready after warmup failure")
	}
}

func TestStartModelWarmupRetriesAndMarksReady(t *testing.T) {
	state := lifecycle.NewState()
	boom := errors.New("boom")
	var attempts atomic.Int32
	model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		if attempts.Add(1) == 1 {
			return nil, boom
		}
		return [][]float32{{1}}, nil
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	startModelWarmupWithPolicy(logger, state, model, time.Second, warmupRetryPolicy{
		maxAttempts: 3,
		backoff:     func(int) time.Duration { return 0 },
	})

	waitForCondition(t, state.IsReady)
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	if err := state.LastError(); err != nil {
		t.Fatalf("LastError after successful retry = %v, want nil", err)
	}
}

func TestStartModelWarmupRecordsTerminalErrorAfterMaxAttempts(t *testing.T) {
	state := lifecycle.NewState()
	boom := errors.New("boom")
	var attempts atomic.Int32
	model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		attempts.Add(1)
		return nil, boom
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	startModelWarmupWithPolicy(logger, state, model, time.Second, warmupRetryPolicy{
		maxAttempts: 3,
		backoff:     func(int) time.Duration { return 0 },
	})

	waitForCondition(t, func() bool { return attempts.Load() == 3 })
	if !errors.Is(state.LastError(), boom) {
		t.Fatalf("LastError = %v, want boom", state.LastError())
	}
	if state.IsReady() {
		t.Fatal("state should not be ready after terminal warmup failure")
	}
}

func TestReportHTTPServerErrorIgnoresWrappedServerClosed(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	shutdownCh := make(chan os.Signal, 1)

	reportHTTPServerError(logger, "127.0.0.1:0", func() error {
		return fmt.Errorf("wrapped: %w", http.ErrServerClosed)
	}, shutdownCh)

	select {
	case sig := <-shutdownCh:
		t.Fatalf("unexpected shutdown signal for ErrServerClosed: %v", sig)
	default:
	}
}

func TestReportHTTPServerErrorSignalsFatalError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	shutdownCh := make(chan os.Signal, 1)
	boom := errors.New("accept failed")

	reportHTTPServerError(logger, "127.0.0.1:0", func() error { return boom }, shutdownCh)

	select {
	case sig := <-shutdownCh:
		serverSig, ok := sig.(serverErrorSignal)
		if !ok {
			t.Fatalf("signal type = %T, want serverErrorSignal", sig)
		}
		if !errors.Is(serverSig.err, boom) {
			t.Fatalf("signal error = %v, want %v", serverSig.err, boom)
		}
		if got := sig.String(); got != "server_error" {
			t.Fatalf("signal string = %q, want server_error", got)
		}
	default:
		t.Fatal("expected fatal listener error to trigger shutdown signal")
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

	const (
		embeddingsHandlerBudget = 30 * time.Second
		batchHandlerBudget      = 120 * time.Second
	)
	srv := newHTTPServer("127.0.0.1:8000", http.NewServeMux())
	if srv.ReadTimeout <= embeddingsHandlerBudget {
		t.Fatalf("ReadTimeout = %s, want > embeddings handler budget %s", srv.ReadTimeout, embeddingsHandlerBudget)
	}
	// Go starts the write deadline after the headers are read, so it must cover a
	// full body read on top of the 120s batch handler budget; otherwise a slow
	// batch or body read eats the handler's time.
	if srv.WriteTimeout < srv.ReadTimeout+batchHandlerBudget {
		t.Fatalf("WriteTimeout = %s, want >= ReadTimeout %s + batch handler budget %s", srv.WriteTimeout, srv.ReadTimeout, batchHandlerBudget)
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

func TestWarmupRetryPolicyFromEnvDefaultsTo5(t *testing.T) {
	policy := warmupRetryPolicyFromEnv()
	if policy.maxAttempts != 5 {
		t.Fatalf("maxAttempts = %d, want 5", policy.maxAttempts)
	}
	if policy.backoff(1) != 5*time.Second {
		t.Fatalf("backoff(1) = %s, want 5s", policy.backoff(1))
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

func TestEmbeddingsHandlerKeeps30sDeadlineIndependentOfWriteTimeout(t *testing.T) {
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
	if obs.remaining > 30*time.Second+500*time.Millisecond || obs.remaining < 25*time.Second {
		t.Fatalf("/v1/embeddings remaining deadline = %s, want ~30s independent of 165s WriteTimeout", obs.remaining)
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

	t.Run("custom_port_and_ipv6_loopback", func(t *testing.T) {
		t.Setenv("PORT", "9090")
		t.Setenv("BIND_HOST", "::1")
		got, err := resolveHealthcheckURL("")
		if err != nil {
			t.Fatalf("resolveHealthcheckURL: %v", err)
		}
		if got != "http://[::1]:9090/health" {
			t.Fatalf("url = %q, want http://[::1]:9090/health", got)
		}
	})

	t.Run("invalid_port", func(t *testing.T) {
		t.Setenv("PORT", "70000")
		if _, err := resolveHealthcheckURL(""); err == nil {
			t.Fatal("expected error for out-of-range PORT")
		}
	})

	t.Run("explicit_override_valid_and_invalid", func(t *testing.T) {
		got, err := resolveHealthcheckURL("http://127.0.0.1:8123/health")
		if err != nil || got != "http://127.0.0.1:8123/health" {
			t.Fatalf("override = (%q, %v)", got, err)
		}
		if _, err := resolveHealthcheckURL("file:///etc/passwd"); err == nil {
			t.Fatal("expected error for non-http scheme")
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

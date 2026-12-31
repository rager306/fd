// Package main starts the fd embedding service: loads TEI runtime config and serves /v1/embeddings + observability endpoints on the configured port.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fd-api/batch"
	"fd-api/buildinfo"
	"fd-api/cache"
	"fd-api/embed"
	"fd-api/handlers"
	"fd-api/internal/embedkit"
	"fd-api/internal/envutil"
	"fd-api/lifecycle"
	"fd-api/middleware"
	"fd-api/observability"
	"fd-api/queue"

	"github.com/gin-gonic/gin"
)

// Version is injected by release builds with -ldflags "-X main.Version=...".
var Version = buildinfo.DefaultVersion

// BuildHash is injected by release builds with -ldflags "-X main.BuildHash=...".
var BuildHash = buildinfo.DefaultBuildHash

// BuildDate is injected by release builds with -ldflags "-X main.BuildDate=...".
var BuildDate = buildinfo.DefaultBuildDate

func getEnv(key, defaultValue string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultValue
}

const (
	defaultValkeyHost     = "valkey:6379"
	defaultValkeyPoolSize = 50
)

func valkeyHostFromEnv() string {
	if v := strings.TrimSpace(os.Getenv("VALKEY_HOST")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("REDIS_HOST")); v != "" {
		return v
	}
	return defaultValkeyHost
}

func valkeyPoolSizeFromEnv() int {
	if strings.TrimSpace(os.Getenv("VALKEY_POOL_SIZE")) != "" {
		return envutil.Int("VALKEY_POOL_SIZE", defaultValkeyPoolSize)
	}
	return envutil.Int("REDIS_POOL_SIZE", defaultValkeyPoolSize)
}

func configureTrustedProxies(r *gin.Engine) {
	// Fail closed for client identity: without an explicit trusted-proxy
	// policy, Gin must not trust spoofable X-Forwarded-For headers for
	// ClientIP(). This keeps rate limiting keyed to the direct peer by default.
	if err := r.SetTrustedProxies(nil); err != nil {
		panic("configure trusted proxies: " + err.Error())
	}
}

func getLogLevel(value string) slog.Level {
	switch strings.ToLower(value) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

type embeddingBackend string

const embeddingBackendTEI embeddingBackend = "tei"

type embeddingRuntimeConfig struct {
	Backend embeddingBackend
}

// Health returns safe runtime metadata for the active TEI backend.
// TEI returns backend, model, fixed dimensions, production-default flag,
// and cache namespace — no internal URLs, paths, or secrets.
func (c *embeddingRuntimeConfig) Health(modelID, cacheNamespace string) *handlers.RuntimeHealth {
	if c == nil || c.Backend != embeddingBackendTEI {
		return nil
	}
	return &handlers.RuntimeHealth{
		Backend:           string(c.Backend),
		Model:             modelID,
		Dimensions:        1024, // deepvk/USER-bge-m3 is 1024-dimensional
		ProductionDefault: true,
		CacheNamespace:    cacheNamespace,
	}
}

func loadEmbeddingRuntimeConfig() (*embeddingRuntimeConfig, error) {
	backend := embeddingBackend(strings.ToLower(getEnv("EMBEDDING_BACKEND", string(embeddingBackendTEI))))
	if backend == "" {
		backend = embeddingBackendTEI
	}
	if backend != embeddingBackendTEI {
		return nil, fmt.Errorf("EMBEDDING_BACKEND=%q is not supported; fd currently supports TEI only", backend)
	}
	return &embeddingRuntimeConfig{Backend: embeddingBackendTEI}, nil
}

func loadStartupEmbeddingConfig() (*embeddingRuntimeConfig, embed.TEIClientOptions, error) {
	runtimeConfig, err := loadEmbeddingRuntimeConfig()
	if err != nil {
		return nil, embed.TEIClientOptions{}, err
	}
	policy, err := teiClientOptionsFromEnv()
	if err != nil {
		return nil, embed.TEIClientOptions{}, fmt.Errorf("tei client policy: %w", err)
	}
	return runtimeConfig, policy, nil
}

func configureGinMode() {
	if os.Getenv("GIN_MODE") == "release" {
		gin.SetMode(gin.ReleaseMode)
	}
}

// defaultWarmupTimeout is the minimum warmup budget; FD_TEI_TIMEOUT is used
// when it is larger via warmupTimeoutForTEI.
const defaultWarmupTimeout = 5 * time.Second

func closeResource(name string, resource interface{ Close() error }, logger *slog.Logger) {
	if resource == nil {
		return
	}
	if err := resource.Close(); err != nil {
		logger.Warn(name+" close failed", "error", err)
	}
}

func reportHTTPServerError(logger *slog.Logger, addr string, listen func() error, errCh chan<- error) {
	logger.Info("listening", "addr", addr)
	if err := listen(); err != nil {
		if errors.Is(err, http.ErrServerClosed) {
			return
		}
		logger.Error("server error", "error", err)
		select {
		case errCh <- err:
		default:
			logger.Error("server error shutdown signal dropped", "error", err)
		}
	}
}

const shutdownSignalServerError = "server_error"

func awaitShutdownTrigger(sigCh <-chan os.Signal, serverErrCh <-chan error) (signalName string, listenErr error) {
	select {
	case sig, ok := <-sigCh:
		if !ok || sig == nil {
			return "signal_closed", nil
		}
		return sig.String(), nil
	case err, ok := <-serverErrCh:
		if !ok || err == nil {
			return shutdownSignalServerError, nil
		}
		return shutdownSignalServerError, fmt.Errorf("http server listen failed: %w", err)
	}
}

// HTTP server deadlines. Single-request /v1/embeddings calls use the
// configured TEI timeout (default 120s) as their handler budget (behind
// http.Client.Timeout), and /embeddings/batch and /v1/batch use at least the
// same 120s budget. Go starts the read deadline when the connection is
// accepted and the write deadline after the request headers are read, so the
// write deadline must cover a slow body read plus the longest handler budget:
//
//	read  = 35s request-body deadline
//	write = read 35s (headers+body) + handler 120s + 10s response margin = 165s
//	idle  = 75s keep-alive reuse
//
// ReadHeaderTimeout stays at 10s: request bodies are small (S01 caps at 10MB),
// and slow header writers must not hold a connection open (gosec G112).
const (
	defaultHTTPReadTimeout        = 35 * time.Second
	defaultHTTPWriteTimeout       = 165 * time.Second
	defaultHTTPIdleTimeout        = 75 * time.Second
	defaultHTTPReadHeaderTimeout  = 10 * time.Second
	defaultHTTPWriteMargin        = 10 * time.Second
	defaultBatchHandlerTimeout    = 120 * time.Second
	defaultTEITimeout             = 120 * time.Second
	defaultTEIMaxConcurrency      = 1
	maxTEIConcurrency             = 32
	defaultTEISubBatchSize        = 32
	teiInfoFailureCooldown        = 5 * time.Second
	defaultHealthcheckTimeout     = 2 * time.Second
	maxTEIHealthDrainBytes        = 64 << 10
	maxLocalHealthcheckDrainBytes = 64 << 10
	defaultBatchStorageDir        = "/var/lib/fd/batches"
	defaultBatchIOTimeout         = 10 * time.Minute
)

func teiSubBatchSizeFromEnv() int {
	v := envutil.Int("FD_TEI_SUB_BATCH_SIZE", 0)
	if v < 0 {
		return 0
	}
	if v > defaultTEISubBatchSize {
		return defaultTEISubBatchSize
	}
	return v
}

// teiMaxConcurrencyFromEnv bounds simultaneous fd_api -> fd_tei embedding
// calls. CPU Candle inference degrades sharply under concurrent requests, so
// the default is intentionally one call; excess callers wait in the embedder.
func teiMaxConcurrencyFromEnv() int {
	n := envutil.PositiveInt("FD_TEI_MAX_CONCURRENCY", defaultTEIMaxConcurrency)
	if n > maxTEIConcurrency {
		return maxTEIConcurrency
	}
	return n
}

// teiClientOptionsFromEnv loads the validated TEI retry and circuit-breaker
// policy. Unset variables use the client defaults; configured values must be
// strictly positive.
func teiClientOptionsFromEnv() (embed.TEIClientOptions, error) {
	retryAttempts, err := envutil.RequiredPositiveInt("FD_TEI_RETRY_ATTEMPTS", embed.DefaultTEIRetryMaxAttempts)
	if err != nil {
		return embed.TEIClientOptions{}, err
	}
	retryBackoff, err := envutil.RequiredPositiveDuration("FD_TEI_RETRY_BACKOFF", embed.DefaultTEIRetryBaseBackoff)
	if err != nil {
		return embed.TEIClientOptions{}, err
	}
	circuitThreshold, err := envutil.RequiredPositiveInt("FD_TEI_CIRCUIT_THRESHOLD", embed.DefaultTEICircuitFailureThreshold)
	if err != nil {
		return embed.TEIClientOptions{}, err
	}
	circuitCooldown, err := envutil.RequiredPositiveDuration("FD_TEI_CIRCUIT_COOLDOWN", embed.DefaultTEICircuitCooldown)
	if err != nil {
		return embed.TEIClientOptions{}, err
	}
	return embed.TEIClientOptions{
		RetryMaxAttempts:        retryAttempts,
		RetryBaseBackoff:        retryBackoff,
		CircuitFailureThreshold: circuitThreshold,
		CircuitCooldown:         circuitCooldown,
	}, nil
}

type teiCapabilities struct {
	configuredSubBatch int
	upstreamTimeout    time.Duration
	fetchFn            func(context.Context) (embed.TEIInfo, error)
	now                func() time.Time
	logger             *slog.Logger

	refreshMu    sync.Mutex
	lastFailedAt time.Time
	info         atomic.Pointer[embed.TEIInfo]
}

func newTEICapabilities(
	configuredSubBatch int,
	upstreamTimeout time.Duration,
	fetchFn func(context.Context) (embed.TEIInfo, error),
	logger *slog.Logger,
) *teiCapabilities {
	if upstreamTimeout <= 0 {
		upstreamTimeout = defaultTEITimeout
	}
	if configuredSubBatch < 0 {
		configuredSubBatch = 0
	} else if configuredSubBatch > defaultTEISubBatchSize {
		configuredSubBatch = defaultTEISubBatchSize
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &teiCapabilities{
		configuredSubBatch: configuredSubBatch,
		upstreamTimeout:    upstreamTimeout,
		fetchFn:            fetchFn,
		now:                time.Now,
		logger:             logger,
	}
}

func (c *teiCapabilities) HasInfo() bool {
	return c != nil && c.info.Load() != nil
}

func (c *teiCapabilities) Refresh(ctx context.Context) bool {
	if c == nil || c.fetchFn == nil {
		return false
	}
	if c.info.Load() != nil {
		return true
	}
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	return c.refreshLocked(ctx)
}

// TryRefresh attempts capability discovery without blocking if another
// refresh is already in flight or if a recent attempt failed within the
// cooldown window. Safe for latency-bounded /health probes.
func (c *teiCapabilities) TryRefresh(ctx context.Context) bool {
	if c == nil || c.fetchFn == nil {
		return false
	}
	if c.info.Load() != nil {
		return true
	}
	if !c.refreshMu.TryLock() {
		return false
	}
	defer c.refreshMu.Unlock()
	return c.refreshLocked(ctx)
}

func (c *teiCapabilities) refreshLocked(ctx context.Context) bool {
	if c.info.Load() != nil {
		return true
	}
	now := c.now()
	if !c.lastFailedAt.IsZero() && now.Sub(c.lastFailedAt) < teiInfoFailureCooldown {
		return false
	}
	info, err := c.fetchFn(ctx)
	if err != nil {
		c.lastFailedAt = c.now()
		c.logger.Debug("tei capabilities discovery skipped", "error", err)
		return false
	}
	c.lastFailedAt = time.Time{}
	c.info.Store(&info)
	c.logger.Info("tei capabilities discovered",
		"max_batch_requests", info.MaxBatchRequests,
		"max_client_batch_size", info.MaxClientBatchSize,
		"max_batch_tokens", info.MaxBatchTokens,
		"effective_sub_batch_size", c.subBatchSizeForInfo(&info),
	)
	return true
}

func (c *teiCapabilities) EffectiveSubBatchSize() int {
	if c == nil {
		return defaultTEISubBatchSize
	}
	return c.subBatchSizeForInfo(c.info.Load())
}

func (c *teiCapabilities) subBatchSizeForInfo(info *embed.TEIInfo) int {
	clientCap := defaultTEISubBatchSize
	if info != nil && info.MaxClientBatchSize > 0 && info.MaxClientBatchSize < clientCap {
		clientCap = info.MaxClientBatchSize
	}
	if c.configuredSubBatch > 0 {
		return min(c.configuredSubBatch, clientCap)
	}
	if info != nil && info.MaxBatchRequests > 0 {
		return min(info.MaxBatchRequests, clientCap)
	}
	return clientCap
}

func (c *teiCapabilities) RuntimeHealth(base *handlers.RuntimeHealth) *handlers.RuntimeHealth {
	if base == nil {
		return nil
	}
	out := *base
	if c == nil {
		return &out
	}
	info := c.info.Load()
	out.MaxClientBatchSize = defaultTEISubBatchSize
	out.RecommendedBatchSize = c.subBatchSizeForInfo(info)
	timeoutSec := int(c.upstreamTimeout / time.Second)
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	out.UpstreamTimeoutSeconds = timeoutSec
	if info != nil {
		if info.MaxBatchRequests > 0 {
			out.MaxBatchRequests = info.MaxBatchRequests
		}
		if info.MaxClientBatchSize > 0 {
			out.MaxClientBatchSize = info.MaxClientBatchSize
		}
		if info.MaxBatchTokens > 0 {
			out.MaxBatchTokens = info.MaxBatchTokens
		}
		if info.MaxInputLength > 0 {
			out.MaxInputLengthTokens = info.MaxInputLength
		}
		if device := strings.TrimSpace(info.Device); device != "" {
			out.Device = device
		}
	}
	return &out
}

// positiveDurationFromEnv returns a positive Go duration from the environment,
// or fallback when the value is unset, malformed, zero, or negative, so a bad
// override cannot disable a server deadline.
func positiveDurationFromEnv(key string, fallback time.Duration) time.Duration {
	if d := envutil.DurationOrDefault(key, fallback); d > 0 {
		return d
	}
	return fallback
}

func warmupTimeoutForTEI(teiTimeout time.Duration) time.Duration {
	if teiTimeout > defaultWarmupTimeout {
		return teiTimeout
	}
	return defaultWarmupTimeout
}

// newHTTPServer builds the public HTTP server with bounded read, write, and
// idle deadlines.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return newHTTPServerWithTEITimeout(addr, handler, defaultTEITimeout, nil)
}

func newHTTPServerWithTEITimeout(addr string, handler http.Handler, teiTimeout time.Duration, logger *slog.Logger) *http.Server {
	readTimeout := positiveDurationFromEnv("FD_HTTP_READ_TIMEOUT", defaultHTTPReadTimeout)
	handlerBudget := max(defaultBatchHandlerTimeout, teiTimeout)
	defaultWrite := max(defaultHTTPWriteTimeout, readTimeout+handlerBudget+defaultHTTPWriteMargin)
	writeTimeout := positiveDurationFromEnv("FD_HTTP_WRITE_TIMEOUT", defaultWrite)
	if logger != nil && writeTimeout < readTimeout+handlerBudget {
		logger.Warn("FD_HTTP_WRITE_TIMEOUT is shorter than read+handler budget; requests may abort before 504 timeout response",
			"write_timeout", writeTimeout.String(),
			"read_timeout", readTimeout.String(),
			"handler_budget", handlerBudget.String(),
		)
	}
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: defaultHTTPReadHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       positiveDurationFromEnv("FD_HTTP_IDLE_TIMEOUT", defaultHTTPIdleTimeout),
	}
}

// warmupRetryPolicyFromEnv builds the startup warmup retry policy from
// environment so fd-api survives a slow TEI startup (CPU BERT load ~15-20s)
// without operator intervention.
//
// Env knobs (all safe to leave unset):
//
//	FD_WARMUP_START_MAX_ATTEMPTS  default 5   (>=1, clamped)
//	FD_WARMUP_START_BACKOFF_SEC   default 5   (>=0, 0 disables backoff)
func warmupRetryPolicyFromEnv() lifecycle.WarmupRetryPolicy {
	maxAttempts := envutil.Int("FD_WARMUP_START_MAX_ATTEMPTS", 5)
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	backoffSeconds := envutil.Int("FD_WARMUP_START_BACKOFF_SEC", 5)
	backoff := time.Duration(backoffSeconds) * time.Second
	return lifecycle.WarmupRetryPolicy{
		MaxAttempts: maxAttempts,
		Backoff:     func(int) time.Duration { return backoff },
	}
}

// healthParams groups the inputs needed to build the deep /health handler.
type healthParams struct {
	runtimeConfig       *embeddingRuntimeConfig
	lifecycleState      *lifecycle.State
	modelID             string
	teiURL              string
	valkeyNamespace     string
	httpClient          *http.Client
	tiered              *cache.TieredCache
	maxInFlightCapacity int64
	teiCaps             *teiCapabilities
	logger              *slog.Logger
}

// newHealthHandler builds the /health handler and its runtime metadata block.
// Dependency probes are cheap reachability checks: they never run inference.
func newHealthHandler(p healthParams) (*handlers.RuntimeHealth, gin.HandlerFunc) {
	baseRuntimeHealth := p.runtimeConfig.Health(p.modelID, p.valkeyNamespace)
	teiHealthURL := strings.TrimRight(p.teiURL, "/") + "/health"
	var runtimeProvider func() *handlers.RuntimeHealth
	if p.teiCaps != nil && baseRuntimeHealth != nil {
		runtimeProvider = func() *handlers.RuntimeHealth {
			return p.teiCaps.RuntimeHealth(baseRuntimeHealth)
		}
	}
	handler := handlers.NewHealthHandlerWithOptions(baseRuntimeHealth, p.lifecycleState, handlers.HealthOptions{
		InFlightCapacity: &p.maxInFlightCapacity,
		RuntimeProvider:  runtimeProvider,
		Dependencies: &handlers.DependencyChecks{
			TEI: handlers.DependencyProbeFunc(func(ctx context.Context) handlers.DependencyStatus {
				started := time.Now()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, teiHealthURL, http.NoBody)
				if err != nil {
					return handlers.DependencyStatus{Reachable: false, LatencyMS: elapsedMS(started), Error: err.Error()}
				}
				resp, err := p.httpClient.Do(req)
				latencyMS := elapsedMS(started)
				if err != nil {
					return handlers.DependencyStatus{Reachable: false, LatencyMS: latencyMS, Error: err.Error()}
				}
				defer func() {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxTEIHealthDrainBytes))
					if closeErr := resp.Body.Close(); closeErr != nil {
						p.logger.Debug("tei health response close failed", "error", closeErr)
					}
				}()
				reachable := resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusInternalServerError
				status := handlers.DependencyStatus{Reachable: reachable, LatencyMS: latencyMS}
				if !reachable {
					status.Error = fmt.Sprintf("status %d", resp.StatusCode)
				} else if p.teiCaps != nil && !p.teiCaps.HasInfo() {
					p.teiCaps.TryRefresh(ctx)
				}
				return status
			}),
			Valkey: handlers.DependencyProbeFunc(func(ctx context.Context) handlers.DependencyStatus {
				started := time.Now()
				err := p.tiered.Ping(ctx)
				status := handlers.DependencyStatus{Reachable: err == nil, LatencyMS: elapsedMS(started), Namespace: p.valkeyNamespace}
				if err != nil {
					status.Error = err.Error()
				}
				return status
			}),
		},
		DependencyTimeout: 750 * time.Millisecond,
	})
	return baseRuntimeHealth, handler
}

// elapsedMS reports the time since started in milliseconds with microsecond
// precision, used for dependency probe latency.
func elapsedMS(started time.Time) float64 {
	return float64(time.Since(started).Microseconds()) / 1000
}

type queueLimits struct {
	queueCap         int
	resultMaxBytes   int
	resultMaxEntries int
	batchMaxSize     int
	batchWindow      time.Duration
}

type queueRoutesConfig struct {
	queueLimits
	modelID           string
	embeddingClient   embed.Embedder
	cache             embedkit.Cache
	lifecycleState    *lifecycle.State
	userRateLimit     gin.HandlerFunc
	teiSubBatchSizeFn func() int
	shutdownTimeout   time.Duration
	metrics           *observability.Metrics
	logger            *slog.Logger
}

func resolveQueueShutdownTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return defaultTEITimeout
	}
	return d
}

func queueConfigLimitsFromEnv() (queueLimits, error) {
	resultMaxBytes, err := envutil.RequiredPositiveInt("FD_QUEUE_RESULT_MAX_BYTES", queue.DefaultResultMaxBytes)
	if err != nil {
		return queueLimits{}, err
	}
	resultMaxEntries, err := envutil.RequiredPositiveInt("FD_QUEUE_RESULT_MAX_ENTRIES", queue.DefaultResultMaxEntries)
	if err != nil {
		return queueLimits{}, err
	}
	return queueLimits{
		queueCap:         envutil.PositiveInt("FD_QUEUE_MAX_SIZE", 1024),
		resultMaxBytes:   resultMaxBytes,
		resultMaxEntries: resultMaxEntries,
		batchMaxSize:     envutil.PositiveInt("FD_QUEUE_BATCH_MAX_SIZE", 32),
		batchWindow:      envutil.MillisDurationOrDefault("FD_QUEUE_BATCH_WINDOW_MS", 10*time.Millisecond),
	}, nil
}

func mountQueueRoutes(r *gin.Engine, cfg queueRoutesConfig) func() {
	queueItems := make(chan queue.Item, cfg.queueCap)
	resultStore := queue.NewResultStoreWithLimits(cfg.resultMaxBytes, cfg.resultMaxEntries)
	queueHandler := handlers.NewQueueHandler(resultStore, queueItems, cfg.modelID, cfg.logger)
	var workerObservers queue.WorkerObservers
	if cfg.metrics != nil {
		queueHandler.SetSubmitObserver(cfg.metrics.IncQueueSubmit)
		cfg.metrics.SetQueueDepthObserver(func() int { return len(queueItems) })
		workerObservers = queue.WorkerObservers{
			OnDrain:           cfg.metrics.IncQueueDrain,
			OnBatchSize:       cfg.metrics.ObserveQueueBatchSize,
			OnProcessDuration: cfg.metrics.ObserveQueueProcessDuration,
		}
	}
	r.POST(
		"/v1/queue",
		middleware.ValidateEmbeddingsRequest(),
		cfg.userRateLimit,
		middleware.LifecycleGate(cfg.lifecycleState),
		queueHandler.Submit,
	)
	r.GET("/v1/queue/:id", queueHandler.Poll)
	cfg.logger.Info("queue enabled", "capacity", cfg.queueCap, "result_max_bytes", cfg.resultMaxBytes, "result_max_entries", cfg.resultMaxEntries)

	queueCtx, queueCancel := context.WithCancel(context.Background())
	queueDone := queue.StartQueueWorker(queueCtx, resultStore, queueItems, cfg.embeddingClient, cfg.logger, queue.WorkerConfig{
		BatchMaxSize:      cfg.batchMaxSize,
		BatchWindow:       cfg.batchWindow,
		TEISubBatchSizeFn: cfg.teiSubBatchSizeFn,
		Cache:             cfg.cache,
		Observers:         workerObservers,
	})
	shutdownTimeout := resolveQueueShutdownTimeout(cfg.shutdownTimeout)
	return func() {
		queueCancel()
		timer := time.NewTimer(shutdownTimeout)
		defer timer.Stop()
		select {
		case <-queueDone:
		case <-timer.C:
			cfg.logger.Warn("queue worker did not stop within shutdown timeout", "timeout", shutdownTimeout.String())
		}
		closeResource("queue result store", resultStore, cfg.logger)
	}
}

type batchRoutesConfig struct {
	manager   *batch.Manager
	config    batch.Config
	ioTimeout time.Duration
	metrics   *observability.Metrics
	logger    *slog.Logger
}

func batchConfigFromEnv(modelID string) (batch.Config, time.Duration, error) {
	maxIngestBytes, err := envutil.OptionalPositiveInt64("FD_BATCH_MAX_INGEST_BYTES")
	if err != nil {
		return batch.Config{}, 0, err
	}
	cfg := batch.Config{
		StorageDir:          getEnv("FD_BATCH_STORAGE_DIR", defaultBatchStorageDir),
		ModelID:             modelID,
		MaxFileBytes:        envutil.Int64("FD_BATCH_MAX_FILE_BYTES", batch.DefaultMaxFileBytes),
		MaxIngestBytes:      maxIngestBytes,
		MaxStorageBytes:     envutil.Int64("FD_BATCH_MAX_STORAGE_BYTES", batch.DefaultMaxStorageBytes),
		MaxRequestsPerBatch: envutil.PositiveInt("FD_BATCH_MAX_REQUESTS", batch.DefaultMaxRequestsPerBatch),
		Retention:           positiveDurationFromEnv("FD_BATCH_RETENTION", batch.DefaultRetention),
		LocalAutoMaxTexts:   envutil.PositiveInt("FD_BATCH_LOCAL_AUTO_MAX_TEXTS", batch.DefaultLocalAutoMaxTexts),
		LocalWorkerEnabled:  envutil.BoolOrDefault("FD_BATCH_LOCAL_WORKER_ENABLED", true),
	}
	ioTimeout := positiveDurationFromEnv("FD_BATCH_IO_TIMEOUT", defaultBatchIOTimeout)
	return cfg.Normalized(), ioTimeout, nil
}

func initBatchRoutesConfig(
	modelID string,
	embeddingClient embed.Embedder,
	tiered *cache.TieredCache,
	lifecycleState *lifecycle.State,
	teiCaps *teiCapabilities,
	metrics *observability.Metrics,
	logger *slog.Logger,
) (bool, batchRoutesConfig, error) {
	if !envutil.BoolOrDefault("FD_BATCH_ENABLED", false) {
		logger.Info("persistent batch api disabled (set FD_BATCH_ENABLED=true to enable)")
		return false, batchRoutesConfig{}, nil
	}
	cfg, ioTimeout, err := batchConfigFromEnv(modelID)
	if err != nil {
		return false, batchRoutesConfig{}, fmt.Errorf("batch config invalid: %w", err)
	}
	store, err := batch.NewStoreWithQuota(cfg.StorageDir, cfg.Retention, cfg.MaxStorageBytes)
	if err != nil {
		return false, batchRoutesConfig{}, fmt.Errorf("init batch store: %w", err)
	}
	var hooks batch.MetricsHooks
	if metrics != nil {
		hooks = batch.MetricsHooks{
			OnJobState:    metrics.IncBatchJobState,
			OnChunk:       metrics.IncBatchChunk,
			OnCacheSaved:  metrics.AddBatchCacheSaved,
			OnParityCheck: metrics.IncBatchParityCheck,
		}
	}
	mgr := batch.NewManager(
		cfg,
		store,
		embeddingClient,
		tiered,
		lifecycleState.InFlightCount,
		teiCaps.EffectiveSubBatchSize,
		logger,
		hooks,
	)
	mgr.SetReadyChecker(lifecycleState.IsReady)
	return true, batchRoutesConfig{
		manager:   mgr,
		config:    cfg,
		ioTimeout: ioTimeout,
		metrics:   metrics,
		logger:    logger,
	}, nil
}

func mountBatchRoutes(r *gin.Engine, cfg batchRoutesConfig) func() {
	if cfg.manager == nil {
		return func() {}
	}
	if cfg.metrics != nil {
		cfg.metrics.SetBatchActiveJobsObserver(cfg.manager.ActiveBatchCount)
		store := cfg.manager.Store()
		cfg.metrics.SetBatchStorageObserver(func() (int64, int64) {
			return store.UsedStorageBytes(), store.MaxStorageBytes()
		})
	}
	h := handlers.NewBatchFilesHandler(cfg.manager, cfg.ioTimeout, cfg.logger)
	r.POST("/v1/files", h.UploadFile)
	r.GET("/v1/files", h.ListFiles)
	r.GET("/v1/files/:id", h.GetFile)
	r.GET("/v1/files/:id/content", h.DownloadFileContent)
	r.DELETE("/v1/files/:id", h.DeleteFile)
	r.POST("/v1/batches", middleware.LimitRequestBody(), h.CreateBatch)
	r.GET("/v1/batches", h.ListBatches)
	r.GET("/v1/batches/:id", h.GetBatch)
	r.POST("/v1/batches/:id/cancel", h.CancelBatch)
	r.GET("/v1/batches/:id/misses", h.ExportMisses)
	r.POST("/v1/batches/:id/ingest", h.IngestVectors)

	cfg.manager.Start()
	bcfg := cfg.manager.Config()
	if cfg.logger != nil {
		cfg.logger.Info("persistent batch api enabled",
			"storage_dir", bcfg.StorageDir,
			"max_file_bytes", bcfg.MaxFileBytes,
			"max_ingest_bytes", bcfg.MaxIngestBytes,
			"max_storage_bytes", bcfg.MaxStorageBytes,
			"max_requests", bcfg.MaxRequestsPerBatch,
			"retention", bcfg.Retention.String(),
			"local_worker", bcfg.LocalWorkerEnabled,
			"local_auto_max_texts", bcfg.LocalAutoMaxTexts,
		)
	}
	return func() {
		closeResource("batch manager", cfg.manager, cfg.logger)
	}
}

func mountCacheRoutes(r *gin.Engine, cacheHandler *handlers.CacheHandler) {
	r.POST("/v1/cache/flush", cacheHandler.Flush)
	r.POST("/v1/cache/delete", middleware.LimitRequestBody(), cacheHandler.Delete)
}

type serviceRoutesConfig struct {
	buildInfo           buildinfo.Info
	runtimeHealth       *handlers.RuntimeHealth
	runtimeProvider     func() *handlers.RuntimeHealth
	lifecycleState      *lifecycle.State
	metrics             *observability.Metrics
	traces              *observability.TraceStore
	healthHandler       gin.HandlerFunc
	warmupHandler       *handlers.WarmupHandler
	cacheHandler        *handlers.CacheHandler
	embedHandler        *handlers.EmbeddingsHandler
	v1BatchHandler      *handlers.V1BatchHandler
	batchHandler        *handlers.BatchHandler
	userRateLimit       gin.HandlerFunc
	maxInFlightCapacity int64
	queueEnabled        bool
	batchEnabled        bool
	coalescingEnabled   bool
	rateLimitingEnabled bool
	valkeyConfigured    bool
	queueConfig         queueRoutesConfig
	batchConfig         batchRoutesConfig
}

func mountServiceRoutes(r *gin.Engine, cfg serviceRoutesConfig) func() {
	r.GET("/live", handlers.NewLiveHandler())
	r.GET("/ready", handlers.NewReadyHandler(cfg.lifecycleState))
	r.GET("/version", handlers.NewVersionHandler(cfg.buildInfo))
	r.GET("/info", handlers.NewInfoHandler(cfg.buildInfo, cfg.runtimeHealth, cfg.lifecycleState, cfg.runtimeProvider))
	r.GET("/help", handlers.NewHelpHandler(handlers.HelpOptions{
		BuildInfo:              cfg.buildInfo,
		Runtime:                cfg.runtimeHealth,
		RuntimeProvider:        cfg.runtimeProvider,
		State:                  cfg.lifecycleState,
		QueueEnabled:           cfg.queueEnabled,
		BatchEnabled:           cfg.batchEnabled,
		CoalescingEnabled:      cfg.coalescingEnabled,
		RateLimitingEnabled:    cfg.rateLimitingEnabled,
		TracesEnabled:          cfg.traces.Enabled(),
		MaxInFlightCapacity:    cfg.maxInFlightCapacity,
		ValkeyConfigured:       cfg.valkeyConfigured,
		BatchMaxFileBytes:      cfg.batchConfig.config.MaxFileBytes,
		BatchMaxIngestBytes:    cfg.batchConfig.config.MaxIngestBytes,
		BatchMaxStorageBytes:   cfg.batchConfig.config.MaxStorageBytes,
		BatchMaxRequests:       cfg.batchConfig.config.MaxRequestsPerBatch,
		BatchLocalAutoMaxTexts: cfg.batchConfig.config.LocalAutoMaxTexts,
	}))
	r.GET("/openapi.json", handlers.NewOpenAPIHandler())
	r.GET("/docs", handlers.NewDocsHandler())
	r.GET("/metrics", cfg.metrics.Handler())
	r.GET("/v1/traces", cfg.traces.Handler())
	r.GET("/warmup", cfg.warmupHandler.Status)
	r.POST("/warmup", cfg.warmupHandler.Trigger)
	mountCacheRoutes(r, cfg.cacheHandler)

	stopQueue := func() {}
	if cfg.queueEnabled {
		stopQueue = mountQueueRoutes(r, cfg.queueConfig)
	}
	stopBatch := func() {}
	if cfg.batchEnabled {
		stopBatch = mountBatchRoutes(r, cfg.batchConfig)
	}
	r.GET("/health", cfg.healthHandler)
	r.GET("/v1/healthcheck", cfg.healthHandler)
	mountEmbeddingRoutes(r, cfg.userRateLimit, cfg.lifecycleState, cfg.maxInFlightCapacity, cfg.embedHandler, cfg.v1BatchHandler, cfg.batchHandler)
	return func() {
		stopBatch()
		stopQueue()
	}
}

func mountEmbeddingRoutes(
	r *gin.Engine,
	userRateLimit gin.HandlerFunc,
	lifecycleState *lifecycle.State,
	maxInFlight int64,
	embedHandler *handlers.EmbeddingsHandler,
	v1BatchHandler *handlers.V1BatchHandler,
	batchHandler *handlers.BatchHandler,
) {
	r.POST("/v1/embeddings", middleware.ValidateEmbeddingsRequest(), userRateLimit, middleware.LifecycleGateWithCapacity(lifecycleState, maxInFlight), embedHandler.CreateEmbedding)
	r.POST("/v1/batch", middleware.LimitRequestBody(), middleware.LifecycleGateWithCapacity(lifecycleState, maxInFlight), v1BatchHandler.CreateBatch)
	r.POST("/embeddings/batch", middleware.LimitRequestBody(), middleware.LifecycleGateWithCapacity(lifecycleState, maxInFlight), batchHandler.CreateBatchEmbeddings)
}

func run() error {
	logHandler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: getLogLevel(getEnv("LOG_LEVEL", "info")),
	})
	logger := slog.New(logHandler)
	slog.SetDefault(logger)

	teiURL := getEnv("TEI_URL", "http://tei:80")
	valkeyHost := valkeyHostFromEnv()
	modelID := getEnv("MODEL_ID", "deepvk/USER-bge-m3")
	bindHost := getEnv("BIND_HOST", "0.0.0.0")
	port := getEnv("PORT", "8000")
	valkeyPoolSize := valkeyPoolSizeFromEnv()

	runtimeConfig, teiPolicy, err := loadStartupEmbeddingConfig()
	if err != nil {
		logger.Error("embedding runtime config invalid", "error", err)
		return err
	}
	logger.Info("embedding backend configured", "backend", runtimeConfig.Backend)

	logger.Info("starting fd-api", "gomaxprocs", runtime.GOMAXPROCS(0))

	// L1: Local cache — env-tunable entry/byte budgets and TTL (Issue #480).
	// 200000 entries and 512 MiB of payload bound the L1 footprint; 0 disables
	// either limit and leaves only the per-entry TTL.
	l1MaxEntries := envutil.Int("FD_CACHE_MAX_SIZE", 200000)
	l1MaxBytes := envutil.Int64("FD_CACHE_MAX_BYTES", 512<<20)
	l1TTL := envutil.DurationOrDefault("FD_CACHE_LOCAL_TTL", 30*time.Second)
	logger.Info("l1 cache configured", "max_entries", l1MaxEntries, "max_bytes", l1MaxBytes, "ttl", l1TTL)
	localCache := cache.NewLocalCacheWithBudget(l1MaxEntries, l1MaxBytes, l1TTL)
	defer closeResource("local cache", localCache, logger)

	// L2: Valkey binary cache with pool timeouts
	valkeyOptions, err := cache.ValkeyCacheOptionsFromEnv("embed:cache:", valkeyPoolSize, modelID)
	if err != nil {
		logger.Error("valkey cache config invalid", "error", err)
		return err
	}
	valkeyCache, err := cache.NewValkeyCacheWithOptions(valkeyHost, valkeyOptions)
	if err != nil {
		logger.Error("valkey cache init failed", "error", err)
		return err
	}
	defer closeResource("valkey", valkeyCache, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := valkeyCache.Ping(ctx); err != nil {
		cancel()
		logger.Error("valkey connect failed", "error", err)
		return err
	}
	cancel()
	logger.Info("valkey connected", "addr", valkeyHost, "cache_namespace", valkeyOptions.Namespace.String())

	// Two-tier cache
	tiered := cache.NewTieredCache(localCache, valkeyCache, l1TTL)
	logger.Info("cache configured", "l1_max_entries", l1MaxEntries, "l1_ttl", l1TTL.String(), "l2_namespace", valkeyOptions.Namespace.String())

	teiTimeout := positiveDurationFromEnv("FD_TEI_TIMEOUT", defaultTEITimeout)
	teiMaxConcurrency := teiMaxConcurrencyFromEnv()
	configuredSubBatch := teiSubBatchSizeFromEnv()
	httpClient := &http.Client{
		Timeout: teiTimeout,
		Transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
		},
	}

	lifecycleState := lifecycle.NewState()
	buildInfo := buildinfo.New(buildinfo.Info{
		Version:   Version,
		Model:     modelID,
		BuildHash: BuildHash,
		BuildDate: BuildDate,
	})
	maxInFlight := envutil.Int("FD_MAX_IN_FLIGHT", 0)
	if maxInFlight > 0 {
		logger.Info("embedding lifecycle capacity gate enabled", "max_in_flight", maxInFlight)
	}
	maxInFlightCapacity := int64(maxInFlight)

	metrics := observability.NewMetrics()
	teiClient := embed.NewTEIClientWithOptions(teiURL, modelID, httpClient, teiPolicy)
	teiCaps := newTEICapabilities(configuredSubBatch, teiTimeout, teiClient.FetchInfo, logger)
	// M055-ucu1jl Phase 1b (Issue #9): opt-in cross-request coalescing.
	// When FD_COALESCE_ENABLED=true, wrap the TEI client in CoalescingEmbedder
	// so concurrent /v1/embeddings requests under burst share a single TEI
	// call within FD_COALESCE_WINDOW_MS. Default 0 = disabled (pass-through).
	// The concurrency limiter sits below the coalescer so coalesced batches,
	// direct pass-through calls, warmup, queue, and batch workers share one
	// in-flight cap. CPU Candle inference is serialized by default; callers
	// beyond the cap wait at the limiter instead of contending inside TEI.
	embeddingClient := embed.Embedder(embed.NewConcurrencyLimitedEmbedder(teiClient, teiMaxConcurrency))
	coalescingEnabled := envutil.BoolOrDefault("FD_COALESCE_ENABLED", false)
	if coalescingEnabled {
		coWindow := envutil.MillisDurationOrDefault("FD_COALESCE_WINDOW_MS", 5*time.Millisecond)
		co := embed.NewCoalescingEmbedderWithOptions(embeddingClient, coWindow, embed.CoalesceOptions{
			Observers: embed.CoalesceObservers{
				OnBatchFlush: func(_, rawInputs, uniqueInputs int) {
					metrics.ObserveCoalesceBatch(rawInputs, uniqueInputs)
				},
			},
			MaxBatchTextsFn: teiCaps.EffectiveSubBatchSize,
		})
		defer co.Close()
		embeddingClient = co
		logger.Info("embedding coalescing enabled", "window_ms", coWindow.Milliseconds())
	}
	l2SizeRefresher := cache.NewValkeySizeRefresher(valkeyCache.Size, logger.With("component", "valkey_size_refresher"))
	defer l2SizeRefresher.Stop()
	logger.Info("tei client configured", "url", teiURL, "model", modelID, "upstream_timeout", teiTimeout.String(), "max_concurrency", teiMaxConcurrency, "retry_attempts", teiPolicy.RetryMaxAttempts, "retry_backoff", teiPolicy.RetryBaseBackoff.String(), "circuit_threshold", teiPolicy.CircuitFailureThreshold, "circuit_cooldown", teiPolicy.CircuitCooldown.String())

	configureGinMode()

	r := gin.New()
	configureTrustedProxies(r)
	r.HandleMethodNotAllowed = true // explicit; gin's v1.12 default may differ
	// Wrap gin.Recovery so any panic returns an OpenAI-style error envelope
	// (500 internal_error) instead of gin.Recovery's default plain-text
	// 500. Without this, T-E-15 fails — panic-induced 500s would leak
	// server internals and lack the code/type envelope.
	teiClient.WithObservers(embed.Observers{
		ObserveDuration:  metrics.ObserveTEIRequestDuration,
		ObserveError:     metrics.IncTEIError,
		IncInFlight:      metrics.IncTEIRequestsInFlight,
		DecInFlight:      metrics.DecTEIRequestsInFlight,
		ObserveBatchFill: func(n int) { metrics.ObserveBatchFillRatio(float64(n) / 32.0) },
	})
	traces := observability.NewTraceStoreFromEnv()
	r.Use(handlers.RecoveryMiddleware(logger))
	r.Use(middleware.HeadersMiddleware(buildInfo, modelID))
	r.Use(middleware.CORSFromEnv())
	r.Use(traces.Middleware(modelID))
	r.Use(metrics.Middleware())
	r.Use(middleware.APIKeyAuthFromEnv())
	r.Use(middleware.IPRateLimitFromEnv())
	r.Use(middleware.CacheHeaders())

	// 404/405 envelopes for paths/methods that don't match a registered
	// route. Without these, gin returns text/plain "404 page not found"
	// which fails the v2 spec (T-E-8, T-E-10).
	r.NoRoute(handlers.NotFoundMiddleware())
	r.NoMethod(handlers.MethodNotAllowedMiddleware())

	batchTimeout := max(defaultBatchHandlerTimeout, teiTimeout)
	embedHandler := handlers.NewEmbeddingsHandler(embeddingClient, tiered, modelID, logger)
	embedHandler.SetCacheNamespace(valkeyOptions.Namespace.String())
	embedHandler.SetRequestTimeout(teiTimeout)
	embedHandler.SetSubBatchSizeProvider(teiCaps.EffectiveSubBatchSize)
	batchHandler := handlers.NewBatchHandler(embeddingClient, tiered, modelID, logger)
	batchHandler.SetRequestTimeout(batchTimeout)
	batchHandler.SetSubBatchSizeProvider(teiCaps.EffectiveSubBatchSize)
	v1BatchHandler := handlers.NewV1BatchHandler(embeddingClient, tiered, logger)
	v1BatchHandler.SetRequestTimeout(batchTimeout)
	v1BatchHandler.SetSubBatchSizeProvider(teiCaps.EffectiveSubBatchSize)
	cacheHandler := handlers.NewCacheHandler(tiered)
	cacheHandler.SetOnFlush(l2SizeRefresher.OnFlush)
	metrics.SetRuntimeObservers(lifecycleState, maxInFlightCapacity, tiered.LocalSize)
	// M052-mmf99p Phase 0: wire cache tier observer and L2 size gauge.
	// Captures per-tier hit-rate and rough L2 namespace occupancy for
	// the throughput optimization backplane (Issue #9).
	tiered.SetCacheObserver(func(tier string, hit bool) {
		result := "miss"
		if hit {
			result = "hit"
		}
		metrics.ObserveCacheResultWithTier(result, tier)
	})
	metrics.SetValkeyCacheSizeObserver(l2SizeRefresher.CachedSize)
	tiered.SetLookupDurationObserver(metrics.ObserveCacheLookupDuration)
	tiered.SetL2CooldownObserver(metrics.ObserveCacheL2Cooldown)
	metrics.SetL2CooldownStateObserver(tiered.L2CooldownState)
	// L1 capacity evictions (FD_CACHE_MAX_SIZE or FD_CACHE_MAX_BYTES overflow)
	// feed fd_cache_evictions_total; expired-entry cleanup is a separate event.
	localCache.SetEvictionObserver(metrics.ObserveCacheEvictions)

	runtimeHealth, healthHandler := newHealthHandler(healthParams{
		runtimeConfig:       runtimeConfig,
		lifecycleState:      lifecycleState,
		modelID:             modelID,
		teiURL:              teiURL,
		valkeyNamespace:     valkeyOptions.Namespace.String(),
		httpClient:          httpClient,
		tiered:              tiered,
		maxInFlightCapacity: maxInFlightCapacity,
		teiCaps:             teiCaps,
		logger:              logger,
	})
	runtimeProvider := func() *handlers.RuntimeHealth {
		return teiCaps.RuntimeHealth(runtimeHealth)
	}
	warmupCtx, warmupCancel := context.WithCancel(context.Background())
	defer warmupCancel()
	warmupCtrl := lifecycle.NewWarmupController(warmupCtx, lifecycleState, embeddingClient, warmupTimeoutForTEI(teiTimeout), logger)
	warmupCtrl.SetOnWarmupDone(func(ctx context.Context) {
		teiCaps.Refresh(ctx)
	})
	warmupHandler := handlers.NewWarmupHandlerWithController(warmupCtrl)
	userRateLimit := middleware.UserRateLimitFromEnv()
	queueEnabled := envutil.BoolOrDefault("FD_QUEUE_ENABLED", false)
	var queueCfg queueRoutesConfig
	if queueEnabled {
		limits, err := queueConfigLimitsFromEnv()
		if err != nil {
			return err
		}
		queueCfg = queueRoutesConfig{
			queueLimits:       limits,
			modelID:           modelID,
			embeddingClient:   embeddingClient,
			cache:             tiered,
			lifecycleState:    lifecycleState,
			userRateLimit:     userRateLimit,
			teiSubBatchSizeFn: teiCaps.EffectiveSubBatchSize,
			shutdownTimeout:   teiTimeout,
			metrics:           metrics,
			logger:            logger,
		}
	} else {
		logger.Info("queue disabled (set FD_QUEUE_ENABLED=true to enable)")
	}
	batchEnabled, batchCfg, err := initBatchRoutesConfig(modelID, embeddingClient, tiered, lifecycleState, teiCaps, metrics, logger)
	if err != nil {
		logger.Error("persistent batch api init failed", "error", err)
		return err
	}
	stopServices := mountServiceRoutes(r, serviceRoutesConfig{
		buildInfo:           buildInfo,
		runtimeHealth:       runtimeHealth,
		runtimeProvider:     runtimeProvider,
		lifecycleState:      lifecycleState,
		metrics:             metrics,
		traces:              traces,
		healthHandler:       healthHandler,
		warmupHandler:       warmupHandler,
		cacheHandler:        cacheHandler,
		embedHandler:        embedHandler,
		v1BatchHandler:      v1BatchHandler,
		batchHandler:        batchHandler,
		userRateLimit:       userRateLimit,
		maxInFlightCapacity: maxInFlightCapacity,
		queueEnabled:        queueEnabled,
		batchEnabled:        batchEnabled,
		coalescingEnabled:   coalescingEnabled,
		rateLimitingEnabled: middleware.RateLimitEnabledFromEnv(),
		valkeyConfigured:    valkeyCache != nil,
		queueConfig:         queueCfg,
		batchConfig:         batchCfg,
	})
	defer stopServices()

	addr := resolveListenAddr(bindHost, port)
	srv := newHTTPServerWithTEITimeout(addr, r, teiTimeout, logger)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	serverErrCh := make(chan error, 1)
	go reportHTTPServerError(logger, addr, srv.ListenAndServe, serverErrCh)

	warmupPolicy := warmupRetryPolicyFromEnv()
	logger.Info("model warmup policy",
		"max_attempts", warmupPolicy.MaxAttempts,
		"backoff", warmupPolicy.Backoff(1).String(),
	)
	warmupCtrl.StartStartup(warmupCtx, warmupPolicy)

	// Background warmup recovery coordinated with startup and manual POST /warmup
	// behind warmupCtrl; cancelled immediately on shutdown signal before HTTP drain.
	recoveryInterval := time.Duration(envutil.Int("FD_WARMUP_RECOVERY_INTERVAL_SEC", 30)) * time.Second
	recoveryEnabled := envutil.BoolOrDefault("FD_WARMUP_RECOVERY_ENABLED", true)
	logger.Info("warmup recovery config",
		"enabled", recoveryEnabled,
		"interval", recoveryInterval.String(),
	)
	warmupCtrl.StartRecovery(warmupCtx, recoveryInterval, recoveryEnabled)

	signalName, listenErr := awaitShutdownTrigger(sigCh, serverErrCh)
	lifecycleState.BeginShutdown()
	warmupCancel()
	shutdownErr := lifecycle.GracefulShutdown(
		context.Background(),
		signalName,
		srv,
		lifecycleState,
		logger,
		lifecycle.DefaultShutdownTimeout,
	)
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	if waitErr := warmupCtrl.Wait(waitCtx); waitErr != nil {
		logger.Warn("warmup controller did not stop within 2s", "error", waitErr)
	}
	waitCancel()
	if shutdownErr != nil {
		logger.Error("shutdown failed", "error", shutdownErr)
	}
	return errors.Join(listenErr, shutdownErr)
}

func resolveListenAddr(bindHost, port string) string {
	host := strings.Trim(strings.TrimSpace(bindHost), "[]")
	return net.JoinHostPort(host, strings.TrimSpace(port))
}

type cliOptions struct {
	healthcheck    bool
	healthcheckURL string
}

func parseCLIArgs(args []string) (cliOptions, error) {
	fs := flag.NewFlagSet("fd-api", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var opts cliOptions
	fs.BoolVar(&opts.healthcheck, "healthcheck", false, "probe the running server /health endpoint and exit 0 on HTTP 200")
	fs.StringVar(&opts.healthcheckURL, "healthcheck-url", "", "override the URL probed by -healthcheck")
	if err := fs.Parse(args); err != nil {
		return cliOptions{}, err
	}
	if fs.NArg() > 0 {
		return cliOptions{}, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if strings.TrimSpace(opts.healthcheckURL) != "" && !opts.healthcheck {
		return cliOptions{}, errors.New("-healthcheck-url requires -healthcheck")
	}
	return opts, nil
}

func resolveHealthcheckURL(override string) (string, error) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return validateProbeURL(trimmed)
	}

	portStr := strings.TrimSpace(getEnv("PORT", "8000"))
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid PORT %q for healthcheck", portStr)
	}

	host := strings.Trim(strings.TrimSpace(getEnv("BIND_HOST", "127.0.0.1")), "[]")
	if strings.ContainsAny(host, "/@?#") {
		return "", fmt.Errorf("invalid BIND_HOST %q for healthcheck", host)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return validateProbeURL("http://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/health")
}

func validateProbeURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid healthcheck url: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return "", fmt.Errorf("healthcheck url must use http or https with a host and no credentials")
	}
	return u.String(), nil
}

func runHealthcheck(ctx context.Context, rawURL string, client *http.Client) error {
	targetURL, err := validateProbeURL(rawURL)
	if err != nil {
		return err
	}
	if client == nil {
		client = &http.Client{
			Timeout: defaultHealthcheckTimeout,
			Transport: &http.Transport{
				Proxy:             nil,
				DisableKeepAlives: true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, defaultHealthcheckTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, http.NoBody)
	if err != nil {
		return fmt.Errorf("build healthcheck request: %w", err)
	}
	resp, err := client.Do(req) //nolint:gosec // G107: scheme/host validated by validateProbeURL for local container healthcheck
	if err != nil {
		return fmt.Errorf("healthcheck request failed: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxLocalHealthcheckDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck returned status %d", resp.StatusCode)
	}
	return nil
}

// main runs the service (or -healthcheck probe) and exits non-zero on any fatal
// startup, healthcheck, or shutdown error. Cleanup lives in run's defers, which
// run on the normal return path.
func main() {
	opts, err := parseCLIArgs(os.Args[1:])
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if opts.healthcheck {
		targetURL, resolveErr := resolveHealthcheckURL(opts.healthcheckURL)
		if resolveErr != nil {
			_, _ = fmt.Fprintln(os.Stderr, resolveErr)
			os.Exit(1)
		}
		if probeErr := runHealthcheck(context.Background(), targetURL, nil); probeErr != nil {
			_, _ = fmt.Fprintln(os.Stderr, probeErr)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		os.Exit(1)
	}
}

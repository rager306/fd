// Package observability exposes Prometheus metrics and gin middleware for fd.
package observability

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"fd-api/embed"
	"fd-api/handlers"
	"fd-api/lifecycle"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	requestStatusSuccess = "success"
	requestStatusError   = "error"
	requestStatusTimeout = "timeout"

	// Prometheus label names reused across fd collectors.
	metricLabelTier   = "tier"
	metricLabelResult = "result"
)

// Metrics owns fd's Prometheus collectors and registry.
type Metrics struct {
	registry              *prometheus.Registry
	requestsTotal         *prometheus.CounterVec
	requestDuration       prometheus.Histogram
	batchSize             prometheus.Histogram
	errorsTotal           *prometheus.CounterVec
	modelLoaded           prometheus.Gauge
	cacheHitsTotal        *prometheus.CounterVec
	cacheEvictionsTotal   prometheus.Counter
	inFlightRequests      prometheus.Gauge
	inFlightCapacity      prometheus.Gauge
	cacheEntries          *prometheus.GaugeVec
	cacheMemoryBytes      *prometheus.GaugeVec
	cacheL2CooldownTotal  *prometheus.CounterVec
	cacheL2CooldownActive *prometheus.GaugeVec

	teiRequestDuration      prometheus.Histogram
	teiRequestsInFlight     prometheus.Gauge
	teiErrorsTotal          *prometheus.CounterVec
	cacheLookupDuration     prometheus.Histogram
	teiBatchFillRatio       prometheus.Histogram
	queueDepth              prometheus.Gauge
	queueDrainTotal         prometheus.Counter
	queueSubmitTotal        *prometheus.CounterVec
	queueBatchSize          prometheus.Histogram
	queueProcessDuration    prometheus.Histogram
	coalesceBatchesTotal    prometheus.Counter
	coalesceBatchSize       prometheus.Histogram
	coalesceDedupSavedTotal prometheus.Counter

	batchJobsTotal         *prometheus.CounterVec
	batchActiveJobs        prometheus.Gauge
	batchStorageUsedBytes  prometheus.Gauge
	batchStorageQuotaBytes prometheus.Gauge
	batchChunksTotal       *prometheus.CounterVec
	batchCacheSavedTotal   prometheus.Counter
	batchParityChecksTotal *prometheus.CounterVec

	runtimeMu         sync.RWMutex
	runtimeState      *lifecycle.State
	runtimeCapacity   int64
	localCacheSizeFn  func() int
	valkeyCacheSizeFn func() int
	l2CooldownStateFn func() (readActive, writeActive bool)
	queueDepthFn      func() int
	batchActiveJobsFn func() int
	batchStorageFn    func() (used, quota int64)
}

// NewMetrics creates an isolated Prometheus registry with fd collectors.
func NewMetrics() *Metrics {
	metrics := &Metrics{
		registry: prometheus.NewRegistry(),
		requestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fd_requests_total",
			Help: "Total fd HTTP requests by status class.",
		}, []string{"status"}),
		requestDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "fd_request_duration_seconds",
			Help:    "fd HTTP request duration in seconds. Covers both cache-hot (1-10ms) and cold-miss (100ms-5s) paths.",
			Buckets: []float64{0.005, 0.01, 0.05, 0.1, 0.5, 1.0, 5.0},
		}),
		batchSize: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "fd_batch_size",
			Help:    "fd embedding request batch size.",
			Buckets: []float64{1, 10, 32, 64, 128},
		}),
		errorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fd_errors_total",
			Help: "Total fd error responses by canonical code.",
		}, []string{"code"}),
		modelLoaded: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "fd_model_loaded",
			Help: "Whether the fd embedding model is loaded and ready (1) or not (0).",
		}),
		cacheHitsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fd_cache_hits_total",
			Help: "Total fd cache lookups by result and tier.",
		}, []string{metricLabelResult, metricLabelTier}),
		cacheEvictionsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "fd_cache_evictions_total",
			Help: "Total L1 cache entries dropped to stay within FD_CACHE_MAX_SIZE or FD_CACHE_MAX_BYTES.",
		}),
		inFlightRequests: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "fd_in_flight_requests",
			Help: "Current fd embedding requests in flight.",
		}),
		inFlightCapacity: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "fd_in_flight_capacity",
			Help: "Configured fd embedding in-flight capacity. Zero means unlimited.",
		}),
		cacheEntries: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "fd_cache_entries",
			Help: "Current fd cache entries by tier where cheap to observe.",
		}, []string{metricLabelTier}),
		cacheMemoryBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "fd_cache_memory_bytes",
			Help: "Approximate memory used by the fd cache by tier. Assumes 1024-dim float32 embeddings (4096 bytes per entry). Not exact — for operational sizing, not billing.",
		}, []string{metricLabelTier}),
		cacheL2CooldownTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fd_cache_l2_cooldown_total",
			Help: "Total transitions of L2 Valkey cooldowns from inactive to active by scope.",
		}, []string{"scope"}),
		cacheL2CooldownActive: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "fd_cache_l2_cooldown_active",
			Help: "Whether the L2 Valkey cooldown is currently active for a scope (1) or inactive (0).",
		}, []string{"scope"}),

		teiRequestDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "fd_tei_request_duration_seconds",
			Help:    "Duration of TEI backend calls in seconds (HTTP round-trip + body parse).",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.2, 0.5, 1.0, 2.5, 5.0, 10.0},
		}),
		teiRequestsInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "fd_tei_requests_in_flight",
			Help: "Current TEI HTTP requests in flight.",
		}),
		teiErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fd_tei_errors_total",
			Help: "Total TEI error counts by reason.",
		}, []string{"reason"}),
		cacheLookupDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "fd_cache_lookup_duration_seconds",
			Help:    "Time to look up an embedding in the tiered cache (L1 + L2 + backfill).",
			Buckets: []float64{0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1},
		}),
		teiBatchFillRatio: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "fd_tei_batch_fill_ratio",
			Help:    "Per-call TEI batch fill ratio in [0.0, 1.0]. Higher means more inputs per TEI HTTP call. Cap denominator is fd's 32-input TEI batch limit.",
			Buckets: []float64{0.0, 0.125, 0.25, 0.375, 0.5, 0.625, 0.75, 0.875, 1.0},
		}),
		queueDepth: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "fd_queue_depth",
			Help: "Current number of items in the async /v1/queue channel.",
		}),
		queueDrainTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "fd_queue_drain_total",
			Help: "Total items drained from the async /v1/queue channel.",
		}),
		queueSubmitTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fd_queue_submit_total",
			Help: "Async /v1/queue submissions by outcome.",
		}, []string{"result"}),
		queueBatchSize: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "fd_queue_batch_size",
			Help:    "Items processed in each async queue worker batch cycle.",
			Buckets: []float64{1, 2, 4, 8, 16, 32, 64, 128},
		}),
		queueProcessDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "fd_queue_process_duration_seconds",
			Help:    "Per-batch async queue worker processing duration (cache lookup, TEI calls, and result publication).",
			Buckets: []float64{0.01, 0.05, 0.1, 0.5, 1.0, 5.0},
		}),
		coalesceBatchesTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "fd_coalesce_batches_total",
			Help: "Total downstream batches dispatched by CoalescingEmbedder.",
		}),
		coalesceBatchSize: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "fd_coalesce_batch_size",
			Help:    "Unique inputs per downstream batch dispatched by CoalescingEmbedder.",
			Buckets: []float64{1, 2, 4, 8, 16, 32},
		}),
		coalesceDedupSavedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "fd_coalesce_dedup_saved_total",
			Help: "Total duplicate inputs eliminated inside coalesced batches before calling TEI.",
		}),
		batchJobsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fd_batch_jobs_total",
			Help: "Total persistent /v1/batches job transitions by status.",
		}, []string{"status"}),
		batchActiveJobs: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "fd_batch_active_jobs",
			Help: "Current number of non-terminal persistent /v1/batches jobs.",
		}),
		batchStorageUsedBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "fd_batch_storage_used_bytes",
			Help: "Current persistent batch storage bytes charged against the global batch storage quota.",
		}),
		batchStorageQuotaBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "fd_batch_storage_quota_bytes",
			Help: "Configured global persistent batch storage quota in bytes (0 when persistent batches are disabled).",
		}),
		batchChunksTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fd_batch_chunks_total",
			Help: "Total persistent batch embedding chunks processed by runner and result.",
		}, []string{"runner", metricLabelResult}),
		batchCacheSavedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "fd_batch_cache_saved_total",
			Help: "Total unique persistent batch texts satisfied directly from shared L1/L2 cache.",
		}),
		batchParityChecksTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fd_batch_parity_checks_total",
			Help: "Total external batch ingest golden-vector parity gate checks by result.",
		}, []string{metricLabelResult}),
	}
	metrics.registry.MustRegister(
		metrics.requestsTotal,
		metrics.requestDuration,
		metrics.batchSize,
		metrics.errorsTotal,
		metrics.modelLoaded,
		metrics.cacheHitsTotal,
		metrics.cacheEvictionsTotal,
		metrics.inFlightRequests,
		metrics.inFlightCapacity,
		metrics.cacheEntries,
		metrics.cacheMemoryBytes,
		metrics.cacheL2CooldownTotal,
		metrics.cacheL2CooldownActive,
		metrics.teiRequestDuration,
		metrics.teiRequestsInFlight,
		metrics.teiErrorsTotal,
		metrics.cacheLookupDuration,
		metrics.teiBatchFillRatio,
		metrics.queueDepth,
		metrics.queueDrainTotal,
		metrics.queueSubmitTotal,
		metrics.queueBatchSize,
		metrics.queueProcessDuration,
		metrics.coalesceBatchesTotal,
		metrics.coalesceBatchSize,
		metrics.coalesceDedupSavedTotal,
		metrics.batchJobsTotal,
		metrics.batchActiveJobs,
		metrics.batchStorageUsedBytes,
		metrics.batchStorageQuotaBytes,
		metrics.batchChunksTotal,
		metrics.batchCacheSavedTotal,
		metrics.batchParityChecksTotal,
	)
	// init label series for cache_memory_bytes so the gauge appears at
	// startup rather than only after first data point, keeping /metrics
	// shape predictable even on fresh deployments.
	for _, tier := range []string{"l1", "l2"} {
		metrics.cacheMemoryBytes.WithLabelValues(tier)
	}
	metrics.initLabelSeries()
	return metrics
}

func (m *Metrics) initLabelSeries() {
	for _, status := range []string{requestStatusSuccess, requestStatusError, requestStatusTimeout} {
		m.requestsTotal.WithLabelValues(status)
	}
	for _, code := range handlers.AllErrorCodes() {
		m.errorsTotal.WithLabelValues(code)
	}
	// Cache hit-rate by tier: pre-register all result x tier combinations so
	// /metrics exposes the full series even on a cold start. Existing
	// result-only series stay compatible (additive tier label).
	for _, result := range []string{"hit", "miss"} {
		for _, tier := range []string{"l1", "l2", "miss", "all"} {
			m.cacheHitsTotal.WithLabelValues(result, tier)
		}
	}
	for _, reason := range []string{"timeout", "http_error", "circuit_open", "model_mismatch", "transport"} {
		m.teiErrorsTotal.WithLabelValues(reason)
	}
	// Async /v1/queue: submit outcome label cardinality.
	for _, result := range []string{"accepted", "rejected"} {
		m.queueSubmitTotal.WithLabelValues(result)
	}
	// Persistent /v1/batches label cardinality.
	for _, status := range []string{"in_progress", "completed", "failed", "cancelled", "expired"} {
		m.batchJobsTotal.WithLabelValues(status)
	}
	for _, runner := range []string{"local", "external"} {
		for _, result := range []string{requestStatusSuccess, requestStatusError} {
			m.batchChunksTotal.WithLabelValues(runner, result)
		}
	}
	for _, result := range []string{"passed", "failed"} {
		m.batchParityChecksTotal.WithLabelValues(result)
	}
	for _, scope := range []string{"read", "write"} {
		m.cacheL2CooldownTotal.WithLabelValues(scope)
		m.cacheL2CooldownActive.WithLabelValues(scope).Set(0)
	}
}

// ObserveTEIRequestDuration records the duration of a single TEI call.
// Called by TEIClient.doEmbedRequest at the end of each call (success or
// failure). Cheap (~10ns) by design.
func (m *Metrics) ObserveTEIRequestDuration(d time.Duration) {
	m.teiRequestDuration.Observe(d.Seconds())
}

// IncTEIRequestsInFlight and DecTEIRequestsInFlight manage a gauge for
// concurrent TEI calls. Safe to call from multiple goroutines.
func (m *Metrics) IncTEIRequestsInFlight() { m.teiRequestsInFlight.Inc() }

// DecTEIRequestsInFlight decrements the concurrent TEI call gauge.
func (m *Metrics) DecTEIRequestsInFlight() { m.teiRequestsInFlight.Dec() }

// IncTEIError records a TEI error with a canonical reason label.
func (m *Metrics) IncTEIError(reason string) {
	m.teiErrorsTotal.WithLabelValues(reason).Inc()
}

// ObserveCacheLookupDuration records the duration of a single cache lookup
// (L1 + L2 + backfill). Called by TieredCache.GetManyIfPresent.
func (m *Metrics) ObserveCacheLookupDuration(d time.Duration) {
	m.cacheLookupDuration.Observe(d.Seconds())
}

// ObserveCacheL2Cooldown records one transition of an L2 cooldown deadline
// from inactive to active for scope ("read" or "write").
func (m *Metrics) ObserveCacheL2Cooldown(scope string) {
	m.cacheL2CooldownTotal.WithLabelValues(scope).Inc()
}

// ObserveBatchFillRatio records the ratio of inputs in a TEI call relative
// to the 32-input cap. Inputs above the cap are chunked in handlers.obs
func (m *Metrics) ObserveBatchFillRatio(ratio float64) {
	if ratio < 0 || ratio > 1 {
		return // bucket is bounded, skip out-of-range observations
	}
	m.teiBatchFillRatio.Observe(ratio)
}

// Handler returns a Prometheus text-format HTTP handler for /metrics.
func (m *Metrics) Handler() gin.HandlerFunc {
	handler := promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
	return func(c *gin.Context) {
		m.observeRuntimeGauges()
		handler.ServeHTTP(c.Writer, c.Request)
	}
}

// Middleware records request counters, duration, batch size, error codes, and
// lifecycle model-loaded gauge values after downstream handlers complete.
func (m *Metrics) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		started := time.Now()
		c.Next()

		statusCode := c.Writer.Status()
		m.requestsTotal.WithLabelValues(requestStatus(statusCode)).Inc()
		m.requestDuration.Observe(time.Since(started).Seconds())
		m.observeBatchSize(c)
		m.observeErrorCode(c, statusCode)
		m.observeModelLoaded(c)
	}
}

// SetRuntimeObservers configures cheap runtime gauges collected at scrape time.
func (m *Metrics) SetRuntimeObservers(state *lifecycle.State, capacity int64, localCacheSizeFn func() int) {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	m.runtimeState = state
	m.runtimeCapacity = capacity
	m.localCacheSizeFn = localCacheSizeFn
}

// SetValkeyCacheSizeObserver registers a callback returning the cached L2
// Valkey namespace size. Called from observeRuntimeGauges at scrape cadence;
// the callback must be cheap and non-blocking. Safe to leave nil.
func (m *Metrics) SetValkeyCacheSizeObserver(fn func() int) {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	m.valkeyCacheSizeFn = fn
}

// SetL2CooldownStateObserver registers a scrape-time callback returning whether
// the L2 read and write cooldowns are currently active. Safe to leave nil.
func (m *Metrics) SetL2CooldownStateObserver(fn func() (readActive, writeActive bool)) {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	m.l2CooldownStateFn = fn
}

// SetQueueDepthObserver registers a callback returning the current buffered
// item count in the async /v1/queue channel. Called from observeRuntimeGauges
// at scrape cadence. Safe to leave nil.
func (m *Metrics) SetQueueDepthObserver(fn func() int) {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	m.queueDepthFn = fn
}

// SetBatchActiveJobsObserver registers a scrape-time callback returning the
// count of non-terminal persistent /v1/batches jobs. Safe to leave nil.
func (m *Metrics) SetBatchActiveJobsObserver(fn func() int) {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	m.batchActiveJobsFn = fn
}

// SetBatchStorageObserver registers a scrape-time callback returning current
// batch storage usage and the configured quota in bytes. Safe to leave nil.
func (m *Metrics) SetBatchStorageObserver(fn func() (used, quota int64)) {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	m.batchStorageFn = fn
}

// Approximate memory used per embedding cache entry: 4096 bytes for
// 1024-dim float32 (1024 * 4) + a small overhead for hash key + LRU bookkeeping.
const approxEmbeddingBytes = 4096

func (m *Metrics) observeRuntimeGauges() {
	m.runtimeMu.RLock()
	state := m.runtimeState
	capacity := m.runtimeCapacity
	localCacheSizeFn := m.localCacheSizeFn
	valkeyCacheSizeFn := m.valkeyCacheSizeFn
	l2CooldownStateFn := m.l2CooldownStateFn
	queueDepthFn := m.queueDepthFn
	batchActiveJobsFn := m.batchActiveJobsFn
	batchStorageFn := m.batchStorageFn
	m.runtimeMu.RUnlock()
	if state != nil {
		m.inFlightRequests.Set(float64(state.InFlightCount()))
		m.SetModelLoaded(state.IsReady())
	} else {
		m.inFlightRequests.Set(0)
	}
	m.inFlightCapacity.Set(float64(capacity))
	if localCacheSizeFn != nil {
		n := localCacheSizeFn()
		m.cacheEntries.WithLabelValues("l1").Set(float64(n))
		m.cacheMemoryBytes.WithLabelValues("l1").Set(float64(n) * approxEmbeddingBytes)
	} else {
		m.cacheEntries.WithLabelValues("l1").Set(0)
		m.cacheMemoryBytes.WithLabelValues("l1").Set(0)
	}
	if valkeyCacheSizeFn != nil {
		n := valkeyCacheSizeFn()
		m.cacheEntries.WithLabelValues("l2").Set(float64(n))
		m.cacheMemoryBytes.WithLabelValues("l2").Set(float64(n) * approxEmbeddingBytes)
	}
	if l2CooldownStateFn != nil {
		readActive, writeActive := l2CooldownStateFn()
		m.cacheL2CooldownActive.WithLabelValues("read").Set(boolToFloat(readActive))
		m.cacheL2CooldownActive.WithLabelValues("write").Set(boolToFloat(writeActive))
	} else {
		m.cacheL2CooldownActive.WithLabelValues("read").Set(0)
		m.cacheL2CooldownActive.WithLabelValues("write").Set(0)
	}
	if queueDepthFn != nil {
		m.SetQueueDepth(queueDepthFn())
	}
	if batchActiveJobsFn != nil {
		m.batchActiveJobs.Set(float64(batchActiveJobsFn()))
	} else {
		m.batchActiveJobs.Set(0)
	}
	if batchStorageFn != nil {
		used, quota := batchStorageFn()
		m.batchStorageUsedBytes.Set(float64(used))
		m.batchStorageQuotaBytes.Set(float64(quota))
	} else {
		m.batchStorageUsedBytes.Set(0)
		m.batchStorageQuotaBytes.Set(0)
	}
}

func boolToFloat(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

// SetModelLoaded updates fd_model_loaded explicitly for non-request lifecycle changes.
func (m *Metrics) SetModelLoaded(loaded bool) {
	if loaded {
		m.modelLoaded.Set(1)
		return
	}
	m.modelLoaded.Set(0)
}

// ObserveCacheResult increments fd_cache_hits_total for future cache middleware.
//
// The call uses an "all" tier sentinel so legacy single-arg callers
// (including integration tests) keep contributing to a stable series
// without needing to know the new tier label. Prefer
// ObserveCacheResultWithTier in new code.
func (m *Metrics) ObserveCacheResult(result string) {
	m.cacheHitsTotal.WithLabelValues(result, "all").Inc()
}

// ObserveCacheResultWithTier increments fd_cache_hits_total with tier label
// in addition to result. Tier must be "l1", "l2", "miss", or "all".
func (m *Metrics) ObserveCacheResultWithTier(result, tier string) {
	m.cacheHitsTotal.WithLabelValues(result, tier).Inc()
}

// ObserveCacheEvictions adds the entries dropped by one L1 capacity sweep to
// fd_cache_evictions_total.
func (m *Metrics) ObserveCacheEvictions(count int) {
	m.cacheEvictionsTotal.Add(float64(count))
}

func (m *Metrics) observeBatchSize(c *gin.Context) {
	value, ok := c.Get(handlers.ContextKeyValidatedRequest)
	if !ok {
		return
	}
	req, ok := value.(*embed.EmbeddingsRequest)
	if !ok {
		return
	}
	m.batchSize.Observe(float64(len(req.Input)))
}

func (m *Metrics) observeErrorCode(c *gin.Context, statusCode int) {
	if statusCode < http.StatusBadRequest {
		return
	}
	code, ok := c.Get(handlers.ContextKeyErrorCode)
	if ok {
		if codeValue, ok := code.(string); ok && codeValue != "" {
			m.errorsTotal.WithLabelValues(codeValue).Inc()
			return
		}
	}
	m.errorsTotal.WithLabelValues(strconv.Itoa(statusCode)).Inc()
}

func (m *Metrics) observeModelLoaded(c *gin.Context) {
	state, ok := lifecycle.FromContext(c.Request.Context())
	if !ok {
		return
	}
	m.SetModelLoaded(state.IsReady())
}

func requestStatus(statusCode int) string {
	if statusCode == http.StatusGatewayTimeout {
		return requestStatusTimeout
	}
	if statusCode >= http.StatusBadRequest {
		return requestStatusError
	}
	return requestStatusSuccess
}

// SetQueueDepth sets the queue depth gauge. Called from the queue handler at
// submit time or from a periodic scrape-time observer.
func (m *Metrics) SetQueueDepth(n int) {
	m.queueDepth.Set(float64(n))
}

// IncQueueDrain increments fd_queue_drain_total by n.
func (m *Metrics) IncQueueDrain(n int) {
	m.queueDrainTotal.Add(float64(n))
}

// IncQueueSubmit records a /v1/queue submission outcome. result must be
// "accepted" or "rejected".
func (m *Metrics) IncQueueSubmit(result string) {
	m.queueSubmitTotal.WithLabelValues(result).Inc()
}

// ObserveQueueBatchSize records the size of a worker-processed batch.
func (m *Metrics) ObserveQueueBatchSize(n int) {
	m.queueBatchSize.Observe(float64(n))
}

// ObserveQueueProcessDuration records the duration of a single worker batch
// (TEI call + result split).
func (m *Metrics) ObserveQueueProcessDuration(d time.Duration) {
	m.queueProcessDuration.Observe(d.Seconds())
}

// ObserveCoalesceBatch records one downstream batch dispatched by
// CoalescingEmbedder, including unique batch size and deduplicated inputs saved.
func (m *Metrics) ObserveCoalesceBatch(rawInputs, uniqueInputs int) {
	m.coalesceBatchesTotal.Inc()
	if uniqueInputs > 0 {
		m.coalesceBatchSize.Observe(float64(uniqueInputs))
	}
	if saved := rawInputs - uniqueInputs; saved > 0 {
		m.coalesceDedupSavedTotal.Add(float64(saved))
	}
}

// IncBatchJobState increments fd_batch_jobs_total for a persistent batch status.
func (m *Metrics) IncBatchJobState(status string) {
	m.batchJobsTotal.WithLabelValues(status).Inc()
}

// IncBatchChunk increments fd_batch_chunks_total for a runner and outcome.
func (m *Metrics) IncBatchChunk(runner, result string) {
	m.batchChunksTotal.WithLabelValues(runner, result).Inc()
}

// AddBatchCacheSaved adds cache-satisfied persistent batch texts to fd_batch_cache_saved_total.
func (m *Metrics) AddBatchCacheSaved(n int) {
	if n > 0 {
		m.batchCacheSavedTotal.Add(float64(n))
	}
}

// IncBatchParityCheck increments fd_batch_parity_checks_total ("passed" or "failed").
func (m *Metrics) IncBatchParityCheck(result string) {
	m.batchParityChecksTotal.WithLabelValues(result).Inc()
}

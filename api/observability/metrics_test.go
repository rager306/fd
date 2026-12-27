package observability

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fd-api/handlers"
	"fd-api/lifecycle"
	"fd-api/middleware"

	"github.com/gin-gonic/gin"
)

func TestMetricsHandlerExposesPrometheusText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	r := gin.New()
	r.GET("/metrics", metrics.Handler())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if contentType := w.Header().Get("Content-Type"); !strings.Contains(contentType, "text/plain") {
		t.Fatalf("Content-Type = %q, want text/plain", contentType)
	}
	body := w.Body.String()
	for _, metricName := range []string{
		"fd_requests_total",
		"fd_request_duration_seconds",
		"fd_batch_size",
		"fd_errors_total",
		"fd_model_loaded",
		"fd_cache_hits_total",
		"fd_cache_evictions_total",
		// Phase 0 (M052-mmf99p) instrumentation:
		"fd_cache_entries",
		"fd_cache_memory_bytes",
		"fd_tei_request_duration_seconds",
		"fd_tei_requests_in_flight",
		"fd_tei_errors_total",
		"fd_cache_lookup_duration_seconds",
		"fd_tei_batch_fill_ratio",
		"fd_coalesce_batches_total",
		"fd_coalesce_batch_size",
		"fd_coalesce_dedup_saved_total",
	} {
		if !strings.Contains(body, metricName) {
			t.Fatalf("metrics output missing %s:\n%s", metricName, body)
		}
	}
}

func TestMetricsHandlerExposesRuntimeCapacityAndCacheGauges(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	state := lifecycle.NewState()
	done := state.TrackRequest()
	defer done()
	metrics.SetRuntimeObservers(state, 10, func() int { return 3 })
	r := gin.New()
	r.GET("/metrics", metrics.Handler())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		"fd_in_flight_requests 1",
		"fd_in_flight_capacity 10",
		`fd_cache_entries{tier="l1"} 3`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}
}

func TestMetricsMiddlewareRecordsRequestsErrorsAndBatchSize(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	r := gin.New()
	r.Use(metrics.Middleware())
	r.GET("/ok", func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	r.GET("/fail", func(c *gin.Context) {
		handlers.WriteError(c, handlers.CodeModelNotLoaded, "", "warming up")
	})
	r.POST("/v1/embeddings", middleware.ValidateEmbeddingsRequest(), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.GET("/metrics", metrics.Handler())

	serveMetricsRequest(r, http.MethodGet, "/ok", "")
	serveMetricsRequest(r, http.MethodGet, "/fail", "")
	serveMetricsRequest(r, http.MethodPost, "/v1/embeddings", `{"model":"test","input":["a","b"]}`)

	w := serveMetricsRequest(r, http.MethodGet, "/metrics", "")
	body := w.Body.String()
	for _, want := range []string{
		`fd_requests_total{status="success"}`,
		`fd_requests_total{status="error"}`,
		`fd_errors_total{code="model_not_loaded"}`,
		"fd_request_duration_seconds_bucket",
		"fd_batch_size_bucket",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %s:\n%s", want, body)
		}
	}
}

func TestMetricsObserveCoalesceBatchRecordsCountersAndHistogram(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	metrics.ObserveCoalesceBatch(10, 4)

	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	w := serveMetricsRequest(r, http.MethodGet, "/metrics", "")
	body := w.Body.String()
	for _, want := range []string{
		"fd_coalesce_batches_total 1",
		"fd_coalesce_batch_size_count 1",
		"fd_coalesce_batch_size_sum 4",
		"fd_coalesce_dedup_saved_total 6",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}
}

func TestMetricsModelLoadedAndCacheResult(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	metrics.SetModelLoaded(true)
	metrics.ObserveCacheResult("hit")
	metrics.ObserveCacheResult("miss")
	metrics.ObserveCacheEvictions(1)
	r := gin.New()
	r.GET("/metrics", metrics.Handler())

	w := serveMetricsRequest(r, http.MethodGet, "/metrics", "")
	body := w.Body.String()
	for _, want := range []string{
		"fd_model_loaded 1",
		`fd_cache_hits_total{result="hit",tier="all"}`,
		`fd_cache_hits_total{result="miss",tier="all"}`,
		"fd_cache_evictions_total 1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %s:\n%s", want, body)
		}
	}
}

func serveMetricsRequest(r http.Handler, method, path, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, http.NoBody)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestMetricsTEIRequestDurationObserved(t *testing.T) {
	metrics := NewMetrics()
	metrics.ObserveTEIRequestDuration(150 * time.Millisecond)
	metrics.ObserveTEIRequestDuration(25 * time.Millisecond)
	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	body := serveMetricsRequest(r, "GET", "/metrics", "").Body.String()
	for _, want := range []string{
		"fd_tei_request_duration_seconds_bucket",
		"fd_tei_request_duration_seconds_sum",
		"fd_tei_request_duration_seconds_count 2",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in TEI duration metrics:\n%s", want, body)
		}
	}
}

func TestMetricsTEIErrorClassification(t *testing.T) {
	metrics := NewMetrics()
	metrics.IncTEIError("timeout")
	metrics.IncTEIError("http_error")
	metrics.IncTEIError("circuit_open")
	metrics.IncTEIError("transport")
	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	body := serveMetricsRequest(r, "GET", "/metrics", "").Body.String()
	for _, want := range []string{
		`fd_tei_errors_total{reason="timeout"} 1`,
		`fd_tei_errors_total{reason="http_error"} 1`,
		`fd_tei_errors_total{reason="circuit_open"} 1`,
		`fd_tei_errors_total{reason="transport"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in TEI errors:\n%s", want, body)
		}
	}
}

func TestMetricsTEIInFlightGauge(t *testing.T) {
	metrics := NewMetrics()
	metrics.IncTEIRequestsInFlight()
	metrics.IncTEIRequestsInFlight()
	metrics.DecTEIRequestsInFlight()
	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	body := serveMetricsRequest(r, "GET", "/metrics", "").Body.String()
	if !strings.Contains(body, "fd_tei_requests_in_flight 1") {
		t.Fatalf("TEI in-flight gauge should be 1 after inc/inc/dec:\n%s", body)
	}
}

func TestMetricsBatchFillRatioObserved(t *testing.T) {
	metrics := NewMetrics()
	metrics.ObserveBatchFillRatio(0.25)
	metrics.ObserveBatchFillRatio(0.5)
	metrics.ObserveBatchFillRatio(-1.0) // out of range — no-op
	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	body := serveMetricsRequest(r, "GET", "/metrics", "").Body.String()
	for _, want := range []string{
		"fd_tei_batch_fill_ratio_bucket",
		"fd_tei_batch_fill_ratio_count 2",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in batch fill:\n%s", want, body)
		}
	}
}

func TestMetricsCacheHitWithTierResult(t *testing.T) {
	metrics := NewMetrics()
	metrics.ObserveCacheResultWithTier("hit", "l1")
	metrics.ObserveCacheResultWithTier("hit", "l2")
	metrics.ObserveCacheResultWithTier("miss", "miss")
	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	body := serveMetricsRequest(r, "GET", "/metrics", "").Body.String()
	for _, want := range []string{
		`fd_cache_hits_total{result="hit",tier="l1"} 1`,
		`fd_cache_hits_total{result="hit",tier="l2"} 1`,
		`fd_cache_hits_total{result="miss",tier="miss"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in tiered cache hits:\n%s", want, body)
		}
	}
}

func TestMetricsCacheLookupDurationObserved(t *testing.T) {
	metrics := NewMetrics()
	metrics.ObserveCacheLookupDuration(3 * time.Millisecond)
	metrics.ObserveCacheLookupDuration(7 * time.Millisecond)
	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	body := serveMetricsRequest(r, "GET", "/metrics", "").Body.String()
	if !strings.Contains(body, `fd_cache_lookup_duration_seconds_bucket`) {
		t.Fatalf("missing cache lookup duration bucket:\n%s", body)
	}
	if !strings.Contains(body, `fd_cache_lookup_duration_seconds_count 2`) {
		t.Fatalf("cache lookup duration count should be 2:\n%s", body)
	}
}

func TestMetricsRuntimeGaugesIncludeCacheMemory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	state := lifecycle.NewState()
	metrics.SetRuntimeObservers(state, 0, func() int { return 50 })
	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	body := serveMetricsRequest(r, "GET", "/metrics", "").Body.String()
	if !strings.Contains(body, `fd_cache_memory_bytes{tier="l1"} 204800`) {
		t.Fatalf("L1 memory: 50 entries × 4096 bytes = 204800:\n%s", body)
	}
}

func TestMetricsQueueDepthObserverAndQueueCollectors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	depth := 7
	metrics.SetQueueDepthObserver(func() int { return depth })
	metrics.IncQueueDrain(3)
	metrics.IncQueueSubmit("accepted")
	metrics.IncQueueSubmit("rejected")
	metrics.ObserveQueueBatchSize(4)
	metrics.ObserveQueueProcessDuration(25 * time.Millisecond)

	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	body := serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range []string{
		"fd_queue_depth 7",
		"fd_queue_drain_total 3",
		`fd_queue_submit_total{result="accepted"} 1`,
		`fd_queue_submit_total{result="rejected"} 1`,
		"fd_queue_batch_size_count 1",
		"fd_queue_process_duration_seconds_count 1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}

	depth = 0
	body = serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	if !strings.Contains(body, "fd_queue_depth 0") {
		t.Fatalf("queue depth did not update at scrape time:\n%s", body)
	}
}

func TestMetricsScrapeDerivesModelLoadedFromLifecycleState(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	state := lifecycle.NewState()
	metrics.SetRuntimeObservers(state, 0, nil)

	r := gin.New()
	r.GET("/metrics", metrics.Handler())

	body := serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	if !strings.Contains(body, "fd_model_loaded 0") {
		t.Fatalf("before warmup expected fd_model_loaded 0:\n%s", body)
	}

	state.MarkWarmupDone()
	body = serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	if !strings.Contains(body, "fd_model_loaded 1") {
		t.Fatalf("after MarkWarmupDone expected fd_model_loaded 1 without serving embedding requests:\n%s", body)
	}

	state.SetLastError(errors.New("tei unavailable"))
	body = serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	if !strings.Contains(body, "fd_model_loaded 0") {
		t.Fatalf("after SetLastError expected fd_model_loaded 0:\n%s", body)
	}

	state.MarkWarmupDone()
	state.BeginShutdown()
	body = serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	if !strings.Contains(body, "fd_model_loaded 0") {
		t.Fatalf("after BeginShutdown expected fd_model_loaded 0:\n%s", body)
	}
}

func TestMetricsBatchSizeBucketsExtendTo128(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	r := gin.New()
	r.Use(metrics.Middleware())
	r.POST("/v1/embeddings", middleware.ValidateEmbeddingsRequest(), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.GET("/metrics", metrics.Handler())

	serveMetricsRequest(r, http.MethodPost, "/v1/embeddings", `{"input":["a","b"]}`)
	body := serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range []string{
		`fd_batch_size_bucket{le="32"}`,
		`fd_batch_size_bucket{le="64"}`,
		`fd_batch_size_bucket{le="128"}`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %s:\n%s", want, body)
		}
	}
}

func TestMetricsMiddlewareRecords504RequestTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	r := gin.New()
	r.Use(metrics.Middleware())
	r.POST("/v1/embeddings", func(c *gin.Context) {
		handlers.WriteErrorWithRetryAfter(c, handlers.CodeRequestTimeout, "", "timed out", "5")
	})
	r.GET("/metrics", metrics.Handler())

	w := serveMetricsRequest(r, http.MethodPost, "/v1/embeddings", `{"input":"slow"}`)
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", w.Code)
	}
	body := serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range []string{
		`fd_requests_total{status="timeout"} 1`,
		`fd_errors_total{code="request_timeout"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}
}

func TestMetricsPersistentBatchCollectorsAndActiveGauge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	active := 2
	storageUsed, storageQuota := int64(1536), int64(4096)
	metrics.SetBatchActiveJobsObserver(func() int { return active })
	metrics.SetBatchStorageObserver(func() (int64, int64) { return storageUsed, storageQuota })
	metrics.IncBatchJobState("in_progress")
	metrics.IncBatchJobState("completed")
	metrics.IncBatchChunk("local", "success")
	metrics.IncBatchChunk("external", "success")
	metrics.AddBatchCacheSaved(42)
	metrics.IncBatchParityCheck("passed")
	metrics.IncBatchParityCheck("failed")

	r := gin.New()
	r.GET("/metrics", metrics.Handler())
	body := serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range []string{
		"fd_batch_active_jobs 2",
		"fd_batch_storage_used_bytes 1536",
		"fd_batch_storage_quota_bytes 4096",
		`fd_batch_jobs_total{status="in_progress"} 1`,
		`fd_batch_jobs_total{status="completed"} 1`,
		`fd_batch_chunks_total{result="success",runner="local"} 1`,
		`fd_batch_chunks_total{result="success",runner="external"} 1`,
		"fd_batch_cache_saved_total 42",
		`fd_batch_parity_checks_total{result="passed"} 1`,
		`fd_batch_parity_checks_total{result="failed"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}
	active = 0
	storageUsed = 0
	body = serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range []string{"fd_batch_active_jobs 0", "fd_batch_storage_used_bytes 0", "fd_batch_storage_quota_bytes 4096"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %q after update:\n%s", want, body)
		}
	}
}

func TestMetricsL2CooldownColdStartAndObserverUpdates(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewMetrics()
	r := gin.New()
	r.GET("/metrics", metrics.Handler())

	body := serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range []string{
		`fd_cache_l2_cooldown_total{scope="read"} 0`,
		`fd_cache_l2_cooldown_total{scope="write"} 0`,
		`fd_cache_l2_cooldown_active{scope="read"} 0`,
		`fd_cache_l2_cooldown_active{scope="write"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("cold metrics output missing %q:\n%s", want, body)
		}
	}

	readActive, writeActive := true, false
	metrics.ObserveCacheL2Cooldown("read")
	metrics.SetL2CooldownStateObserver(func() (bool, bool) { return readActive, writeActive })

	body = serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range []string{
		`fd_cache_l2_cooldown_total{scope="read"} 1`,
		`fd_cache_l2_cooldown_total{scope="write"} 0`,
		`fd_cache_l2_cooldown_active{scope="read"} 1`,
		`fd_cache_l2_cooldown_active{scope="write"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}

	metrics.SetL2CooldownStateObserver(nil)
	body = serveMetricsRequest(r, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range []string{
		`fd_cache_l2_cooldown_active{scope="read"} 0`,
		`fd_cache_l2_cooldown_active{scope="write"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("nil observer should reset gauges, missing %q:\n%s", want, body)
		}
	}
}

package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fd-api/lifecycle"

	"github.com/gin-gonic/gin"
)

const (
	testModelID        = "deepvk/USER-bge-m3"
	testTEIBackend     = "tei"
	testVersion200     = "2.0.0"
	testCacheNamespace = "m049"
)

func TestHealthHandlerDefaultShape(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/health", HealthHandler)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", http.NoBody)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal health response: %v", err)
	}
	if body["status"] != "ok" {
		t.Fatalf("status body = %#v", body["status"])
	}
	if _, ok := body["time"].(string); !ok {
		t.Fatalf("time missing or not string: %#v", body["time"])
	}
	if _, ok := body["runtime"]; ok {
		t.Fatalf("default health should not include runtime metadata: %#v", body["runtime"])
	}
}

func TestNewHealthHandlerIncludesSafeTEIRuntimeMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/health", NewHealthHandler(&RuntimeHealth{
		Backend:           testTEIBackend,
		Model:             testModelID,
		Dimensions:        1024,
		ProductionDefault: true,
		CacheNamespace:    "m026-tei",
	}))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", http.NoBody)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal health response: %v", err)
	}
	runtime, ok := body["runtime"].(map[string]any)
	if !ok {
		t.Fatalf("runtime metadata missing: %#v", body)
	}
	if runtime["backend"] != testTEIBackend {
		t.Fatalf("backend = %#v, want tei", runtime["backend"])
	}
	if runtime["model"] != testModelID {
		t.Fatalf("model = %#v", runtime["model"])
	}
	if dims, ok := runtime["dimensions"].(float64); !ok || dims != 1024 {
		t.Fatalf("dimensions = %#v, want 1024", runtime["dimensions"])
	}
	if runtime["production_default"] != true {
		t.Fatalf("production_default = %#v, want true", runtime["production_default"])
	}
	if runtime["cache_namespace"] != "m026-tei" {
		t.Fatalf("cache_namespace = %#v", runtime["cache_namespace"])
	}
	// ONNX-only fields must not appear for TEI health
	for _, field := range []string{"artifact_id", "provider", "tokenizer_verified", "runtime_library_verified", "tei_url"} {
		if _, ok := runtime[field]; ok {
			t.Fatalf("TEI health must not expose %q (ONNX-only field)", field)
		}
	}
	// path/ssecret fields must not appear for any backend
	for _, field := range []string{"manifest_path", "runtime_library_path", "tokenizer_path", "onnx_runtime_sha256"} {
		if _, ok := runtime[field]; ok {
			t.Fatalf("runtime health must not expose %q", field)
		}
	}
}

func TestHealthHandlerPropagatesRuntimeDevice(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("runtime_device_to_top_level_and_metadata", func(t *testing.T) {
		r := gin.New()
		r.GET("/health", NewHealthHandler(&RuntimeHealth{Backend: testTEIBackend, Model: testModelID, Device: "cuda"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		body := decodeDeepHealth(t, w)
		if body.Device != "cuda" {
			t.Fatalf("top-level device = %q, want cuda", body.Device)
		}
		if body.Runtime == nil || body.Runtime.Device != "cuda" {
			t.Fatalf("runtime metadata = %+v, want device cuda", body.Runtime)
		}
	})

	t.Run("empty_runtime_device_defaults_to_cpu", func(t *testing.T) {
		r := gin.New()
		r.GET("/health", NewHealthHandler(&RuntimeHealth{Backend: testTEIBackend, Model: testModelID}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		body := decodeDeepHealth(t, w)
		if body.Device != defaultModelDevice {
			t.Fatalf("top-level device = %q, want %q", body.Device, defaultModelDevice)
		}
		if body.Runtime == nil || body.Runtime.Device != "" {
			t.Fatalf("runtime metadata = %+v, want empty device", body.Runtime)
		}
	})

	t.Run("runtime_provider_override", func(t *testing.T) {
		base := &RuntimeHealth{Backend: testTEIBackend, Model: testModelID, Device: "cpu"}
		r := gin.New()
		r.GET("/health", NewHealthHandlerWithOptions(base, nil, HealthOptions{
			RuntimeProvider: func() *RuntimeHealth {
				return &RuntimeHealth{
					Backend:              testTEIBackend,
					Model:                testModelID,
					Dimensions:           1024,
					MaxInputLengthTokens: 2048,
					Device:               "cuda",
				}
			},
		}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		body := decodeDeepHealth(t, w)
		if body.Device != "cuda" {
			t.Fatalf("top-level device = %q, want cuda", body.Device)
		}
		if body.Runtime == nil || body.Runtime.Device != "cuda" || body.Runtime.MaxInputLengthTokens != 2048 {
			t.Fatalf("provider runtime metadata = %+v, want cuda device and 2048 max input", body.Runtime)
		}
	})
}

func TestDeepHealthReportsOKWhenReady(t *testing.T) {
	state := lifecycle.NewState()
	state.MarkWarmupDone()
	w := serveDeepHealth(state)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	body := decodeDeepHealth(t, w)
	if body.Status != healthStatusOK {
		t.Fatalf("health status = %q, want %q", body.Status, healthStatusOK)
	}
	if !body.ModelLoaded || !body.WarmupDone {
		t.Fatalf("model_loaded=%v warmup_done=%v, want true/true", body.ModelLoaded, body.WarmupDone)
	}
}

func TestDeepHealthReportsDegradedBeforeWarmup(t *testing.T) {
	state := lifecycle.NewState()
	w := serveDeepHealth(state)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusServiceUnavailable, w.Body.String())
	}
	body := decodeDeepHealth(t, w)
	if body.Status != healthStatusDegraded {
		t.Fatalf("health status = %q, want %q", body.Status, healthStatusDegraded)
	}
	if body.ModelLoaded || body.WarmupDone {
		t.Fatalf("model_loaded=%v warmup_done=%v, want false/false", body.ModelLoaded, body.WarmupDone)
	}
}

func TestDeepHealthReportsDownDuringShutdown(t *testing.T) {
	state := lifecycle.NewState()
	state.MarkWarmupDone()
	state.BeginShutdown()
	w := serveDeepHealth(state)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusServiceUnavailable, w.Body.String())
	}
	body := decodeDeepHealth(t, w)
	if body.Status != healthStatusDown {
		t.Fatalf("health status = %q, want %q", body.Status, healthStatusDown)
	}
	if body.ModelLoaded {
		t.Fatal("model_loaded should be false during shutdown")
	}
	if !body.WarmupDone {
		t.Fatal("warmup_done should remain true during shutdown")
	}
}

func TestDeepHealthIncludesLastInferenceAt(t *testing.T) {
	state := lifecycle.NewState()
	state.MarkWarmupDone()
	state.MarkInferenceSuccess()
	w := serveDeepHealth(state)

	body := decodeDeepHealth(t, w)
	if body.LastInferenceAt == nil || *body.LastInferenceAt == "" {
		t.Fatalf("last_inference_at missing: %#v", body.LastInferenceAt)
	}
}

func TestDeepHealthReportsLastErrorCapacityAndDependencies(t *testing.T) {
	state := lifecycle.NewState()
	state.SetLastError(errTestHealthBoom{})
	capacity := int64(7)
	runtime := &RuntimeHealth{Backend: testTEIBackend, Model: testModelID, Dimensions: 1024, ProductionDefault: true, CacheNamespace: testCacheNamespace}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/health", NewHealthHandlerWithOptions(runtime, state, HealthOptions{
		InFlightCapacity: &capacity,
		Dependencies: &DependencyChecks{
			TEI: DependencyProbeFunc(func(_ context.Context) DependencyStatus {
				return DependencyStatus{Reachable: true, LatencyMS: 3.5}
			}),
			Valkey: DependencyProbeFunc(func(_ context.Context) DependencyStatus {
				return DependencyStatus{Reachable: false, LatencyMS: 1.2, Namespace: testCacheNamespace, Error: "dial refused"}
			}),
		},
	}))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", w.Code, w.Body.String())
	}
	body := decodeDeepHealth(t, w)
	if body.LastError == nil || body.LastError.Code != "lifecycle_error" || body.LastError.Message != "boom" || body.LastError.At == "" {
		t.Fatalf("last_error = %+v, want lifecycle_error boom with timestamp", body.LastError)
	}
	if body.InFlightCapacity == nil || *body.InFlightCapacity != 7 {
		t.Fatalf("in_flight_capacity = %+v, want 7", body.InFlightCapacity)
	}
	if body.Dependencies == nil || body.Dependencies.TEI == nil || !body.Dependencies.TEI.Reachable {
		t.Fatalf("tei dependency = %+v", body.Dependencies)
	}
	if body.Dependencies.Valkey == nil || body.Dependencies.Valkey.Reachable || body.Dependencies.Valkey.Namespace != testCacheNamespace || body.Dependencies.Valkey.Error == "" {
		t.Fatalf("valkey dependency = %+v", body.Dependencies.Valkey)
	}
}

func TestDependencyChecksRunConcurrently(t *testing.T) {
	teiEntered := make(chan struct{})
	valkeyEntered := make(chan struct{})
	checks := &DependencyChecks{
		TEI: DependencyProbeFunc(func(ctx context.Context) DependencyStatus {
			close(teiEntered)
			select {
			case <-valkeyEntered:
				return DependencyStatus{Reachable: true, LatencyMS: 1}
			case <-ctx.Done():
				return DependencyStatus{Reachable: false, Error: ctx.Err().Error()}
			}
		}),
		Valkey: DependencyProbeFunc(func(ctx context.Context) DependencyStatus {
			close(valkeyEntered)
			select {
			case <-teiEntered:
				return DependencyStatus{Reachable: true, LatencyMS: 1}
			case <-ctx.Done():
				return DependencyStatus{Reachable: false, Error: ctx.Err().Error()}
			}
		}),
	}

	deps := checks.Check(context.Background(), 500*time.Millisecond)
	if deps == nil || deps.TEI == nil || deps.Valkey == nil {
		t.Fatalf("deps = %+v, want both TEI and Valkey populated", deps)
	}
	if !deps.TEI.Reachable || !deps.Valkey.Reachable {
		t.Fatalf("expected concurrent rendezvous to succeed, got tei=%+v valkey=%+v", deps.TEI, deps.Valkey)
	}
}

func TestDependencyChecksTimedOutTEIDoesNotBlockFastValkey(t *testing.T) {
	checks := &DependencyChecks{
		TEI: DependencyProbeFunc(func(ctx context.Context) DependencyStatus {
			<-ctx.Done()
			return DependencyStatus{Reachable: false, Error: ctx.Err().Error()}
		}),
		Valkey: DependencyProbeFunc(func(_ context.Context) DependencyStatus {
			return DependencyStatus{Reachable: true, LatencyMS: 1.0}
		}),
	}

	deps := checks.Check(context.Background(), 80*time.Millisecond)
	if deps == nil || deps.TEI == nil || deps.Valkey == nil {
		t.Fatalf("deps = %+v, want both TEI and Valkey populated", deps)
	}
	if deps.TEI.Reachable {
		t.Fatalf("expected TEI unreachable after timeout, got %+v", deps.TEI)
	}
	if !deps.Valkey.Reachable {
		t.Fatalf("expected fast Valkey probe to report reachable=true, got %+v", deps.Valkey)
	}
}

type errTestHealthBoom struct{}

func (errTestHealthBoom) Error() string { return "boom" }

func serveDeepHealth(state *lifecycle.State) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/health", NewHealthHandlerWithState(&RuntimeHealth{Backend: testTEIBackend, Model: testModelID}, state))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
	return w
}

func decodeDeepHealth(t *testing.T, w *httptest.ResponseRecorder) DeepHealthResponse {
	t.Helper()
	var body DeepHealthResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal deep health response: %v", err)
	}
	return body
}

func TestHealthRuntimeProviderPopulatesAfterDependencyProbe(t *testing.T) {
	gin.SetMode(gin.TestMode)
	discovered := false
	state := lifecycle.NewState()
	state.MarkWarmupDone()
	r := gin.New()
	r.GET("/health", NewHealthHandlerWithOptions(nil, state, HealthOptions{
		Dependencies: &DependencyChecks{
			TEI: DependencyProbeFunc(func(_ context.Context) DependencyStatus {
				discovered = true
				return DependencyStatus{Reachable: true, LatencyMS: 1.5}
			}),
		},
		RuntimeProvider: func() *RuntimeHealth {
			maxBatch := 0
			recommended := 32
			if discovered {
				maxBatch = 4
				recommended = 4
			}
			return &RuntimeHealth{
				Backend:                testTEIBackend,
				Model:                  testModelID,
				Dimensions:             1024,
				ProductionDefault:      true,
				MaxBatchRequests:       maxBatch,
				MaxClientBatchSize:     32,
				MaxBatchTokens:         8192,
				RecommendedBatchSize:   recommended,
				UpstreamTimeoutSeconds: 30,
			}
		},
	}))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	body := decodeDeepHealth(t, w)
	if body.Runtime == nil {
		t.Fatal("runtime block missing")
	}
	if body.Runtime.MaxBatchRequests != 4 || body.Runtime.MaxClientBatchSize != 32 || body.Runtime.MaxBatchTokens != 8192 || body.Runtime.RecommendedBatchSize != 4 || body.Runtime.UpstreamTimeoutSeconds != 30 {
		t.Fatalf("unexpected runtime capabilities: %+v", body.Runtime)
	}
}

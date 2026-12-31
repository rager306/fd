package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"fd-api/batch"
	"fd-api/buildinfo"
	"fd-api/lifecycle"

	"github.com/gin-gonic/gin"
)

func TestHelpHandlerJSONDefaultAndLiveMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	state := lifecycle.NewState()
	state.MarkWarmupDone()

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Header("Vary", "Origin")
		c.Next()
	})
	r.GET("/help", NewHelpHandler(HelpOptions{
		BuildInfo: buildinfo.Info{Version: "2.1.0", Model: "deepvk/USER-bge-m3"},
		Runtime: &RuntimeHealth{
			Backend:        "tei",
			Model:          "deepvk/USER-bge-m3",
			Dimensions:     1024,
			CacheNamespace: "v2:test",
		},
		State:               state,
		QueueEnabled:        true,
		BatchEnabled:        true,
		CoalescingEnabled:   true,
		RateLimitingEnabled: true,
		TracesEnabled:       true,
		MaxInFlightCapacity: 64,
		ValkeyConfigured:    true,
	}))

	req := httptest.NewRequest(http.MethodGet, "/help", http.NoBody)
	req.Header.Set("Accept", "*/*")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	varyValues := w.Header().Values("Vary")
	if !slices.Contains(varyValues, "Origin") || !slices.Contains(varyValues, "Accept") {
		t.Fatalf("Vary = %v, want both Origin and Accept", varyValues)
	}

	var resp HelpResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal HelpResponse: %v", err)
	}
	assertHelpRuntimeAndFeatures(t, resp)
	assertHelpLimits(t, resp.Limits)
	if len(resp.Endpoints) == 0 || len(resp.Headers) == 0 || len(resp.Errors) == 0 || len(resp.QuickStart) == 0 {
		t.Fatalf("expected non-empty sections in HelpResponse")
	}
}

func assertHelpRuntimeAndFeatures(t *testing.T, resp HelpResponse) {
	t.Helper()
	if resp.Service != "fd-api" || resp.Version != "2.1.0" {
		t.Fatalf("service/version = %q/%q, want fd-api/2.1.0", resp.Service, resp.Version)
	}
	if !resp.Runtime.Ready || !resp.Runtime.WarmupDone || resp.Runtime.ShuttingDown {
		t.Fatalf("unexpected runtime state: %+v", resp.Runtime)
	}
	if resp.Runtime.CacheNamespace != "v2:test" || resp.Runtime.Model != helpDefaultModelID {
		t.Fatalf("unexpected runtime metadata: %+v", resp.Runtime)
	}
	if resp.Runtime.MaxInputTokens != defaultModelMaxInputLengthTokens {
		t.Fatalf("runtime.max_input_tokens = %d, want %d", resp.Runtime.MaxInputTokens, defaultModelMaxInputLengthTokens)
	}
	wantFeatures := HelpFeatures{
		QueueEnabled:        true,
		BatchEnabled:        true,
		CoalescingEnabled:   true,
		RateLimitingEnabled: true,
		TracesEnabled:       true,
		MaxInFlight:         64,
		L1CacheEnabled:      true,
		L2ValkeyConfigured:  true,
	}
	if resp.Features != wantFeatures {
		t.Fatalf("features = %+v, want %+v", resp.Features, wantFeatures)
	}
}

func assertHelpLimits(t *testing.T, got HelpLimits) {
	t.Helper()
	want := HelpLimits{
		MaxRequestBodyBytes:      MaxRequestBodyBytes,
		EmbeddingsMaxInputs:      MaxEmbeddingsBatchSize,
		EmbeddingsMaxTotalChars:  MaxTotalInputChars,
		EmbeddingsMaxUserBytes:   MaxUserIDChars,
		EmbeddingsTEIChunkSize:   defaultModelMaxBatchSize,
		V1BatchMaxGroups:         maxV1BatchGroups,
		V1BatchMaxInputsPerGroup: maxV1BatchInputs,
		LegacyBatchMaxInputs:     maxLegacyBatchInputs,
		BatchMaxCharsPerInput:    maxBatchInputChars,
		CacheDeleteMaxInputs:     MaxEmbeddingsBatchSize,
		BatchMaxFileBytes:        batch.DefaultMaxFileBytes,
		BatchMaxIngestBytes:      batch.ResolveMaxIngestBytes(batch.DefaultMaxFileBytes),
		BatchMaxStorageBytes:     batch.DefaultMaxStorageBytes,
		BatchMaxRequests:         batch.DefaultMaxRequestsPerBatch,
		BatchLocalAutoMaxTexts:   batch.DefaultLocalAutoMaxTexts,
	}
	if got != want {
		t.Fatalf("limits = %+v, want %+v", got, want)
	}
}

func TestHelpHandlerReportsLiveInputTokensAndCustomBatchLimits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	state := lifecycle.NewState()
	state.MarkWarmupDone()
	r := gin.New()
	r.GET("/help", NewHelpHandler(HelpOptions{
		BuildInfo: buildinfo.Info{Version: "2.1.0", Model: "deepvk/USER-bge-m3"},
		Runtime: &RuntimeHealth{
			Backend:              "tei",
			Model:                "deepvk/USER-bge-m3",
			Dimensions:           1024,
			MaxInputLengthTokens: 4096,
		},
		State:                  state,
		BatchEnabled:           true,
		BatchMaxFileBytes:      111222333,
		BatchMaxIngestBytes:    222333444,
		BatchMaxStorageBytes:   444555666,
		BatchMaxRequests:       777888,
		BatchLocalAutoMaxTexts: 19,
	}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/help", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	var resp HelpResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal HelpResponse: %v", err)
	}
	if resp.Runtime.MaxInputTokens != 4096 {
		t.Fatalf("runtime.max_input_tokens = %d, want 4096", resp.Runtime.MaxInputTokens)
	}
	gotBatch := []int64{
		resp.Limits.BatchMaxFileBytes,
		resp.Limits.BatchMaxIngestBytes,
		resp.Limits.BatchMaxStorageBytes,
		int64(resp.Limits.BatchMaxRequests),
		int64(resp.Limits.BatchLocalAutoMaxTexts),
	}
	wantBatch := []int64{111222333, 222333444, 444555666, 777888, 19}
	if !slices.Equal(gotBatch, wantBatch) {
		t.Fatalf("batch limits = %+v, want %+v", resp.Limits, wantBatch)
	}

	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal raw HelpResponse: %v", err)
	}
	runtimeMap, ok := raw["runtime"].(map[string]any)
	if !ok {
		t.Fatalf("runtime object missing: %#v", raw["runtime"])
	}
	if got := runtimeMap["max_input_tokens"]; got != float64(4096) {
		t.Fatalf("runtime.max_input_tokens = %#v, want 4096", got)
	}
	limitsMap, ok := raw["limits"].(map[string]any)
	if !ok {
		t.Fatalf("limits object missing: %#v", raw["limits"])
	}
	for key, want := range map[string]float64{
		"batch_max_file_bytes":       111222333,
		"batch_max_ingest_bytes":     222333444,
		"batch_max_storage_bytes":    444555666,
		"batch_max_requests":         777888,
		"batch_local_auto_max_texts": 19,
	} {
		if got := limitsMap[key]; got != want {
			t.Fatalf("limits.%s = %#v, want %v", key, got, want)
		}
	}
}

func TestHelpHandlerBatchDisabledOmitsBatchLimits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/help", NewHelpHandler(HelpOptions{
		BuildInfo:              buildinfo.Info{Version: "2.1.0", Model: "deepvk/USER-bge-m3"},
		BatchEnabled:           false,
		BatchMaxFileBytes:      111222333,
		BatchMaxIngestBytes:    222333444,
		BatchMaxStorageBytes:   444555666,
		BatchMaxRequests:       777888,
		BatchLocalAutoMaxTexts: 19,
	}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/help", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	var resp HelpResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal HelpResponse: %v", err)
	}
	if resp.Features.BatchEnabled {
		t.Fatal("batch_enabled should be false")
	}
	gotBatch := []int64{
		resp.Limits.BatchMaxFileBytes,
		resp.Limits.BatchMaxIngestBytes,
		resp.Limits.BatchMaxStorageBytes,
		int64(resp.Limits.BatchMaxRequests),
		int64(resp.Limits.BatchLocalAutoMaxTexts),
	}
	if !slices.Equal(gotBatch, []int64{0, 0, 0, 0, 0}) {
		t.Fatalf("disabled batch limits = %+v, want all zero", resp.Limits)
	}

	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal raw HelpResponse: %v", err)
	}
	limitsMap, ok := raw["limits"].(map[string]any)
	if !ok {
		t.Fatalf("limits object missing: %#v", raw["limits"])
	}
	for _, key := range []string{"batch_max_file_bytes", "batch_max_ingest_bytes", "batch_max_storage_bytes", "batch_max_requests", "batch_local_auto_max_texts"} {
		if _, exists := limitsMap[key]; exists {
			t.Fatalf("limits.%s present when batch disabled: %#v", key, limitsMap[key])
		}
	}
}

func TestHelpHandlerTextIncludesBatchLimitsWhenEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/help", NewHelpHandler(HelpOptions{
		BuildInfo:              buildinfo.Info{Version: "2.1.0", Model: "deepvk/USER-bge-m3"},
		Runtime:                &RuntimeHealth{Backend: "tei", Model: "deepvk/USER-bge-m3", MaxInputLengthTokens: 4096},
		BatchEnabled:           true,
		BatchMaxFileBytes:      111222333,
		BatchMaxIngestBytes:    222333444,
		BatchMaxStorageBytes:   444555666,
		BatchMaxRequests:       777888,
		BatchLocalAutoMaxTexts: 19,
	}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/help?format=text", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	limitsStart := strings.Index(body, "LIMITS")
	endpointsStart := strings.Index(body, "ENDPOINTS")
	if limitsStart < 0 || endpointsStart < 0 || endpointsStart <= limitsStart {
		t.Fatalf("text help missing LIMITS/ENDPOINTS sections: %s", body)
	}
	limitsSection := strings.ToLower(body[limitsStart:endpointsStart])
	for _, needle := range []string{"batch", "111222333", "222333444", "444555666", "777888", "19"} {
		if !strings.Contains(limitsSection, needle) {
			t.Fatalf("LIMITS text missing %q: %s", needle, limitsSection)
		}
	}
	for _, label := range []string{"file", "ingest", "storage", "request", "local"} {
		if !strings.Contains(limitsSection, label) {
			t.Fatalf("LIMITS text missing batch label %q: %s", label, limitsSection)
		}
	}
	if !strings.Contains(body, "max_input:") || !strings.Contains(body, "4096 tokens") {
		t.Fatalf("text help missing live max_input tokens: %s", body)
	}
}

func TestHelpHandlerContentNegotiationAndDisabledQueueState(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Header("Vary", "Origin")
		c.Next()
	})
	r.GET("/help", NewHelpHandler(HelpOptions{
		BuildInfo:    buildinfo.Info{Version: "dev", Model: "deepvk/USER-bge-m3"},
		QueueEnabled: false,
	}))

	cases := []struct {
		name     string
		target   string
		accept   string
		wantText bool
	}{
		{name: "query_text", target: "/help?format=text", accept: "application/json", wantText: true},
		{name: "query_json_overrides_accept", target: "/help?format=json", accept: "text/plain", wantText: false},
		{name: "accept_plain_text", target: "/help", accept: "text/plain", wantText: true},
		{name: "accept_plain_with_charset", target: "/help", accept: "text/plain; charset=utf-8", wantText: true},
		{name: "accept_plain_preferred_by_q", target: "/help", accept: "application/json;q=0.5, text/plain;q=0.9", wantText: true},
		{name: "accept_json_preferred_by_q", target: "/help", accept: "application/json;q=0.9, text/plain;q=0.5", wantText: false},
		{name: "accept_wildcard_defaults_json", target: "/help", accept: "*/*", wantText: false},
		{name: "accept_plain_q_zero_defaults_json", target: "/help", accept: "text/plain;q=0", wantText: false},
		{name: "accept_plain_q_invalid_defaults_json", target: "/help", accept: "text/plain;q=abc", wantText: false},
		{name: "accept_plain_q_nan_defaults_json", target: "/help", accept: "text/plain;q=NaN", wantText: false},
		{name: "accept_plain_q_inf_defaults_json", target: "/help", accept: "application/json;q=1, text/plain;q=Inf", wantText: false},
		{name: "accept_plain_q_gt_one_defaults_json", target: "/help", accept: "application/json;q=1, text/plain;q=2.0", wantText: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, http.NoBody)
			if tc.accept != "" {
				req.Header.Set("Accept", tc.accept)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", w.Code)
			}
			ct := w.Header().Get("Content-Type")
			if tc.wantText {
				if !strings.Contains(ct, "text/plain") {
					t.Fatalf("Content-Type = %q, want text/plain", ct)
				}
				body := w.Body.String()
				for _, needle := range []string{"RUNTIME", "ENDPOINTS", "LIMITS", "QUICK START", "[disabled]", "$FD_API_KEY", "/v1/embeddings"} {
					if !strings.Contains(body, needle) {
						t.Fatalf("text help missing %q", needle)
					}
				}
				return
			}
			if !strings.Contains(ct, "application/json") {
				t.Fatalf("Content-Type = %q, want application/json", ct)
			}
			var resp HelpResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal HelpResponse: %v", err)
			}
			for _, ep := range resp.Endpoints {
				if strings.HasPrefix(ep.Path, "/v1/queue") && ep.Enabled {
					t.Fatalf("queue route %s should report enabled=false when QueueEnabled=false", ep.Path)
				}
			}
		})
	}
}

func TestHelpHandlerReflectsLiveRuntimeBatchGuidanceAnd504Error(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/help", NewHelpHandler(HelpOptions{
		RuntimeProvider: func() *RuntimeHealth {
			return &RuntimeHealth{
				Backend:                "tei",
				Model:                  "deepvk/USER-bge-m3",
				Dimensions:             1024,
				MaxBatchRequests:       4,
				MaxClientBatchSize:     32,
				RecommendedBatchSize:   4,
				UpstreamTimeoutSeconds: 30,
			}
		},
	}))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/help", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp HelpResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Runtime.MaxBatchRequests != 4 || resp.Runtime.RecommendedBatchSize != 4 || resp.Runtime.UpstreamTimeoutSeconds != 30 {
		t.Fatalf("unexpected help runtime guidance: %+v", resp.Runtime)
	}
	if resp.Limits.EmbeddingsTEIChunkSize != 4 {
		t.Fatalf("limits.embeddings_tei_chunk_size = %d, want 4", resp.Limits.EmbeddingsTEIChunkSize)
	}
	found504 := false
	for _, eg := range resp.Errors {
		if eg.Status == http.StatusGatewayTimeout && slices.Contains(eg.Codes, CodeRequestTimeout) {
			found504 = true
		}
	}
	if !found504 {
		t.Fatalf("expected 504 %q in help errors: %+v", CodeRequestTimeout, resp.Errors)
	}

	wText := httptest.NewRecorder()
	r.ServeHTTP(wText, httptest.NewRequest(http.MethodGet, "/help?format=text", http.NoBody))
	if !strings.Contains(wText.Body.String(), "recommended=4 max_batch_requests=4") {
		t.Fatalf("text help missing batch_guidance: %s", wText.Body.String())
	}
}

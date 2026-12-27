package observability

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"fd-api/handlers"
	"fd-api/internal/reqctx"
	"fd-api/middleware"

	"github.com/gin-gonic/gin"
)

func TestNewTraceStoreFromEnvBooleanTokens(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  bool
	}{
		{"default", "", true},
		{"one", "1", true},
		{"true", "true", true},
		{"yes", " yes ", true},
		{"off", "off", false},
		{"zero", "0", false},
		{"unknown_preserves_default", "bogus", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FD_TRACES_ENABLED", tc.value)
			if got := NewTraceStoreFromEnv().Enabled(); got != tc.want {
				t.Fatalf("FD_TRACES_ENABLED=%q Enabled()=%v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestTraceStoreRecordsRecentRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewTraceStore(defaultTraceCapacity, true)
	r := gin.New()
	r.Use(store.Middleware("test-model"))
	r.GET("/request/:id", func(c *gin.Context) {
		id := c.Param("id")
		c.Header("X-Request-Id", "req-"+id)
		c.Header("X-Model-Id", "test-model")
		c.Header("X-Dimensions", "1024")
		c.JSON(http.StatusOK, gin.H{"id": id})
	})
	r.GET("/v1/traces", store.Handler())

	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/request/"+strconv.Itoa(i), http.NoBody)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i, w.Code)
		}
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/traces", http.NoBody)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("traces status = %d, want 200", w.Code)
	}
	var entries []TraceEntry
	if err := json.Unmarshal(w.Body.Bytes(), &entries); err != nil {
		t.Fatalf("unmarshal traces: %v", err)
	}
	if len(entries) != 5 {
		t.Fatalf("entries = %d, want 5", len(entries))
	}
	for i, entry := range entries {
		if entry.Timestamp.IsZero() {
			t.Fatalf("entry %d timestamp is zero", i)
		}
		if entry.Status != http.StatusOK {
			t.Fatalf("entry %d status = %d, want 200", i, entry.Status)
		}
		if entry.ModelID != "test-model" {
			t.Fatalf("entry %d model_id = %q, want test-model", i, entry.ModelID)
		}
		if entry.RequestID != "req-"+strconv.Itoa(i) {
			t.Fatalf("entry %d request_id = %q", i, entry.RequestID)
		}
		if entry.Path != "/request/"+strconv.Itoa(i) {
			t.Fatalf("entry %d path = %q", i, entry.Path)
		}
		if entry.Dimensions != 1024 {
			t.Fatalf("entry %d dimensions = %d, want 1024", i, entry.Dimensions)
		}
		if entry.LatencyMS < 0 {
			t.Fatalf("entry %d latency_ms = %d, want >= 0", i, entry.LatencyMS)
		}
	}
}

func TestTraceStoreRecordsDecisionContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewTraceStore(10, true)
	r := gin.New()
	r.Use(store.Middleware("test-model"))
	r.POST("/v1/embeddings", func(c *gin.Context) {
		c.Header("X-Request-Id", "req-decision")
		c.Header("X-Cache", "MISS")
		c.Header("X-Dimensions", "512")
		reqctx.RecordInputCount(c.Request.Context(), 3)
		reqctx.RecordTEIAttempt(c.Request.Context(), 10*time.Millisecond)
		reqctx.RecordTEIAttempt(c.Request.Context(), 15*time.Millisecond)
		handlers.WriteError(c, handlers.CodeRequestTimeout, "", "timed out")
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{}`)))
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", w.Code)
	}
	entries := store.Snapshot()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Route != "/v1/embeddings" || entry.Path != "/v1/embeddings" {
		t.Fatalf("route/path = (%q, %q), want /v1/embeddings", entry.Route, entry.Path)
	}
	if entry.Cache != "MISS" {
		t.Fatalf("cache = %q, want MISS", entry.Cache)
	}
	if entry.ErrorCode != handlers.CodeRequestTimeout {
		t.Fatalf("error_code = %q, want %q", entry.ErrorCode, handlers.CodeRequestTimeout)
	}
	if entry.InputCount != 3 {
		t.Fatalf("input_count = %d, want 3", entry.InputCount)
	}
	if entry.TEIAttempts != 2 || entry.TEIDurationMS != 25 {
		t.Fatalf("tei attempts/duration = (%d, %d), want (2, 25)", entry.TEIAttempts, entry.TEIDurationMS)
	}
}

func TestTraceStoreCapturesValidatedInputCount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewTraceStore(10, true)
	r := gin.New()
	r.Use(store.Middleware("test-model"))
	r.POST("/v1/embeddings", middleware.ValidateEmbeddingsRequest(), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"input":["a","b","c"]}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	entries := store.Snapshot()
	if len(entries) != 1 || entries[0].InputCount != 3 {
		t.Fatalf("trace entries = %+v, want one entry with input_count=3", entries)
	}
}

func TestTraceStoreRingKeepsLastEntries(t *testing.T) {
	store := NewTraceStore(3, true)
	for i := 0; i < 5; i++ {
		store.Add(TraceEntry{Path: "/" + strconv.Itoa(i)})
	}
	entries := store.Snapshot()
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	for i, want := range []string{"/2", "/3", "/4"} {
		if entries[i].Path != want {
			t.Fatalf("entry %d path = %q, want %q", i, entries[i].Path, want)
		}
	}
}

func TestTraceStoreDisabledRecordsNothing(t *testing.T) {
	store := NewTraceStore(3, false)
	if store.entries != nil {
		t.Fatal("disabled TraceStore should not allocate backing slice")
	}
	store.Add(TraceEntry{Path: "/x"})
	entries := store.Snapshot()
	if entries == nil || len(entries) != 0 {
		t.Fatalf("disabled store entries = %#v, want non-nil empty slice", entries)
	}
}

func TestTraceStoreSkipsProbesAndCapsFieldLengths(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewTraceStore(10, true)
	r := gin.New()
	r.Use(store.Middleware("test-model"))
	probes := []string{"/live", "/ready", tracePathHealth, "/v1/healthcheck", "/metrics"}
	for _, probe := range probes {
		r.GET(probe, func(c *gin.Context) { c.Status(http.StatusOK) })
	}
	r.GET("/work/*any", func(c *gin.Context) {
		c.Header("X-Request-Id", strings.Repeat("я", 200))
		c.Status(http.StatusOK)
	})

	for _, probe := range probes {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, probe, http.NoBody))
	}
	if got := len(store.Snapshot()); got != 0 {
		t.Fatalf("probe requests recorded %d traces, want 0", got)
	}

	w := httptest.NewRecorder()
	longPath := "/work/" + strings.Repeat("a", 500)
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, longPath, http.NoBody))
	entries := store.Snapshot()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if len(entries[0].RequestID) > maxTraceRequestIDBytes || !utf8.ValidString(entries[0].RequestID) {
		t.Fatalf("RequestID len=%d valid=%v", len(entries[0].RequestID), utf8.ValidString(entries[0].RequestID))
	}
	if len(entries[0].Path) > maxTracePathBytes || !utf8.ValidString(entries[0].Path) {
		t.Fatalf("Path len=%d valid=%v", len(entries[0].Path), utf8.ValidString(entries[0].Path))
	}
}

func TestTruncateUTF8CloneHandlesMultibyteBoundariesAndInvalidBytes(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		maxBytes int
		want     string
	}{
		{name: "non_positive_limit", input: "abc", maxBytes: 0, want: ""},
		{name: "valid_ascii_short", input: "req-123", maxBytes: 128, want: "req-123"},
		{name: "odd_offset_2byte_rune", input: "a" + strings.Repeat("я", 100), maxBytes: 128, want: "a" + strings.Repeat("я", 63)},
		{name: "3byte_rune_boundary", input: "€€€", maxBytes: 7, want: "€€"},
		{name: "4byte_rune_boundary", input: "a😀😀", maxBytes: 6, want: "a😀"},
		{name: "invalid_run_collapsed", input: "\xff\xfeabc", maxBytes: 10, want: "?abc"},
		{name: "invalid_bytes_truncated_at_cap", input: "a\xff\xfe\xfdb" + strings.Repeat("\xff", 1000), maxBytes: 3, want: "a?b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateUTF8Clone(tc.input, tc.maxBytes)
			if got != tc.want {
				t.Fatalf("truncateUTF8Clone(%q, %d) = %q (len %d), want %q (len %d)", tc.input, tc.maxBytes, got, len(got), tc.want, len(tc.want))
			}
			if len(got) > max(tc.maxBytes, 0) || !utf8.ValidString(got) {
				t.Fatalf("invalid result %q: len=%d valid=%v", got, len(got), utf8.ValidString(got))
			}
		})
	}
}

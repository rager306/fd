package observability

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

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
	for _, probe := range []string{"/live", "/ready", "/health", "/v1/healthcheck", "/metrics"} {
		r.GET(probe, func(c *gin.Context) { c.Status(http.StatusOK) })
	}
	r.GET("/work/*any", func(c *gin.Context) {
		c.Header("X-Request-Id", strings.Repeat("я", 200))
		c.Status(http.StatusOK)
	})

	for _, probe := range []string{"/live", "/ready", "/health", "/v1/healthcheck", "/metrics"} {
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

package observability

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fd-api/handlers"
	"fd-api/internal/reqctx"

	"github.com/gin-gonic/gin"
)

const (
	defaultTraceCapacity   = 100
	maxTraceRequestIDBytes = 128
	maxTracePathBytes      = 256
	tracePathHealth        = "/health"
)

// TraceEntry is one request trace exposed by GET /v1/traces.
type TraceEntry struct {
	Timestamp     time.Time `json:"timestamp"`
	LatencyMS     int64     `json:"latency_ms"`
	Status        int       `json:"status"`
	ModelID       string    `json:"model_id"`
	RequestID     string    `json:"request_id"`
	Path          string    `json:"path"`
	Dimensions    int       `json:"dimensions"`
	Route         string    `json:"route"`
	Cache         string    `json:"cache"`
	ErrorCode     string    `json:"error_code"`
	InputCount    int       `json:"input_count"`
	TEIAttempts   int       `json:"tei_attempts"`
	TEIDurationMS int64     `json:"tei_duration_ms"`
}

// TraceStore keeps a concurrency-safe ring buffer of recent request traces.
type TraceStore struct {
	mu       sync.Mutex
	entries  []TraceEntry
	next     int
	filled   bool
	capacity int
	enabled  bool
}

// NewTraceStore creates a trace ring buffer. Non-positive capacity uses 100.
// When enabled is false, no backing slice is allocated.
func NewTraceStore(capacity int, enabled bool) *TraceStore {
	if capacity <= 0 {
		capacity = defaultTraceCapacity
	}
	var entries []TraceEntry
	if enabled {
		entries = make([]TraceEntry, capacity)
	}
	return &TraceStore{entries: entries, capacity: capacity, enabled: enabled}
}

// NewTraceStoreFromEnv creates the default store. FD_TRACES_ENABLED defaults true.
func NewTraceStoreFromEnv() *TraceStore {
	return NewTraceStore(defaultTraceCapacity, tracesEnabledFromEnv())
}

// Enabled reports whether trace recording is active on this store.
func (s *TraceStore) Enabled() bool {
	return s != nil && s.enabled
}

// Middleware records completed requests into the trace ring, excluding
// high-frequency health/metrics probes so they do not evict inference traces.
func (s *TraceStore) Middleware(modelID string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !s.enabled || isSkippedTracePath(c.Request.URL.Path) {
			c.Next()
			return
		}
		stats := reqctx.NewRequestStats()
		c.Request = c.Request.WithContext(reqctx.WithRequestStats(c.Request.Context(), stats))
		started := time.Now()
		c.Next()
		inputCount, teiAttempts, teiDuration := stats.Snapshot()
		s.Add(TraceEntry{
			Timestamp:     time.Now().UTC(),
			LatencyMS:     time.Since(started).Milliseconds(),
			Status:        c.Writer.Status(),
			ModelID:       firstNonEmpty(c.Writer.Header().Get("X-Model-Id"), modelID),
			RequestID:     c.Writer.Header().Get("X-Request-Id"),
			Path:          c.Request.URL.Path,
			Dimensions:    parseDimensionHeader(c.Writer.Header().Get("X-Dimensions")),
			Route:         c.FullPath(),
			Cache:         c.Writer.Header().Get(handlers.HeaderCache),
			ErrorCode:     c.GetString(handlers.ContextKeyErrorCode),
			InputCount:    inputCount,
			TEIAttempts:   teiAttempts,
			TEIDurationMS: teiDuration.Milliseconds(),
		})
	}
}

// Handler returns the current trace entries in chronological order.
func (s *TraceStore) Handler() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, s.Snapshot())
	}
}

// Add appends one trace to the ring buffer, bounding RequestID and Path lengths
// on valid UTF-8 boundaries and cloning substrings to release large buffers.
func (s *TraceStore) Add(entry TraceEntry) {
	if !s.enabled {
		return
	}
	entry.RequestID = truncateUTF8Clone(entry.RequestID, maxTraceRequestIDBytes)
	entry.Path = truncateUTF8Clone(entry.Path, maxTracePathBytes)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[s.next] = entry
	s.next = (s.next + 1) % s.capacity
	if s.next == 0 {
		s.filled = true
	}
}

// Snapshot returns trace entries oldest-first as a non-nil slice.
func (s *TraceStore) Snapshot() []TraceEntry {
	if !s.enabled {
		return []TraceEntry{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.filled {
		out := make([]TraceEntry, s.next)
		copy(out, s.entries[:s.next])
		return out
	}
	out := make([]TraceEntry, 0, s.capacity)
	out = append(out, s.entries[s.next:]...)
	out = append(out, s.entries[:s.next]...)
	return out
}

func isSkippedTracePath(path string) bool {
	switch path {
	case "/v1/traces", "/live", "/ready", tracePathHealth, "/v1/healthcheck", "/metrics":
		return true
	default:
		return false
	}
}

func truncateUTF8Clone(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes && utf8.ValidString(s) {
		return strings.Clone(s)
	}
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	prevInvalid := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			if prevInvalid {
				continue
			}
			if b.Len()+1 > maxBytes {
				break
			}
			b.WriteByte('?')
			prevInvalid = true
			continue
		}
		prevInvalid = false
		if b.Len()+size > maxBytes {
			break
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func tracesEnabledFromEnv() bool {
	value := strings.TrimSpace(os.Getenv("FD_TRACES_ENABLED"))
	return value == "" || strings.EqualFold(value, "true")
}

func parseDimensionHeader(value string) int {
	dimensions, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return dimensions
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

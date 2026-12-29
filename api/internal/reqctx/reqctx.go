// Package reqctx carries request-scoped correlation values across internal
// package boundaries without introducing import cycles.
package reqctx

import (
	"context"
	"sync"
	"time"
)

type requestIDKey struct{}

// WithRequestID returns a derived context carrying requestID.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// RequestIDFromContext returns the request ID stored in ctx, or the empty
// string if none is present or ctx is nil.
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// RequestStats collects per-request observability values across package
// boundaries. All methods are safe for concurrent use and nil-safe.
type RequestStats struct {
	mu          sync.Mutex
	inputCount  int
	teiAttempts int
	teiDuration time.Duration
}

type requestStatsKey struct{}

// NewRequestStats returns an empty per-request telemetry collector.
func NewRequestStats() *RequestStats {
	return &RequestStats{}
}

// WithRequestStats attaches stats to ctx.
func WithRequestStats(ctx context.Context, stats *RequestStats) context.Context {
	return context.WithValue(ctx, requestStatsKey{}, stats)
}

// RequestStatsFromContext returns the request telemetry collector, or nil.
func RequestStatsFromContext(ctx context.Context) *RequestStats {
	if ctx == nil {
		return nil
	}
	stats, _ := ctx.Value(requestStatsKey{}).(*RequestStats)
	return stats
}

// RecordInputCount records the number of embedding inputs accepted by a request.
func RecordInputCount(ctx context.Context, count int) {
	if stats := RequestStatsFromContext(ctx); stats != nil {
		stats.RecordInputCount(count)
	}
}

// RecordTEIAttempt records one outbound TEI HTTP attempt and its duration.
func RecordTEIAttempt(ctx context.Context, duration time.Duration) {
	if stats := RequestStatsFromContext(ctx); stats != nil {
		stats.RecordTEIAttempt(duration)
	}
}

// RecordInputCount stores a positive input count.
func (s *RequestStats) RecordInputCount(count int) {
	if s == nil || count <= 0 {
		return
	}
	s.mu.Lock()
	s.inputCount = count
	s.mu.Unlock()
}

// RecordTEIAttempt accumulates an outbound TEI attempt duration.
func (s *RequestStats) RecordTEIAttempt(duration time.Duration) {
	if s == nil {
		return
	}
	if duration < 0 {
		duration = 0
	}
	s.mu.Lock()
	s.teiAttempts++
	s.teiDuration += duration
	s.mu.Unlock()
}

// AddTEIStats merges TEI attempt totals collected for a shared downstream
// call into this request's stats. Nil receivers are no-ops.
func (s *RequestStats) AddTEIStats(attempts int, duration time.Duration) {
	if s == nil {
		return
	}
	if attempts < 0 {
		attempts = 0
	}
	if duration < 0 {
		duration = 0
	}
	if attempts == 0 && duration == 0 {
		return
	}
	s.mu.Lock()
	s.teiAttempts += attempts
	s.teiDuration += duration
	s.mu.Unlock()
}

// Snapshot returns the collected input count, TEI attempts, and TEI duration.
func (s *RequestStats) Snapshot() (inputCount, teiAttempts int, teiDuration time.Duration) {
	if s == nil {
		return 0, 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inputCount, s.teiAttempts, s.teiDuration
}

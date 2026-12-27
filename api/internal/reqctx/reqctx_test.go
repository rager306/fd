package reqctx

import (
	"context"
	"testing"
	"time"
)

func TestRequestStatsRoundTripAndNilGuards(t *testing.T) {
	//nolint:staticcheck // intentionally testing nil context guards
	RecordInputCount(nil, 3)
	RecordTEIAttempt(context.Background(), time.Millisecond)
	var nilStats *RequestStats
	nilStats.RecordInputCount(1)
	nilStats.RecordTEIAttempt(time.Second)
	nilStats.AddTEIStats(2, time.Second)
	if input, attempts, duration := nilStats.Snapshot(); input != 0 || attempts != 0 || duration != 0 {
		t.Fatalf("nil Snapshot = (%d, %d, %s), want zeros", input, attempts, duration)
	}
	//nolint:staticcheck // intentionally testing nil context guard
	if stats := RequestStatsFromContext(nil); stats != nil {
		t.Fatalf("RequestStatsFromContext(nil) = %#v, want nil", stats)
	}

	stats := NewRequestStats()
	ctx := WithRequestStats(context.Background(), stats)
	RecordInputCount(ctx, 4)
	RecordTEIAttempt(ctx, 10*time.Millisecond)
	RecordTEIAttempt(ctx, 15*time.Millisecond)
	RecordTEIAttempt(ctx, -time.Second)
	stats.AddTEIStats(2, 10*time.Millisecond)
	input, attempts, duration := stats.Snapshot()
	if input != 4 || attempts != 5 || duration != 35*time.Millisecond {
		t.Fatalf("Snapshot = (%d, %d, %s), want (4, 5, 35ms)", input, attempts, duration)
	}
}

func TestRequestIDRoundTrip(t *testing.T) {
	if got := RequestIDFromContext(context.Background()); got != "" {
		t.Fatalf("empty context RequestIDFromContext = %q, want empty", got)
	}
	//nolint:staticcheck // intentionally testing nil context guard
	if got := RequestIDFromContext(nil); got != "" {
		t.Fatalf("nil context RequestIDFromContext = %q, want empty", got)
	}

	ctx := WithRequestID(context.Background(), "req-123")
	if got := RequestIDFromContext(ctx); got != "req-123" {
		t.Fatalf("RequestIDFromContext = %q, want req-123", got)
	}

	cleared := WithRequestID(ctx, "")
	if got := RequestIDFromContext(cleared); got != "" {
		t.Fatalf("cleared RequestIDFromContext = %q, want empty", got)
	}
	if got := RequestIDFromContext(ctx); got != "req-123" {
		t.Fatalf("parent RequestIDFromContext = %q, want req-123", got)
	}
}

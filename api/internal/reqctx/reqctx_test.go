package reqctx

import (
	"context"
	"testing"
)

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

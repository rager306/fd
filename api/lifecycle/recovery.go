package lifecycle

import (
	"context"
	"log/slog"
	"time"

	"fd-api/embed"
)

// StartWarmupRecovery runs a background goroutine that periodically retries
// model warmup after the startup warmup loop has exhausted its attempts.
// It delegates to WarmupController.StartRecovery; callers that also coordinate
// startup and manual POST /warmup triggers should share one WarmupController
// instance instead of calling this standalone helper.
func StartWarmupRecovery(
	ctx context.Context,
	logger *slog.Logger,
	state *State,
	model embed.Embedder,
	timeout, interval time.Duration,
	enabled bool,
) {
	NewWarmupController(ctx, state, model, timeout, logger).StartRecovery(ctx, interval, enabled)
}

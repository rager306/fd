package lifecycle

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"fd-api/embed"
)

const warmupContentionPollInterval = 25 * time.Millisecond

// WarmupRetryPolicy controls startup warmup retry attempts and inter-attempt
// backoff timing.
type WarmupRetryPolicy struct {
	MaxAttempts int
	Backoff     func(attempt int) time.Duration
}

// WarmupController coordinates startup retry warmup, periodic recovery warmup,
// and manual POST /warmup triggers behind a single in-flight guard and a
// shared process-lifetime context.
type WarmupController struct {
	baseCtx      context.Context
	state        *State
	model        embed.Embedder
	timeout      time.Duration
	logger       *slog.Logger
	onWarmupDone func(context.Context)
	inProgress   atomic.Bool

	wgMu    sync.Mutex
	stopped bool
	active  int
	doneCh  chan struct{}
}

// NewWarmupController builds a single-flight warmup coordinator bound to
// baseCtx. A nil baseCtx defaults to context.Background(); a nil logger
// defaults to slog.DiscardHandler.
func NewWarmupController(
	baseCtx context.Context,
	state *State,
	model embed.Embedder,
	timeout time.Duration,
	logger *slog.Logger,
) *WarmupController {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &WarmupController{
		baseCtx: baseCtx,
		state:   state,
		model:   model,
		timeout: timeout,
		logger:  logger,
	}
}

// SetOnWarmupDone registers an optional callback invoked once after PreWarm
// succeeds and before MarkWarmupDone flips readiness to true. Must be called
// during startup before starting warmup goroutines.
func (c *WarmupController) SetOnWarmupDone(fn func(context.Context)) {
	if c == nil {
		return
	}
	c.onWarmupDone = fn
}

// State returns the lifecycle state observed and updated by the controller.
func (c *WarmupController) State() *State {
	if c == nil {
		return nil
	}
	return c.state
}

// InProgress reports whether a PreWarm call is currently executing under this
// controller.
func (c *WarmupController) InProgress() bool {
	return c != nil && c.inProgress.Load()
}

// RunOnce executes a single PreWarm call if no warmup is currently in progress
// and the service is neither already warm nor shutting down. It returns ran=false
// when skipped (already warm, shutting down, cancelled, or another attempt is
// active); callers must not interpret (false, nil) as warmup success.
func (c *WarmupController) RunOnce(ctx context.Context) (ran bool, err error) {
	if c == nil || c.state == nil || c.model == nil || ctx == nil {
		return false, nil
	}
	if c.state.IsWarmupDone() || c.state.IsShuttingDown() {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if !c.inProgress.CompareAndSwap(false, true) {
		return false, nil
	}
	defer c.inProgress.Store(false)

	return c.runAttemptLocked(ctx)
}

func (c *WarmupController) tryStartGoroutine(ctx context.Context) bool {
	c.wgMu.Lock()
	defer c.wgMu.Unlock()
	if c.stopped || c.state.IsShuttingDown() || ctx.Err() != nil {
		return false
	}
	c.active++
	return true
}

func (c *WarmupController) finishGoroutine() {
	c.wgMu.Lock()
	c.active--
	if c.active == 0 && c.doneCh != nil {
		close(c.doneCh)
		c.doneCh = nil
	}
	c.wgMu.Unlock()
}

// Wait prevents new background warmup goroutines from starting and blocks
// until active startup, recovery, and manual warmup goroutines exit or ctx
// expires.
func (c *WarmupController) Wait(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.wgMu.Lock()
	c.stopped = true
	if c.active == 0 {
		c.wgMu.Unlock()
		return nil
	}
	if c.doneCh == nil {
		c.doneCh = make(chan struct{})
	}
	done := c.doneCh
	c.wgMu.Unlock()

	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TriggerAsync starts a single background warmup attempt bound to the
// controller's baseCtx. It acquires the in-flight guard synchronously before
// returning so concurrent /warmup status probes immediately observe progress.
func (c *WarmupController) TriggerAsync() bool {
	if c == nil || c.state == nil || c.model == nil {
		return false
	}
	baseCtx := c.baseCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if c.state.IsWarmupDone() || c.state.IsShuttingDown() || baseCtx.Err() != nil {
		return false
	}
	if !c.inProgress.CompareAndSwap(false, true) {
		return false
	}
	if !c.tryStartGoroutine(baseCtx) {
		c.inProgress.Store(false)
		return false
	}

	go func() {
		defer c.finishGoroutine()
		defer c.inProgress.Store(false)
		_, _ = c.runAttemptLocked(baseCtx)
	}()
	return true
}

func (c *WarmupController) runAttemptLocked(ctx context.Context) (ran bool, err error) {
	if c.state.IsWarmupDone() || c.state.IsShuttingDown() {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	callCtx := ctx
	if c.timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	err = PreWarm(callCtx, c.model)
	if err == nil {
		if c.onWarmupDone != nil {
			hookCtx, hookCancel := context.WithTimeout(ctx, 2*time.Second)
			c.onWarmupDone(hookCtx)
			hookCancel()
		}
		c.state.MarkWarmupDone()
		return true, nil
	}
	if ctx.Err() == nil {
		c.state.SetWarmupError(err)
	}
	return true, err
}

func (c *WarmupController) shouldStop(ctx context.Context) bool {
	return c.state.IsWarmupDone() || c.state.IsShuttingDown() || ctx.Err() != nil
}

// StartStartup launches the bounded startup warmup retry loop coordinated with
// this controller. The in-flight guard is held only during PreWarm attempts,
// allowing manual POST /warmup calls during retry backoff sleeps.
func (c *WarmupController) StartStartup(ctx context.Context, policy WarmupRetryPolicy) {
	if c == nil || c.state == nil || c.model == nil || ctx == nil {
		return
	}
	if policy.MaxAttempts < 1 {
		policy.MaxAttempts = 1
	}
	if policy.Backoff == nil {
		policy.Backoff = func(int) time.Duration { return 0 }
	}

	if !c.tryStartGoroutine(ctx) {
		return
	}
	go func() {
		defer c.finishGoroutine()
		c.runStartupLoop(ctx, policy)
	}()
}

func (c *WarmupController) runStartupLoop(ctx context.Context, policy WarmupRetryPolicy) {
	started := time.Now()
	c.logger.Info("model warmup started", "timeout", c.timeout.String(), "max_attempts", policy.MaxAttempts)
	var lastErr error

	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		if c.shouldStop(ctx) {
			return
		}
		attemptStarted := time.Now()
		ran, err := c.RunOnce(ctx)
		if !ran {
			if c.shouldStop(ctx) {
				return
			}
			// Another warmup (e.g., manual POST /warmup) is active; wait briefly
			// without consuming an attempt or treating ran=false as success.
			if sleepErr := sleepWarmupContext(ctx, warmupContentionPollInterval); sleepErr != nil {
				return
			}
			attempt--
			continue
		}
		if err == nil {
			c.logger.Info("model warmup done", "attempt", attempt, "latency_ms", time.Since(started).Milliseconds())
			return
		}
		if c.shouldStop(ctx) {
			return
		}

		lastErr = err
		c.logger.Warn("model warmup attempt failed",
			"attempt", attempt,
			"max_attempts", policy.MaxAttempts,
			"error", err,
			"latency_ms", time.Since(attemptStarted).Milliseconds(),
		)
		if attempt == policy.MaxAttempts {
			break
		}
		if sleepErr := sleepWarmupContext(ctx, policy.Backoff(attempt)); sleepErr != nil {
			return
		}
	}

	if !c.shouldStop(ctx) {
		c.logger.Error("model warmup failed", "error", lastErr, "attempts", policy.MaxAttempts, "latency_ms", time.Since(started).Milliseconds())
	}
}

// StartRecovery launches the periodic warmup recovery loop coordinated with
// this controller. It exits cleanly on ctx cancellation, warmup completion,
// or service shutdown.
func (c *WarmupController) StartRecovery(ctx context.Context, interval time.Duration, enabled bool) {
	if c == nil || ctx == nil {
		return
	}
	if !enabled {
		c.logger.Info("warmup recovery disabled")
		return
	}
	if interval <= 0 {
		c.logger.Warn("warmup recovery enabled with non-positive interval; disabling", "interval", interval.String())
		return
	}
	if c.state == nil || c.model == nil {
		c.logger.Warn("warmup recovery disabled; state or model is nil")
		return
	}

	if !c.tryStartGoroutine(ctx) {
		return
	}
	go func() {
		defer c.finishGoroutine()
		c.runRecoveryLoop(ctx, interval)
	}()
}

func (c *WarmupController) runRecoveryLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	attempt := 0
	started := time.Now()
	c.logger.Info("warmup recovery started", "interval", interval.String(), "timeout", c.timeout.String())

	for {
		if reason, stop := c.recoveryStopReason(ctx, false); stop {
			c.logRecoveryStopped(reason, attempt, started)
			return
		}

		select {
		case <-ctx.Done():
			c.logRecoveryStopped("context_cancelled", attempt, started)
			return
		case <-ticker.C:
		}

		if reason, stop := c.recoveryStopReason(ctx, true); stop {
			c.logRecoveryStopped(reason, attempt, started)
			return
		}

		attemptStarted := time.Now()
		ran, err := c.RunOnce(ctx)
		if !ran {
			if reason, stop := c.recoveryStopReason(ctx, true); stop {
				c.logRecoveryStopped(reason, attempt, started)
				return
			}
			continue
		}

		attempt++
		latencyMs := time.Since(attemptStarted).Milliseconds()
		if err == nil {
			c.logger.Info("warmup recovery succeeded",
				"attempt", attempt,
				"latency_ms", latencyMs,
				"elapsed_ms", time.Since(started).Milliseconds(),
			)
			return
		}
		if reason, stop := c.recoveryStopReason(ctx, true); stop {
			c.logRecoveryStopped(reason, attempt, started)
			return
		}

		c.logger.Warn("warmup recovery attempt failed",
			"attempt", attempt,
			"error", err,
			"latency_ms", latencyMs,
			"next_interval", interval.String(),
		)
	}
}

func (c *WarmupController) recoveryStopReason(ctx context.Context, afterWait bool) (reason string, stop bool) {
	switch {
	case c.state.IsWarmupDone():
		if afterWait {
			return "warmed_outside_loop", true
		}
		return "already_warm", true
	case c.state.IsShuttingDown():
		return "shutdown", true
	case ctx.Err() != nil:
		return "context_cancelled", true
	default:
		return "", false
	}
}

func (c *WarmupController) logRecoveryStopped(reason string, attempts int, started time.Time) {
	c.logger.Info("warmup recovery stopped",
		"reason", reason,
		"attempts", attempts,
		"elapsed_ms", time.Since(started).Milliseconds(),
	)
}

func sleepWarmupContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

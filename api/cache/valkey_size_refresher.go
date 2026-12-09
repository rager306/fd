package cache

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	defaultValkeySizeRefreshInterval = 30 * time.Second
	defaultValkeySizeScanTimeout     = 5 * time.Second
)

// ValkeySizeRefresher maintains a cached L2 Valkey namespace key count in a
// single background goroutine so /metrics scrapes read the count in O(1)
// without executing synchronous Valkey SCAN commands.
type ValkeySizeRefresher struct {
	sizeFn      func(context.Context) (int, error)
	interval    time.Duration
	scanTimeout time.Duration
	logger      *slog.Logger

	mu         sync.Mutex
	count      int
	flushEpoch uint64

	triggerCh chan struct{}
	cancel    context.CancelFunc
	doneCh    chan struct{}
	stopOnce  sync.Once
}

// NewValkeySizeRefresher starts a background refresher using the default 30s
// refresh interval and 5s per-scan timeout.
func NewValkeySizeRefresher(sizeFn func(context.Context) (int, error), logger *slog.Logger) *ValkeySizeRefresher {
	return NewValkeySizeRefresherWithIntervals(sizeFn, defaultValkeySizeRefreshInterval, defaultValkeySizeScanTimeout, logger)
}

// NewValkeySizeRefresherWithIntervals starts a background refresher with
// explicit refresh and per-scan timeout durations. Non-positive durations fall
// back to the package defaults.
func NewValkeySizeRefresherWithIntervals(
	sizeFn func(context.Context) (int, error),
	interval time.Duration,
	scanTimeout time.Duration,
	logger *slog.Logger,
) *ValkeySizeRefresher {
	if interval <= 0 {
		interval = defaultValkeySizeRefreshInterval
	}
	if scanTimeout <= 0 {
		scanTimeout = defaultValkeySizeScanTimeout
	}
	if logger == nil {
		logger = slog.Default().With("component", "valkey_size_refresher")
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &ValkeySizeRefresher{
		sizeFn:      sizeFn,
		interval:    interval,
		scanTimeout: scanTimeout,
		logger:      logger,
		triggerCh:   make(chan struct{}, 1),
		cancel:      cancel,
		doneCh:      make(chan struct{}),
	}
	if sizeFn == nil {
		close(r.doneCh)
		return r
	}
	go r.run(ctx)
	return r
}

func (r *ValkeySizeRefresher) run(ctx context.Context) {
	defer close(r.doneCh)
	r.refreshOnce(ctx)

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.refreshOnce(ctx)
		case <-r.triggerCh:
			r.refreshOnce(ctx)
			ticker.Reset(r.interval)
		}
	}
}

func (r *ValkeySizeRefresher) refreshOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	r.mu.Lock()
	startEpoch := r.flushEpoch
	r.mu.Unlock()

	scanCtx, cancel := context.WithTimeout(ctx, r.scanTimeout)
	defer cancel()

	n, err := r.sizeFn(scanCtx)
	if err != nil {
		if ctx.Err() == nil {
			r.logger.Warn("valkey size refresh failed", "error", err)
		}
		return
	}

	r.mu.Lock()
	if r.flushEpoch == startEpoch {
		r.count = n
	}
	r.mu.Unlock()
}

// CachedSize returns the latest known L2 namespace key count in O(1) without
// triggering a Valkey SCAN.
func (r *ValkeySizeRefresher) CachedSize() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	n := r.count
	r.mu.Unlock()
	return n
}

// OnFlush notifies the refresher after /v1/cache/flush runs. On a successful
// flush it immediately zeroes the cached count and increments the flush epoch
// so any in-flight scan started before the flush cannot overwrite the post-flush
// state; in all cases it signals an asynchronous recount.
func (r *ValkeySizeRefresher) OnFlush(succeeded bool) {
	if r == nil {
		return
	}
	if succeeded {
		r.mu.Lock()
		r.count = 0
		r.flushEpoch++
		r.mu.Unlock()
	}
	select {
	case r.triggerCh <- struct{}{}:
	default:
	}
}

// Stop cancels the background refresh loop and waits for its goroutine to
// exit. Safe to call multiple times.
func (r *ValkeySizeRefresher) Stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() {
		r.cancel()
		<-r.doneCh
	})
}

package cache

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	defaultRedisSizeRefreshInterval = 30 * time.Second
	defaultRedisSizeScanTimeout     = 5 * time.Second
)

// RedisSizeRefresher maintains a cached L2 Redis namespace key count in a
// single background goroutine so /metrics scrapes read the count in O(1)
// without executing synchronous Redis SCAN commands.
type RedisSizeRefresher struct {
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

// NewRedisSizeRefresher starts a background refresher using the default 30s
// refresh interval and 5s per-scan timeout.
func NewRedisSizeRefresher(sizeFn func(context.Context) (int, error), logger *slog.Logger) *RedisSizeRefresher {
	return NewRedisSizeRefresherWithIntervals(sizeFn, defaultRedisSizeRefreshInterval, defaultRedisSizeScanTimeout, logger)
}

// NewRedisSizeRefresherWithIntervals starts a background refresher with
// explicit refresh and per-scan timeout durations. Non-positive durations fall
// back to the package defaults.
func NewRedisSizeRefresherWithIntervals(
	sizeFn func(context.Context) (int, error),
	interval time.Duration,
	scanTimeout time.Duration,
	logger *slog.Logger,
) *RedisSizeRefresher {
	if interval <= 0 {
		interval = defaultRedisSizeRefreshInterval
	}
	if scanTimeout <= 0 {
		scanTimeout = defaultRedisSizeScanTimeout
	}
	if logger == nil {
		logger = slog.Default().With("component", "redis_size_refresher")
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &RedisSizeRefresher{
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

func (r *RedisSizeRefresher) run(ctx context.Context) {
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

func (r *RedisSizeRefresher) refreshOnce(ctx context.Context) {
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
			r.logger.Warn("redis size refresh failed", "error", err)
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
// triggering a Redis SCAN.
func (r *RedisSizeRefresher) CachedSize() int {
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
func (r *RedisSizeRefresher) OnFlush(succeeded bool) {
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
func (r *RedisSizeRefresher) Stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() {
		r.cancel()
		<-r.doneCh
	})
}

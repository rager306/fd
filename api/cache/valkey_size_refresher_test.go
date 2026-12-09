package cache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitForRefresherCondition(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal(msg)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestValkeySizeRefresher_StartupRefreshAndO1Reads(t *testing.T) {
	var scans atomic.Int32
	r := NewValkeySizeRefresherWithIntervals(func(_ context.Context) (int, error) {
		scans.Add(1)
		return 17, nil
	}, time.Hour, time.Second, discardLogger())
	defer r.Stop()

	waitForRefresherCondition(t, func() bool {
		return r.CachedSize() == 17
	}, "startup async refresh did not populate cached L2 size")

	beforeReads := scans.Load()
	for i := 0; i < 10; i++ {
		if got := r.CachedSize(); got != 17 {
			t.Fatalf("CachedSize = %d, want 17", got)
		}
	}
	if afterReads := scans.Load(); afterReads != beforeReads {
		t.Fatalf("CachedSize triggered extra scans: before=%d after=%d", beforeReads, afterReads)
	}
}

func TestValkeySizeRefresher_RetainsLastGoodCountAndLogsOnErrorOrTimeout(t *testing.T) {
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelWarn}))

	var call atomic.Int32
	r := NewValkeySizeRefresherWithIntervals(func(ctx context.Context) (int, error) {
		switch call.Add(1) {
		case 1:
			return 25, nil
		case 2:
			return 0, errors.New("valkey scan failed")
		default:
			<-ctx.Done()
			return 0, ctx.Err()
		}
	}, 15*time.Millisecond, 20*time.Millisecond, logger)
	defer r.Stop()

	waitForRefresherCondition(t, func() bool {
		logMu.Lock()
		logs := logBuf.String()
		logMu.Unlock()
		return strings.Contains(logs, "valkey scan failed") &&
			strings.Contains(logs, context.DeadlineExceeded.Error())
	}, "refresher did not complete and log both error and timeout scans")

	if got := r.CachedSize(); got != 25 {
		t.Fatalf("CachedSize after error/timeout = %d, want last good count 25", got)
	}
}

func TestValkeySizeRefresher_FlushEpochDiscardsStaleInFlightScan(t *testing.T) {
	scan0Entered := make(chan struct{})
	releaseScan0 := make(chan struct{})
	scan1Entered := make(chan struct{})
	releaseScan1 := make(chan struct{})

	var calls atomic.Int32
	r := NewValkeySizeRefresherWithIntervals(func(_ context.Context) (int, error) {
		switch calls.Add(1) {
		case 1:
			close(scan0Entered)
			<-releaseScan0
			return 42, nil
		case 2:
			close(scan1Entered)
			<-releaseScan1
			return 3, nil
		default:
			return 3, nil
		}
	}, time.Hour, 2*time.Second, discardLogger())
	defer r.Stop()

	select {
	case <-scan0Entered:
	case <-time.After(time.Second):
		t.Fatal("initial scan did not start")
	}

	// Flush succeeds while epoch-0 scan is blocked in flight.
	r.OnFlush(true)
	if got := r.CachedSize(); got != 0 {
		t.Fatalf("CachedSize right after OnFlush(true) = %d, want 0", got)
	}

	// Unblock stale epoch-0 scan returning 42; it must be discarded and the
	// triggered epoch-1 recount must start next.
	close(releaseScan0)
	select {
	case <-scan1Entered:
	case <-time.After(time.Second):
		t.Fatal("triggered post-flush recount did not start")
	}
	if got := r.CachedSize(); got != 0 {
		t.Fatalf("stale pre-flush scan overwrote CachedSize to %d, want 0", got)
	}

	close(releaseScan1)
	waitForRefresherCondition(t, func() bool {
		return r.CachedSize() == 3
	}, "post-flush epoch-1 recount did not publish fresh count 3")
}

func TestValkeySizeRefresher_FailedFlushRecountsWithoutZeroing(t *testing.T) {
	var calls atomic.Int32
	r := NewValkeySizeRefresherWithIntervals(func(_ context.Context) (int, error) {
		if calls.Add(1) == 1 {
			return 19, nil
		}
		return 14, nil
	}, time.Hour, time.Second, discardLogger())
	defer r.Stop()

	waitForRefresherCondition(t, func() bool {
		return r.CachedSize() == 19
	}, "initial count did not reach 19")

	r.OnFlush(false)
	if got := r.CachedSize(); got != 19 && got != 14 {
		t.Fatalf("CachedSize after OnFlush(false) = %d, must not zero to 0", got)
	}
	waitForRefresherCondition(t, func() bool {
		return r.CachedSize() == 14
	}, "failed flush did not trigger recount")
}

func TestValkeySizeRefresher_StopExitsCleanlyDuringInFlightScan(t *testing.T) {
	before := runtime.NumGoroutine()
	inScan := make(chan struct{})
	canceled := make(chan struct{})

	r := NewValkeySizeRefresherWithIntervals(func(ctx context.Context) (int, error) {
		close(inScan)
		<-ctx.Done()
		close(canceled)
		return 0, ctx.Err()
	}, time.Hour, 5*time.Second, discardLogger())

	select {
	case <-inScan:
	case <-time.After(time.Second):
		t.Fatal("scan did not start")
	}

	stopDone := make(chan struct{})
	go func() {
		r.Stop()
		r.Stop() // idempotent
		close(stopDone)
	}()

	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("Stop did not cancel in-flight scan context")
	}
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return cleanly")
	}

	waitForRefresherCondition(t, func() bool {
		return runtime.NumGoroutine() <= before
	}, "refresher goroutine leaked after Stop")
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

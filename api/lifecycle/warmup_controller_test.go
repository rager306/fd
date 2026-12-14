package lifecycle

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWarmupControllerSingleFlightMutualExclusion(t *testing.T) {
	state := NewState()
	entered := make(chan struct{})
	release := make(chan struct{})
	var active atomic.Int32
	var maxActive atomic.Int32
	var calls atomic.Int32

	model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		calls.Add(1)
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		if calls.Load() == 1 {
			close(entered)
		}
		<-release
		active.Add(-1)
		return [][]float32{{1}}, nil
	})

	ctrl := NewWarmupController(context.Background(), state, model, time.Second, discardLogger())
	if !ctrl.TriggerAsync() {
		t.Fatal("first TriggerAsync() = false, want true")
	}
	if !ctrl.InProgress() {
		t.Fatal("InProgress() should be true immediately after TriggerAsync()")
	}
	<-entered

	// Concurrent RunOnce and TriggerAsync must skip while the first call is active.
	if ctrl.TriggerAsync() {
		t.Fatal("second TriggerAsync() = true while warmup in progress, want false")
	}
	ran, err := ctrl.RunOnce(context.Background())
	if ran || err != nil {
		t.Fatalf("concurrent RunOnce = (%v, %v), want (false, nil)", ran, err)
	}

	close(release)
	waitForCondition(t, func() bool { return state.IsReady() && !ctrl.InProgress() })

	if got := calls.Load(); got != 1 {
		t.Fatalf("PreWarm calls = %d, want 1", got)
	}
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent PreWarm = %d, want 1", got)
	}
}

func TestWarmupControllerRecoveryContinuesAfterSkippedInProgressFailure(t *testing.T) {
	state := NewState()
	entered := make(chan struct{})
	release := make(chan struct{})
	boom := errors.New("first attempt failed")
	var calls atomic.Int32

	model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return nil, boom
		}
		return [][]float32{{1}}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ctrl := NewWarmupController(ctx, state, model, time.Second, discardLogger())
	if !ctrl.TriggerAsync() {
		t.Fatal("TriggerAsync() = false, want true")
	}
	<-entered

	// Start recovery while the manual attempt is still blocked; the first tick
	// will see ran=false, err=nil and must NOT exit as warm.
	ctrl.StartRecovery(ctx, 10*time.Millisecond, true)
	time.Sleep(30 * time.Millisecond)
	close(release)

	waitForCondition(t, state.IsReady)
	if got := calls.Load(); got < 2 {
		t.Fatalf("calls = %d, want >= 2 (failed manual + successful recovery)", got)
	}
}

func TestWarmupControllerCancelsInFlightWarmupOnContextCancel(t *testing.T) {
	state := NewState()
	started := make(chan struct{})
	canceled := make(chan struct{})
	var once sync.Once

	model := warmupModelFunc(func(ctx context.Context, _ []string) ([][]float32, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	ctrl := NewWarmupController(ctx, state, model, 10*time.Second, discardLogger())
	ctrl.StartStartup(ctx, WarmupRetryPolicy{
		MaxAttempts: 3,
		Backoff:     func(int) time.Duration { return time.Second },
	})

	<-started
	cancel()

	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("in-flight warmup was not cancelled when shared ctx was cancelled")
	}
	waitForCondition(t, func() bool { return !ctrl.InProgress() })
}

func TestWarmupControllerLateFailureDoesNotClobberReadyState(t *testing.T) {
	state := NewState()
	started := make(chan struct{})
	release := make(chan struct{})

	model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		close(started)
		<-release
		return nil, errors.New("late failure")
	})

	ctrl := NewWarmupController(context.Background(), state, model, time.Second, discardLogger())
	if !ctrl.TriggerAsync() {
		t.Fatal("TriggerAsync() = false, want true")
	}
	<-started

	// Simulate readiness completing out-of-band before the in-flight call returns error.
	state.MarkWarmupDone()
	close(release)
	waitForCondition(t, func() bool { return !ctrl.InProgress() })

	if !state.IsReady() {
		t.Fatalf("state.IsReady() = false after late failure, LastError = %v", state.LastError())
	}
}

func TestWarmupControllerStartStartupRetriesAndRecordsTerminalError(t *testing.T) {
	t.Run("retries_and_marks_ready", func(t *testing.T) {
		state := NewState()
		boom := errors.New("boom")
		var attempts atomic.Int32
		model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
			if attempts.Add(1) == 1 {
				return nil, boom
			}
			return [][]float32{{1}}, nil
		})

		ctrl := NewWarmupController(context.Background(), state, model, time.Second, discardLogger())
		ctrl.StartStartup(context.Background(), WarmupRetryPolicy{
			MaxAttempts: 3,
			Backoff:     func(int) time.Duration { return 0 },
		})

		waitForCondition(t, state.IsReady)
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		if err := state.LastError(); err != nil {
			t.Fatalf("LastError after recovery = %v, want nil", err)
		}
	})

	t.Run("records_terminal_error_after_max_attempts", func(t *testing.T) {
		state := NewState()
		boom := errors.New("boom")
		var attempts atomic.Int32
		model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
			attempts.Add(1)
			return nil, boom
		})

		ctrl := NewWarmupController(context.Background(), state, model, time.Second, discardLogger())
		ctrl.StartStartup(context.Background(), WarmupRetryPolicy{
			MaxAttempts: 3,
			Backoff:     func(int) time.Duration { return 0 },
		})

		waitForCondition(t, func() bool { return attempts.Load() == 3 && !ctrl.InProgress() })
		if !errors.Is(state.LastError(), boom) {
			t.Fatalf("LastError = %v, want boom", state.LastError())
		}
		if state.IsReady() {
			t.Fatal("state should not be ready after terminal warmup failure")
		}
	})

	t.Run("zero_timeout_and_nil_ctx_do_not_panic_or_expire", func(t *testing.T) {
		state := NewState()
		model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
			return [][]float32{{1}}, nil
		})
		ctrl := NewWarmupController(context.Background(), state, model, 0, discardLogger())
		if ran, err := ctrl.RunOnce(nil); ran || err != nil { //nolint:staticcheck // SA1012: intentionally exercising nil-ctx defensive guard
			t.Fatalf("RunOnce(nil) = (%v, %v), want (false, nil)", ran, err)
		}
		ran, err := ctrl.RunOnce(context.Background())
		if !ran || err != nil {
			t.Fatalf("RunOnce(zero timeout) = (%v, %v), want (true, nil)", ran, err)
		}
		if !state.IsReady() {
			t.Fatal("expected state ready after RunOnce with zero timeout")
		}
	})

	t.Run("parent_cancel_does_not_overwrite_prior_last_error", func(t *testing.T) {
		state := NewState()
		priorErr := errors.New("tei unavailable")
		state.SetWarmupError(priorErr)

		started := make(chan struct{})
		model := warmupModelFunc(func(ctx context.Context, _ []string) ([][]float32, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		})

		ctx, cancel := context.WithCancel(context.Background())
		ctrl := NewWarmupController(ctx, state, model, 5*time.Second, discardLogger())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = ctrl.RunOnce(ctx)
		}()
		<-started
		cancel()
		<-done

		if !errors.Is(state.LastError(), priorErr) {
			t.Fatalf("LastError = %v, want preserved %v", state.LastError(), priorErr)
		}
	})
}

func TestWarmupControllerWaitJoinsGoroutinesAndBlocksNewLaunches(t *testing.T) {
	state := NewState()
	started := make(chan struct{})
	model := warmupModelFunc(func(ctx context.Context, _ []string) ([][]float32, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	ctrl := NewWarmupController(ctx, state, model, 5*time.Second, discardLogger())
	if !ctrl.TriggerAsync() {
		t.Fatal("TriggerAsync() = false, want true")
	}
	<-started

	cancel()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := ctrl.Wait(waitCtx); err != nil {
		t.Fatalf("Wait() = %v, want nil", err)
	}
	if ctrl.InProgress() {
		t.Fatal("InProgress() should be false after Wait()")
	}
	if ctrl.TriggerAsync() {
		t.Fatal("TriggerAsync() after Wait() should return false")
	}
}

func TestWarmupControllerWaitHandlesIdleCancelledCtxAndTimeoutWithoutLeak(t *testing.T) {
	idleCtrl := NewWarmupController(context.Background(), NewState(), warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		return [][]float32{{1}}, nil
	}), time.Second, discardLogger())

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := idleCtrl.Wait(cancelledCtx); err != nil {
		t.Fatalf("idle Wait(cancelledCtx) = %v, want nil", err)
	}

	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	blockedModel := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		once.Do(func() { close(started) })
		<-release
		return nil, errors.New("stopped")
	})
	baseCtx, baseCancel := context.WithCancel(context.Background())
	defer baseCancel()
	ctrl := NewWarmupController(baseCtx, NewState(), blockedModel, 5*time.Second, discardLogger())
	ctrl.StartStartup(baseCtx, WarmupRetryPolicy{MaxAttempts: 1})
	ctrl.StartRecovery(baseCtx, 5*time.Millisecond, true)
	<-started

	before := runtime.NumGoroutine()
	for range 5 {
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
		err := ctrl.Wait(waitCtx)
		waitCancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Wait(timeout) = %v, want DeadlineExceeded", err)
		}
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines grew from %d to %d after Wait timeouts", before, after)
	}

	baseCancel()
	close(release)
	joinCtx, joinCancel := context.WithTimeout(context.Background(), time.Second)
	defer joinCancel()
	if err := ctrl.Wait(joinCtx); err != nil {
		t.Fatalf("Wait(join) = %v, want nil", err)
	}
}

func TestWarmupControllerConcurrentLaunchAndWaitRace(t *testing.T) {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	defer baseCancel()
	model := warmupModelFunc(func(ctx context.Context, _ []string) ([][]float32, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Millisecond):
			return nil, errors.New("retry")
		}
	})
	ctrl := NewWarmupController(baseCtx, NewState(), model, time.Second, discardLogger())

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 10 {
				ctrl.TriggerAsync()
			}
		}()
		go func() {
			defer wg.Done()
			for range 10 {
				ctrl.StartStartup(baseCtx, WarmupRetryPolicy{MaxAttempts: 1})
				ctrl.StartRecovery(baseCtx, 2*time.Millisecond, true)
			}
		}()
	}

	time.Sleep(3 * time.Millisecond)
	baseCancel()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()
	if err := ctrl.Wait(waitCtx); err != nil {
		t.Fatalf("Wait() = %v, want nil", err)
	}
	wg.Wait()
}

func TestWarmupControllerRunsOnWarmupDoneBeforeReady(t *testing.T) {
	state := NewState()
	model := warmupModelFunc(func(_ context.Context, _ []string) ([][]float32, error) {
		return [][]float32{{1}}, nil
	})
	ctrl := NewWarmupController(context.Background(), state, model, time.Second, discardLogger())

	hookCalled := false
	readyDuringHook := false
	ctrl.SetOnWarmupDone(func(_ context.Context) {
		hookCalled = true
		readyDuringHook = state.IsReady()
	})

	ran, err := ctrl.RunOnce(context.Background())
	if !ran || err != nil {
		t.Fatalf("RunOnce = (%v, %v), want (true, nil)", ran, err)
	}
	if !hookCalled {
		t.Fatal("expected onWarmupDone hook to run")
	}
	if readyDuringHook {
		t.Fatal("expected hook to run before state flips to ready")
	}
	if !state.IsReady() {
		t.Fatal("expected state to be ready after RunOnce")
	}
}

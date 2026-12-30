package batch

import (
	"bytes"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestManagerCloseBoundedByShutdownTimeout(t *testing.T) {
	mgr, logBuf := newShutdownTestManager(t)
	mgr.shutdownTimeout = 50 * time.Millisecond
	release, exited := blockManagerLoop(mgr)
	err := assertBoundedCloseTimeout(t, mgr)
	assertShutdownTimeoutEvent(t, logBuf)
	releaseAndWait(t, release, exited)
	assertRepeatCloseError(t, mgr, err)
}

func newShutdownTestManager(t *testing.T) (*Manager, *bytes.Buffer) {
	t.Helper()
	store := mustNewTestStore(t, t.TempDir(), time.Now())
	mgr := NewManager(Config{StorageDir: t.TempDir(), ModelID: "m"}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	return mgr, captureManagerLogs(mgr)
}

func blockManagerLoop(mgr *Manager) (release, exited chan struct{}) {
	release = make(chan struct{})
	exited = make(chan struct{})
	mgr.wg.Add(1)
	// A registered loop stuck in a call that ignores context cancellation.
	go func() {
		defer mgr.wg.Done()
		defer close(exited)
		<-release
	}()
	return release, exited
}

func assertBoundedCloseTimeout(t *testing.T, mgr *Manager) error {
	t.Helper()
	start := time.Now()
	err := mgr.Close()
	if !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("Close with blocked loop err = %v, want ErrShutdownTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close with blocked loop took %s, want bounded by shutdownTimeout", elapsed)
	}
	if again := mgr.Close(); !errors.Is(again, err) {
		t.Fatalf("second Close = %v, want the same timeout error %v", again, err)
	}
	return err
}

func assertShutdownTimeoutEvent(t *testing.T, buf *bytes.Buffer) {
	t.Helper()
	timeouts := eventsNamed(parseCapturedEvents(t, buf), eventManagerShutdownTimeout)
	if len(timeouts) != 1 {
		t.Fatalf("shutdown timeout events = %v, want exactly one", timeouts)
	}
	assertEventField(t, timeouts[0], "level", "WARN")
	if !strings.Contains(timeouts[0]["error"], ErrShutdownTimeout.Error()) {
		t.Fatalf("shutdown timeout event error = %q, want %q", timeouts[0]["error"], ErrShutdownTimeout.Error())
	}
}

func releaseAndWait(t *testing.T, release, exited chan struct{}) {
	t.Helper()
	close(release)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked loop never exited after release")
	}
}

func assertRepeatCloseError(t *testing.T, mgr *Manager, want error) {
	t.Helper()
	if again := mgr.Close(); !errors.Is(again, want) {
		t.Fatalf("Close after loop exit = %v, want the computed timeout error %v", again, want)
	}
}

func TestManagerCloseWaitsForLoopsAndReturnsNil(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	mgr.Start() // launches the GC loop alongside the slow loop registered below

	var finished atomic.Bool
	mgr.wg.Add(1)
	go func() {
		defer mgr.wg.Done()
		time.Sleep(30 * time.Millisecond)
		finished.Store(true)
	}()

	elapsed := closeDrainingManager(t, mgr)
	if !finished.Load() {
		t.Fatal("Close returned before the registered loop finished")
	}
	if elapsed < 25*time.Millisecond {
		t.Fatalf("Close returned after %s, before the loop finished", elapsed)
	}
	if again := mgr.Close(); again != nil {
		t.Fatalf("second Close = %v, want nil", again)
	}
	assertNoTimeoutEvents(t, logBuf)
}

func closeDrainingManager(t *testing.T, mgr *Manager) time.Duration {
	t.Helper()
	start := time.Now()
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close with draining loops: %v, want nil", err)
	}
	return time.Since(start)
}

func assertNoTimeoutEvents(t *testing.T, buf *bytes.Buffer) {
	t.Helper()
	if timeouts := eventsNamed(parseCapturedEvents(t, buf), eventManagerShutdownTimeout); len(timeouts) != 0 {
		t.Fatalf("clean shutdown logged timeout events: %v", timeouts)
	}
}

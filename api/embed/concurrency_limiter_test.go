package embed

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type concurrencyProbe struct {
	started   chan struct{}
	release   chan struct{}
	active    atomic.Int32
	maxActive atomic.Int32
	calls     atomic.Int32
}

func (p *concurrencyProbe) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	p.calls.Add(1)
	active := p.active.Add(1)
	for {
		old := p.maxActive.Load()
		if active <= old || p.maxActive.CompareAndSwap(old, active) {
			break
		}
	}
	p.started <- struct{}{}
	defer p.active.Add(-1)

	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return make([][]float32, len(texts)), nil
}

func TestConcurrencyLimitedEmbedderBoundsInFlightCalls(t *testing.T) {
	const (
		limit   = 2
		callers = 4
	)
	inner := &concurrencyProbe{
		started: make(chan struct{}, callers),
		release: make(chan struct{}),
	}
	limited := NewConcurrencyLimitedEmbedder(inner, limit)

	var wg sync.WaitGroup
	errCh := make(chan error, callers)
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			embeddings, err := limited.Embed(context.Background(), []string{fmt.Sprintf("text-%d", i)})
			if err == nil && len(embeddings) != 1 {
				err = fmt.Errorf("embedding count = %d, want 1", len(embeddings))
			}
			if err != nil {
				errCh <- err
			}
		}(i)
	}

	for range limit {
		select {
		case <-inner.started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for allowed callers")
		}
	}
	select {
	case <-inner.started:
		t.Fatal("more than the concurrency limit entered the inner embedder")
	default:
	}
	if got := inner.maxActive.Load(); got != limit {
		t.Fatalf("max active calls = %d, want %d", got, limit)
	}

	close(inner.release)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got := inner.calls.Load(); got != callers {
		t.Fatalf("inner calls = %d, want %d", got, callers)
	}
	if got := inner.maxActive.Load(); got > limit {
		t.Fatalf("max active calls after release = %d, want <= %d", got, limit)
	}
}

func TestConcurrencyLimitedEmbedderCanceledWaiterDoesNotReachInner(t *testing.T) {
	inner := &concurrencyProbe{
		started: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	limited := NewConcurrencyLimitedEmbedder(inner, 1)

	firstDone := make(chan error, 1)
	go func() {
		_, err := limited.Embed(context.Background(), []string{"first"})
		firstDone <- err
	}()
	select {
	case <-inner.started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the first caller")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if _, err := limited.Embed(ctx, []string{"second"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued caller error = %v, want context deadline exceeded", err)
	}
	if got := inner.calls.Load(); got != 1 {
		t.Fatalf("inner calls = %d, want 1; queued caller must not reach inner", got)
	}

	close(inner.release)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first caller error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("first caller did not finish after release")
	}
}

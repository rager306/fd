package queue

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestResultStoreConcurrentReservation(t *testing.T) {
	s := NewResultStoreWithLimits(4*1024*4, 10)
	t.Cleanup(func() { _ = s.Close() })
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if s.ReservePending(fmt.Sprintf("%016x", i), 1, 1, 1024) {
				accepted.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if accepted.Load() != 4 || s.Size() != 4 {
		t.Fatalf("accepted=%d size=%d, want 4", accepted.Load(), s.Size())
	}
}

func TestResultStoreLifecycle(t *testing.T) {
	s := NewResultStoreWithLimits(8192, 1)
	t.Cleanup(func() { _ = s.Close() })
	id, other := "0000000000000001", "0000000000000002"
	if !s.ReservePending(id, 7, 1, 1024) || s.ReservePending(other, 7, 1, 1024) {
		t.Fatal("entry limit not enforced")
	}
	s.data[id].ts = time.Now().Add(-2 * defaultResultTTL)
	s.evict()
	if _, ok := s.Get(id); !ok {
		t.Fatal("pending reservation expired")
	}
	s.DeletePending(id)
	if !s.ReservePending(other, 7, 1, 1024) {
		t.Fatal("failed enqueue did not release reservation")
	}
	s.CompleteExisting(other, &Result{Status: StatusFailed, Err: errors.New(strings.Repeat("€", 1000))})
	result, ok := s.Get(other)
	if !ok || result.Status != StatusFailed || len(result.Err.Error()) > maxResultErrorBytes || !utf8.ValidString(result.Err.Error()) {
		t.Fatalf("failed result: %+v", result)
	}
	s.DeletePending(other)
	if s.Size() != 1 {
		t.Fatal("deleted terminal result")
	}
	s.data[other].ts = time.Now().Add(-2 * defaultResultTTL)
	if !s.ReservePending(id, 7, 1, 1024) {
		t.Fatal("expired result did not free capacity")
	}
	_ = s.Close()
	if s.ReservePending(other, 7, 1, 1024) {
		t.Fatal("reserved after close")
	}
	s.CompleteExisting(id, &Result{Status: StatusFailed})
	if r, _ := s.Get(id); r.Status != StatusPending {
		t.Fatal("completed after close")
	}
}

func TestResultStoreCopiesAndValidatesResults(t *testing.T) {
	s := NewResultStoreWithLimits(8192, 2)
	t.Cleanup(func() { _ = s.Close() })
	id := "0000000000000001"
	if !s.ReservePending(id, 42, 1, 512) {
		t.Fatal("reserve failed")
	}
	backing := make([]float32, 1024)
	backing[0] = 5
	s.CompleteExisting(id, &Result{Status: StatusCompleted, Dims: 512, Embeddings: [][]float32{backing[:512]}})
	backing[0] = 10
	r, ok := s.Get(id)
	if !ok || r.Status != StatusCompleted || r.Embeddings[0][0] != 5 || cap(r.Embeddings[0]) != 512 || r.CreatedAt != 42 {
		t.Fatalf("result not compact and independent: %+v", r)
	}
	bad := "0000000000000002"
	if !s.ReservePending(bad, 0, 1, 1024) {
		t.Fatal("reserve failed")
	}
	s.CompleteExisting(bad, &Result{Status: StatusCompleted, Dims: 1024, Embeddings: [][]float32{backing[:512]}})
	r, ok = s.Get(bad)
	if !ok || r.Status != StatusFailed || r.Embeddings != nil {
		t.Fatal("accepted malformed result")
	}
	s.CompleteExisting("0000000000000003", &Result{Status: StatusFailed})
	if s.Size() != 2 {
		t.Fatal("completion created unreserved entry")
	}
}

func TestResultStoreFailedItemReleasesReservedVectorBytes(t *testing.T) {
	const oneBatchBytes = 128 * 1024 * 4
	s := NewResultStoreWithLimits(oneBatchBytes+256, 10)
	t.Cleanup(func() { _ = s.Close() })

	id1 := "0000000000000001"
	id2 := "0000000000000002"
	id3 := "0000000000000003"
	if !s.ReservePending(id1, 1, 128, 1024) {
		t.Fatal("first reservation failed")
	}
	if s.ReservePending(id2, 2, 128, 1024) {
		t.Fatal("second full reservation should exceed budget while first is pending")
	}

	s.CompleteExisting(id1, &Result{Status: StatusFailed, Err: errors.New("boom")})
	if !s.ReservePending(id2, 2, 128, 1024) {
		t.Fatal("failed reservation did not release phantom vector bytes")
	}

	s.CompleteExisting(id2, &Result{Status: StatusCompleted, Dims: 512, Embeddings: nil})
	if !s.ReservePending(id3, 3, 128, 1024) {
		t.Fatal("invalid-result StatusFailed branch did not release vector bytes")
	}

	s.mu.Lock()
	s.data[id1].ts = time.Now().Add(-2 * defaultResultTTL)
	s.mu.Unlock()
	if _, ok := s.Get(id1); ok {
		t.Fatal("expired failed entry should not be returned by Get")
	}
	s.evict()
	s.mu.Lock()
	used := s.usedBytes
	expiryLen := s.expiryOrder.Len()
	s.mu.Unlock()
	if used < 0 {
		t.Fatalf("usedBytes underflowed to %d", used)
	}
	if expiryLen != 1 {
		t.Fatalf("expiryOrder.Len() = %d, want 1 (only id2)", expiryLen)
	}
}

func TestResultStoreEvictOrderAndConcurrentClose(t *testing.T) {
	s := NewResultStoreWithLimits(16*1024*4, 10)
	ids := []string{
		"0000000000000011",
		"0000000000000012",
		"0000000000000013",
		"0000000000000014",
	}
	vec := make([]float32, 1024)
	for i, id := range ids {
		if !s.ReservePending(id, int64(i+1), 1, 1024) {
			t.Fatalf("ReservePending(%s) failed", id)
		}
	}
	for _, id := range ids[:3] {
		s.CompleteExisting(id, &Result{Status: StatusCompleted, Dims: 1024, Embeddings: [][]float32{vec}})
	}

	s.mu.Lock()
	expiredAt := time.Now().Add(-2 * defaultResultTTL)
	s.data[ids[0]].ts = expiredAt
	s.data[ids[1]].ts = expiredAt.Add(time.Second)
	s.mu.Unlock()

	s.evict()

	if got := s.Size(); got != 2 {
		t.Fatalf("Size() = %d, want 2 (fresh completed + pending)", got)
	}
	s.mu.Lock()
	used := s.usedBytes
	expiryLen := s.expiryOrder.Len()
	s.mu.Unlock()
	if used != 2*1024*4 {
		t.Fatalf("usedBytes = %d, want %d", used, 2*1024*4)
	}
	if expiryLen != 1 {
		t.Fatalf("expiryOrder.Len() = %d, want 1", expiryLen)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Close(); err != nil {
				t.Errorf("Close() error = %v", err)
			}
		}()
	}
	wg.Wait()
}

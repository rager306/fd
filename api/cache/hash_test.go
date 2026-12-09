package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"
)

// shortHash feeds cache keys and the Valkey namespace string, so its output
// format (12 lowercase hex characters) is part of fd's cache identity. A
// change here silently invalidates every cached embedding.
func TestShortHashFormatAndStability(t *testing.T) {
	const want = "8bd574fdb05c" // sha256("fd")[:12]
	got := shortHash("fd")
	if got != want {
		t.Fatalf("shortHash(\"fd\") = %q, want %q", got, want)
	}
	if len(got) != 12 {
		t.Fatalf("shortHash length = %d, want 12", len(got))
	}
	for _, value := range []string{"", "договор поставки", "44-ФЗ статья 33"} {
		h := sha256.Sum256([]byte(value))
		if expanded := hex.EncodeToString(h[:])[:12]; shortHash(value) != expanded {
			t.Errorf("shortHash(%q) = %q, want the first 12 hex chars of its sha256", value, shortHash(value))
		}
	}
}

func makePatternString(n, seed int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[(i*31+seed+7)%len(alphabet)]
	}
	return string(b)
}

func TestTextDigestBoundaryLengthsAndConcurrentPool(t *testing.T) {
	lengths := []int{0, 1, 31, 32, 33, 4095, 4096, 4097, 8192, 16384}
	for i, n := range lengths {
		input := makePatternString(n, i+1)
		want := sha256.Sum256([]byte(input))
		if got := TextDigest(input); got != want {
			t.Fatalf("TextDigest(len=%d) = %x, want %x", n, got, want)
		}
	}

	const workers = 16
	const iters = 32
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				n := 64 + ((id*97 + i*1031) % 10000)
				input := makePatternString(n, id+i)
				want := sha256.Sum256([]byte(input))
				if got := TextDigest(input); got != want {
					errCh <- fmt.Errorf("goroutine %d len %d: digest mismatch", id, n)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

package embed

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fd-api/internal/reqctx"
)

const (
	testTEIModel         = "model-a"
	testContentTypeHdr   = "Content-Type"
	testContentTypeJSON  = "application/json"
	testErrModelMismatch = "model_mismatch"
	testErrHTTPError     = "http_error"
	testErrCircuitOpen   = "circuit_open"
	testInputFirst       = "first"
	testInputSecond      = "second"
	testExpectedDim      = 1024
)

func makeTestVector(dim int, base float32) []float32 {
	vec := make([]float32, dim)
	for i := range vec {
		vec[i] = base + float32(i)*0.001
	}
	return vec
}

func marshalTEIEmbeddings(t *testing.T, vectors ...[]float32) []byte {
	t.Helper()
	data := make([]map[string]any, len(vectors))
	for i, v := range vectors {
		data[i] = map[string]any{"embedding": v}
	}
	payload, err := json.Marshal(map[string]any{
		"object": ObjectList,
		"data":   data,
	})
	if err != nil {
		t.Fatalf("marshal TEI response: %v", err)
	}
	return payload
}

func marshalTEIBase64Embeddings(t *testing.T, vectors ...[]float32) []byte {
	t.Helper()
	data := make([]map[string]any, len(vectors))
	for i, v := range vectors {
		data[i] = map[string]any{
			"embedding": base64.StdEncoding.EncodeToString(Float32SliceToBytes(v)),
		}
	}
	payload, err := json.Marshal(map[string]any{
		"object": ObjectList,
		"data":   data,
	})
	if err != nil {
		t.Fatalf("marshal TEI base64 response: %v", err)
	}
	return payload
}

func assertCapturedTEIRequest(t *testing.T, captured teiRequest, wantModel string, wantInputs ...string) {
	t.Helper()
	if captured.Model != wantModel {
		t.Fatalf("request model = %q, want %s", captured.Model, wantModel)
	}
	if !captured.Truncate {
		t.Fatal("request truncate = false, want true")
	}
	if captured.EncodingFormat != EncodingFormatBase64 {
		t.Fatalf("request encoding_format = %q, want %q", captured.EncodingFormat, EncodingFormatBase64)
	}
	inputs, ok := captured.Input.([]any)
	if !ok {
		t.Fatalf("request input type = %T, want []any", captured.Input)
	}
	if len(inputs) != len(wantInputs) {
		t.Fatalf("request input length = %d, want %d", len(inputs), len(wantInputs))
	}
	for i, want := range wantInputs {
		if inputs[i] != want {
			t.Fatalf("request input[%d] = %#v, want %q", i, inputs[i], want)
		}
	}
}

func TestTEIClientEmbedSendsBatchAndReturnsEmbeddings(t *testing.T) {
	vec0 := makeTestVector(testExpectedDim, 1)
	vec0[2] = 3
	vec1 := makeTestVector(testExpectedDim, 4)
	respBody := marshalTEIEmbeddings(t, vec0, vec1)

	var captured teiRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			t.Fatalf("path = %q, want /embeddings", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Fatalf("method = %q, want POST", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set(testContentTypeHdr, testContentTypeJSON)
		_, _ = w.Write(respBody)
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, testTEIModel, server.Client())
	got, err := client.Embed(context.Background(), []string{testInputFirst, testInputSecond})
	if err != nil {
		t.Fatalf("Embed returned error: %v", err)
	}
	assertCapturedTEIRequest(t, captured, testTEIModel, testInputFirst, testInputSecond)

	if gotLen, wantLen := len(got), 2; gotLen != wantLen {
		t.Fatalf("embedding count = %d, want %d", gotLen, wantLen)
	}
	if len(got[0]) != testExpectedDim || len(got[1]) != testExpectedDim {
		t.Fatalf("embedding dims = (%d, %d), want (%d, %d)", len(got[0]), len(got[1]), testExpectedDim, testExpectedDim)
	}
	if got[0][2] != 3 || got[1][0] != 4 {
		t.Fatalf("unexpected embeddings: got[0][2]=%v, got[1][0]=%v", got[0][2], got[1][0])
	}
}

func TestTEIClientEmbedRejectsEmptyInput(t *testing.T) {
	client := NewTEIClient("http://example.invalid", "model-a", http.DefaultClient)
	if _, err := client.Embed(context.Background(), nil); err == nil {
		t.Fatal("Embed(nil) error = nil, want error")
	}
}

func TestTEIClientEmbedReturnsStatusError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, "model-a", server.Client())
	if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("Embed status error = nil, want error")
	}
}

func TestTEIClientEmbedRetriesRetriableStatus(t *testing.T) {
	okBody := marshalTEIEmbeddings(t, makeTestVector(testExpectedDim, 1))
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempt := attempts.Add(1)
		if attempt == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(testContentTypeHdr, testContentTypeJSON)
		_, _ = w.Write(okBody)
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, testTEIModel, server.Client())
	stats := reqctx.NewRequestStats()
	ctx := reqctx.WithRequestStats(context.Background(), stats)
	got, err := client.Embed(ctx, []string{"x"})
	if err != nil {
		t.Fatalf("Embed returned error after retry: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	_, teiAttempts, teiDuration := stats.Snapshot()
	if teiAttempts != 2 || teiDuration <= 0 {
		t.Fatalf("TEI stats = (%d attempts, %s), want 2 attempts and positive duration", teiAttempts, teiDuration)
	}
	if len(got) != 1 || len(got[0]) != testExpectedDim {
		t.Fatalf("embeddings len = (%d, %d), want (1, %d)", len(got), len(got[0]), testExpectedDim)
	}
}

func TestTEIClientEmbedDoesNotRetryBadRequest(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, "model-a", server.Client())
	if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("Embed bad request error = nil, want error")
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts.Load())
	}
}

func TestTEIClientEmbedFastFailsAfterRepeatedRetriableFailures(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, "model-a", server.Client())
	for i := 0; i < 3; i++ {
		if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
			t.Fatal("Embed retriable failure = nil, want error")
		}
	}
	beforeFastFail := attempts.Load()

	_, err := client.Embed(context.Background(), []string{"x"})
	if err == nil {
		t.Fatal("Embed circuit-open error = nil, want error")
	}
	if !strings.Contains(err.Error(), "TEI circuit open") {
		t.Fatalf("error = %v, want TEI circuit open", err)
	}
	if attempts.Load() != beforeFastFail {
		t.Fatalf("attempts after circuit open = %d, want unchanged %d", attempts.Load(), beforeFastFail)
	}
}

func TestTEIClientEmbedReturnsDecodeError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`not-json`))
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, "model-a", server.Client())
	if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("Embed decode error = nil, want error")
	}
}

func TestNewTEIClientTrimsTrailingSlash(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(marshalTEIEmbeddings(t, makeTestVector(testExpectedDim, 1)))
	}))
	defer server.Close()

	client := NewTEIClient(server.URL+"///", testTEIModel, server.Client())
	if _, err := client.Embed(context.Background(), []string{"hello"}); err != nil {
		t.Fatalf("Embed with trailing slash URL failed: %v", err)
	}
	if gotPath != "/embeddings" {
		t.Fatalf("request path = %q, want /embeddings", gotPath)
	}
}

func TestTEIClientEmbedReturnsEmptyDataError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, "model-a", server.Client())
	if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("Embed empty data error = nil, want error")
	}
}

func clientOptions(c *TEIClient) TEIClientOptions {
	return TEIClientOptions{
		RetryMaxAttempts:        c.retryMaxAttempts,
		RetryBaseBackoff:        c.retryBaseBackoff,
		CircuitFailureThreshold: c.circuitFailureThreshold,
		CircuitCooldown:         c.circuitCooldown,
	}
}

func assertEmbedFailsWith(t *testing.T, client *TEIClient, wantPart string) {
	t.Helper()
	_, err := client.Embed(context.Background(), []string{"x"})
	if err == nil {
		t.Fatalf("Embed error = nil, want error containing %q", wantPart)
	}
	if !strings.Contains(err.Error(), wantPart) {
		t.Fatalf("Embed error = %v, want containing %q", err, wantPart)
	}
}

func TestNewTEIClientWithOptionsUsesConfiguredRetryAttempts(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client := NewTEIClientWithOptions(server.URL, testTEIModel, server.Client(), TEIClientOptions{
		RetryMaxAttempts: 1,
	})
	assertEmbedFailsWith(t, client, "status 503")
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts.Load())
	}
}

func TestNewTEIClientWithOptionsNormalizesDefaults(t *testing.T) {
	want := TEIClientOptions{
		RetryMaxAttempts:        DefaultTEIRetryMaxAttempts,
		RetryBaseBackoff:        DefaultTEIRetryBaseBackoff,
		CircuitFailureThreshold: DefaultTEICircuitFailureThreshold,
		CircuitCooldown:         DefaultTEICircuitCooldown,
	}
	optionsList := []TEIClientOptions{
		{},
		{
			RetryMaxAttempts:        -1,
			RetryBaseBackoff:        -time.Second,
			CircuitFailureThreshold: -2,
			CircuitCooldown:         -time.Second,
		},
	}
	for _, opts := range optionsList {
		client := NewTEIClientWithOptions("http://tei.local", testTEIModel, nil, opts)
		if got := clientOptions(client); got != want {
			t.Fatalf("opts %+v normalized to %+v, want %+v", opts, got, want)
		}
	}
	if got := clientOptions(NewTEIClient("http://tei.local", testTEIModel, nil)); got != want {
		t.Fatalf("NewTEIClient options = %+v, want %+v", got, want)
	}
}

func TestNewTEIClientWithOptionsAppliesCircuitPolicy(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client := NewTEIClientWithOptions(server.URL, testTEIModel, server.Client(), TEIClientOptions{
		RetryMaxAttempts:        1,
		CircuitFailureThreshold: 2,
		CircuitCooldown:         30 * time.Second,
	})
	if got := clientOptions(client); got.CircuitFailureThreshold != 2 || got.CircuitCooldown != 30*time.Second {
		t.Fatalf("circuit policy = %+v, want threshold 2 cooldown 30s", got)
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client.now = func() time.Time { return now }
	for range 2 {
		assertEmbedFailsWith(t, client, "status 503")
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}

	assertEmbedFailsWith(t, client, "TEI circuit open")
	if attempts.Load() != 2 {
		t.Fatalf("attempts after circuit open = %d, want 2", attempts.Load())
	}

	now = now.Add(31 * time.Second)
	assertEmbedFailsWith(t, client, "status 503")
	if attempts.Load() != 3 {
		t.Fatalf("attempts after cooldown = %d, want 3", attempts.Load())
	}
}

func TestRetryBackoffIsJitteredWithinHalfToFull(t *testing.T) {
	c := &TEIClient{retryBaseBackoff: 10 * time.Millisecond}
	for attempt := 1; attempt <= 3; attempt++ {
		base := 10 * time.Millisecond << (attempt - 1)
		seen := make(map[time.Duration]bool, 20)
		for i := 0; i < 20; i++ {
			got := c.retryBackoff(attempt)
			if got < base/2 || got > base {
				t.Fatalf("retryBackoff(%d) = %s, want within [%s, %s]", attempt, got, base/2, base)
			}
			seen[got] = true
		}
		if len(seen) == 1 {
			t.Fatalf("retryBackoff(%d) returned the same value 20 times; expected jitter", attempt)
		}
	}
}

func TestTEIClientEmbedRejectsWrongVectorCount(t *testing.T) {
	v0 := makeTestVector(testExpectedDim, 1)
	v1 := makeTestVector(testExpectedDim, 2)
	v2 := makeTestVector(testExpectedDim, 3)

	cases := []struct {
		name        string
		body        []byte
		wantErrPart string
	}{
		{
			name:        "fewer_than_requested",
			body:        marshalTEIEmbeddings(t, v0),
			wantErrPart: "wrong count",
		},
		{
			name:        "more_than_requested",
			body:        marshalTEIEmbeddings(t, v0, v1, v2),
			wantErrPart: "wrong count",
		},
		{
			name:        "empty_data",
			body:        []byte(`{"object":"list","data":[]}`),
			wantErrPart: "empty data",
		},
		{
			name:        "missing_data_field",
			body:        []byte(`{"object":"list"}`),
			wantErrPart: "empty data",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set(testContentTypeHdr, testContentTypeJSON)
				_, _ = w.Write(tc.body)
			}))
			defer server.Close()

			var mu sync.Mutex
			var errReasons []string
			var batchFills []int
			client := NewTEIClient(server.URL, testTEIModel, server.Client()).WithObservers(Observers{
				ObserveError: func(reason string) {
					mu.Lock()
					errReasons = append(errReasons, reason)
					mu.Unlock()
				},
				ObserveBatchFill: func(inputs int) {
					mu.Lock()
					batchFills = append(batchFills, inputs)
					mu.Unlock()
				},
			})

			// Call beyond circuitFailureThreshold (3) to verify non-retriable count mismatches do not trip the circuit.
			for call := 1; call <= 4; call++ {
				_, err := client.Embed(context.Background(), []string{testInputFirst, testInputSecond})
				if err == nil {
					t.Fatalf("call %d: Embed error = nil, want error containing %q", call, tc.wantErrPart)
				}
				if !strings.Contains(err.Error(), tc.wantErrPart) {
					t.Fatalf("call %d: err = %q, want substring %q", call, err.Error(), tc.wantErrPart)
				}
				if got := attempts.Load(); got != int32(call) {
					t.Fatalf("call %d: attempts = %d, want %d (non-retriable, circuit not tripped)", call, got, call)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if len(errReasons) != 4 {
				t.Fatalf("ObserveError calls = %v, want 4 %q entries", errReasons, testErrModelMismatch)
			}
			for i, r := range errReasons {
				if r != testErrModelMismatch {
					t.Fatalf("errReasons[%d] = %q, want %q", i, r, testErrModelMismatch)
				}
			}
			if len(batchFills) != 4 {
				t.Fatalf("ObserveBatchFill calls = %v, want 4 entries of 2", batchFills)
			}
			for i, n := range batchFills {
				if n != 2 {
					t.Fatalf("batchFills[%d] = %d, want 2", i, n)
				}
			}
		})
	}
}

func TestTEIClientEmbedRejectsWrongEmbeddingDimension(t *testing.T) {
	goodVec := makeTestVector(testExpectedDim, 1)
	cases := []struct {
		name string
		dim  int
	}{
		{name: "dim_0", dim: 0},
		{name: "dim_512", dim: 512},
		{name: "dim_1025", dim: 1025},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			badVec := makeTestVector(tc.dim, 2)
			body := marshalTEIEmbeddings(t, goodVec, badVec)

			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set(testContentTypeHdr, testContentTypeJSON)
				_, _ = w.Write(body)
			}))
			defer server.Close()

			var mu sync.Mutex
			var errReasons []string
			var batchFills []int
			client := NewTEIClient(server.URL, testTEIModel, server.Client()).WithObservers(Observers{
				ObserveError: func(reason string) {
					mu.Lock()
					errReasons = append(errReasons, reason)
					mu.Unlock()
				},
				ObserveBatchFill: func(inputs int) {
					mu.Lock()
					batchFills = append(batchFills, inputs)
					mu.Unlock()
				},
			})

			for call := 1; call <= 4; call++ {
				_, err := client.Embed(context.Background(), []string{testInputFirst, testInputSecond})
				if err == nil {
					t.Fatalf("call %d: Embed error = nil, want dimension mismatch error", call)
				}
				if !strings.Contains(err.Error(), "wrong dimension") {
					t.Fatalf("call %d: err = %q, want substring %q", call, err.Error(), "wrong dimension")
				}
				if got := attempts.Load(); got != int32(call) {
					t.Fatalf("call %d: attempts = %d, want %d (non-retriable, circuit not tripped)", call, got, call)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if len(errReasons) != 4 || errReasons[0] != testErrModelMismatch {
				t.Fatalf("ObserveError calls = %v, want 4 %q entries", errReasons, testErrModelMismatch)
			}
			if len(batchFills) != 4 || batchFills[0] != 2 {
				t.Fatalf("ObserveBatchFill calls = %v, want 4 entries of 2", batchFills)
			}
		})
	}
}

func TestTEIClientEmbedObservesHTTPErrorAndSingleBatchFillAcrossRetries(t *testing.T) {
	okBody := marshalTEIEmbeddings(t, makeTestVector(testExpectedDim, 1), makeTestVector(testExpectedDim, 2))
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(testContentTypeHdr, testContentTypeJSON)
		_, _ = w.Write(okBody)
	}))
	defer server.Close()

	var mu sync.Mutex
	var errReasons []string
	var batchFills []int
	var durationCalls int
	client := NewTEIClient(server.URL, testTEIModel, server.Client()).WithObservers(Observers{
		ObserveDuration: func(time.Duration) {
			mu.Lock()
			durationCalls++
			mu.Unlock()
		},
		ObserveError: func(reason string) {
			mu.Lock()
			errReasons = append(errReasons, reason)
			mu.Unlock()
		},
		ObserveBatchFill: func(inputs int) {
			mu.Lock()
			batchFills = append(batchFills, inputs)
			mu.Unlock()
		},
	})
	client.retryBaseBackoff = time.Millisecond

	got, err := client.Embed(context.Background(), []string{testInputFirst, testInputSecond})
	if err != nil {
		t.Fatalf("Embed returned error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(errReasons) != 1 || errReasons[0] != testErrHTTPError {
		t.Fatalf("ObserveError calls = %v, want [%q]", errReasons, testErrHTTPError)
	}
	if len(batchFills) != 1 || batchFills[0] != 2 {
		t.Fatalf("ObserveBatchFill calls = %v, want [2] (once per logical call)", batchFills)
	}
	if durationCalls != 2 {
		t.Fatalf("ObserveDuration calls = %d, want 2", durationCalls)
	}
}

func TestTEIClientEmbedObservesCircuitOpenError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	var mu sync.Mutex
	var errReasons []string
	var batchFills []int
	client := NewTEIClient(server.URL, testTEIModel, server.Client()).WithObservers(Observers{
		ObserveError: func(reason string) {
			mu.Lock()
			errReasons = append(errReasons, reason)
			mu.Unlock()
		},
		ObserveBatchFill: func(inputs int) {
			mu.Lock()
			batchFills = append(batchFills, inputs)
			mu.Unlock()
		},
	})
	client.retryMaxAttempts = 1
	client.retryBaseBackoff = time.Millisecond

	for i := 0; i < 3; i++ {
		if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("call %d: Embed error = nil, want 503 error", i)
		}
	}

	mu.Lock()
	errReasons = nil
	batchFills = nil
	mu.Unlock()

	_, err := client.Embed(context.Background(), []string{"x"})
	if err == nil || !strings.Contains(err.Error(), "TEI circuit open") {
		t.Fatalf("Embed err = %v, want TEI circuit open", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(errReasons) != 1 || errReasons[0] != testErrCircuitOpen {
		t.Fatalf("ObserveError calls = %v, want [%q]", errReasons, testErrCircuitOpen)
	}
	if len(batchFills) != 0 {
		t.Fatalf("ObserveBatchFill calls on circuit open = %v, want empty", batchFills)
	}
}

func TestTEIClientEmbedPreallocatesExact1024Capacity(t *testing.T) {
	okBody := marshalTEIEmbeddings(t, makeTestVector(testExpectedDim, 1), makeTestVector(testExpectedDim, 2))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(testContentTypeHdr, testContentTypeJSON)
		_, _ = w.Write(okBody)
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, testTEIModel, server.Client())
	got, err := client.Embed(context.Background(), []string{testInputFirst, testInputSecond})
	if err != nil {
		t.Fatalf("Embed returned error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	for i, vec := range got {
		if len(vec) != testExpectedDim {
			t.Fatalf("len(got[%d]) = %d, want %d", i, len(vec), testExpectedDim)
		}
		if cap(vec) != testExpectedDim {
			t.Fatalf("cap(got[%d]) = %d, want exact %d", i, cap(vec), testExpectedDim)
		}
	}
}

func TestTEIClientEmbedDrainsBodyAndReusesKeepAliveConnection(t *testing.T) {
	okBody := append(marshalTEIEmbeddings(t, makeTestVector(testExpectedDim, 1)), '\n', ' ')
	errBody := strings.Repeat("service temporarily unavailable\n", 128) // 4 KiB unread error payload

	var attempts atomic.Int32
	var newConns atomic.Int32
	var mu sync.Mutex
	var remoteAddrs []string

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		remoteAddrs = append(remoteAddrs, r.RemoteAddr)
		mu.Unlock()
		if attempts.Add(1) == 1 {
			w.Header().Set(testContentTypeHdr, "text/plain")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(errBody))
			return
		}
		w.Header().Set(testContentTypeHdr, testContentTypeJSON)
		_, _ = w.Write(okBody)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	client := NewTEIClient(server.URL, testTEIModel, server.Client())
	client.retryBaseBackoff = time.Millisecond

	if _, err := client.Embed(context.Background(), []string{testInputFirst}); err != nil {
		t.Fatalf("first Embed returned error: %v", err)
	}
	// Second logical call confirms trailing bytes after 200 JSON also drain cleanly.
	if _, err := client.Embed(context.Background(), []string{testInputSecond}); err != nil {
		t.Fatalf("second Embed returned error: %v", err)
	}

	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3 (503 + retry 200 + second 200)", got)
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("new TCP connections = %d, want 1 (keep-alive reused across 503 retry and trailing JSON bytes)", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(remoteAddrs) != 3 || remoteAddrs[0] != remoteAddrs[1] || remoteAddrs[1] != remoteAddrs[2] {
		t.Fatalf("remoteAddrs = %v, want all requests on the same keep-alive connection", remoteAddrs)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type trackingReadCloser struct {
	r               io.Reader
	bytesRead       int64
	readBeforeClose int64
	closed          bool
}

func (t *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	t.bytesRead += int64(n)
	return n, err
}

func (t *trackingReadCloser) Close() error {
	if !t.closed {
		t.readBeforeClose = t.bytesRead
		t.closed = true
	}
	return nil
}

func TestTEIClientEmbedDrainsErrorBodyUpToCapBeforeClose(t *testing.T) {
	cases := []struct {
		name      string
		bodyBytes int
		wantRead  int64
	}{
		{
			name:      "drains_small_error_body",
			bodyBytes: 4 << 10,
			wantRead:  4 << 10,
		},
		{
			name:      "caps_drain_at_64KiB",
			bodyBytes: 128 << 10,
			wantRead:  64 << 10,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tracker := &trackingReadCloser{
				r: bytes.NewReader(bytes.Repeat([]byte("e"), tc.bodyBytes)),
			}
			httpClient := &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusBadRequest,
						Body:       tracker,
						Header:     make(http.Header),
					}, nil
				}),
			}
			client := NewTEIClient("http://tei.local", testTEIModel, httpClient)
			if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
				t.Fatal("Embed error = nil, want 400 status error")
			}
			if !tracker.closed {
				t.Fatal("response body was not closed")
			}
			if tracker.readBeforeClose != tc.wantRead {
				t.Fatalf("bytes drained before Close = %d, want %d", tracker.readBeforeClose, tc.wantRead)
			}
		})
	}
}

func TestTEIClientEmbedDecodesBase64ExactCapacityAndBitIdentity(t *testing.T) {
	vec0 := makeTestVector(testExpectedDim, -0.5)
	vec0[7] = 3.1415927
	vec1 := makeTestVector(testExpectedDim, 0.25)
	respBody := marshalTEIBase64Embeddings(t, vec0, vec1)

	var captured teiRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set(testContentTypeHdr, testContentTypeJSON)
		_, _ = w.Write(respBody)
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, testTEIModel, server.Client())
	got, err := client.Embed(context.Background(), []string{testInputFirst, testInputSecond})
	if err != nil {
		t.Fatalf("Embed base64 returned error: %v", err)
	}
	assertCapturedTEIRequest(t, captured, testTEIModel, testInputFirst, testInputSecond)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	for i, want := range [][]float32{vec0, vec1} {
		if len(got[i]) != testExpectedDim || cap(got[i]) != testExpectedDim {
			t.Fatalf("vec[%d] len/cap = (%d, %d), want (%d, %d)", i, len(got[i]), cap(got[i]), testExpectedDim, testExpectedDim)
		}
		for j := range want {
			if math.Float32bits(got[i][j]) != math.Float32bits(want[j]) {
				t.Fatalf("vec[%d][%d] bits = 0x%08x, want 0x%08x", i, j, math.Float32bits(got[i][j]), math.Float32bits(want[j]))
			}
		}
	}
}

func TestTEIClientEmbedRejectsBadBase64PayloadsAndNonFiniteFloats(t *testing.T) {
	encodeBits := func(bits uint32) []byte {
		raw := make([]byte, testExpectedDim*4)
		binary.LittleEndian.PutUint32(raw[0:4], bits)
		b64 := base64.StdEncoding.EncodeToString(raw)
		payload, err := json.Marshal(map[string]any{
			"object": ObjectList,
			"data":   []map[string]any{{"embedding": b64}},
		})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return payload
	}

	cases := []struct {
		name        string
		body        []byte
		wantErrPart string
		wantReason  string
	}{
		{
			name:        "base64_dim_0",
			body:        marshalTEIBase64Embeddings(t, makeTestVector(0, 1)),
			wantErrPart: "wrong dimension",
			wantReason:  testErrModelMismatch,
		},
		{
			name:        "base64_dim_512",
			body:        marshalTEIBase64Embeddings(t, makeTestVector(512, 1)),
			wantErrPart: "wrong dimension",
			wantReason:  testErrModelMismatch,
		},
		{
			name:        "base64_dim_1025",
			body:        marshalTEIBase64Embeddings(t, makeTestVector(1025, 1)),
			wantErrPart: "wrong dimension",
			wantReason:  testErrModelMismatch,
		},
		{
			name:        "malformed_base64",
			body:        []byte(`{"object":"list","data":[{"embedding":"not!!valid!!base64"}]}`),
			wantErrPart: "decode error",
			wantReason:  teiErrReasonTransport,
		},
		{
			name:        "misaligned_base64_bytes",
			body:        []byte(`{"object":"list","data":[{"embedding":"AQID"}]}`),
			wantErrPart: "decode error",
			wantReason:  teiErrReasonTransport,
		},
		{
			name:        "null_embedding",
			body:        []byte(`{"object":"list","data":[{"embedding":null}]}`),
			wantErrPart: "decode error",
			wantReason:  teiErrReasonTransport,
		},
		{
			name:        "nan_float32",
			body:        encodeBits(0x7fc00000),
			wantErrPart: "non-finite",
			wantReason:  teiErrReasonTransport,
		},
		{
			name:        "pos_inf_float32",
			body:        encodeBits(0x7f800000),
			wantErrPart: "non-finite",
			wantReason:  teiErrReasonTransport,
		},
		{
			name:        "neg_inf_float32",
			body:        encodeBits(0xff800000),
			wantErrPart: "non-finite",
			wantReason:  teiErrReasonTransport,
		},
		{
			name:        "unexpected_numeric_token",
			body:        []byte(`{"object":"list","data":[{"embedding":123}]}`),
			wantErrPart: "decode error",
			wantReason:  teiErrReasonTransport,
		},
		{
			name:        "base64_exceeds_element_cap",
			body:        []byte(`{"object":"list","data":[{"embedding":"` + strings.Repeat("A", maxTEIBase64Len+4) + `"}]}`),
			wantErrPart: "exceeds limit",
			wantReason:  teiErrReasonTransport,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(testContentTypeHdr, testContentTypeJSON)
				_, _ = w.Write(tc.body)
			}))
			defer server.Close()

			var gotReason string
			client := NewTEIClient(server.URL, testTEIModel, server.Client()).WithObservers(Observers{
				ObserveError: func(reason string) { gotReason = reason },
			})
			_, err := client.Embed(context.Background(), []string{testInputFirst})
			if err == nil {
				t.Fatalf("Embed error = nil, want error containing %q", tc.wantErrPart)
			}
			if !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErrPart)
			}
			if gotReason != tc.wantReason {
				t.Fatalf("error reason = %q, want %q", gotReason, tc.wantReason)
			}
		})
	}
}

func TestTEIClientEmbedDecodesJSONEscapedBase64(t *testing.T) {
	vec := makeTestVector(testExpectedDim, -0.25)
	b64 := base64.StdEncoding.EncodeToString(Float32SliceToBytes(vec))
	escaped := strings.ReplaceAll(b64, "/", `\/`)
	if !strings.Contains(escaped, `\/`) {
		escaped = `\/` + b64[1:]
		raw, err := base64.StdEncoding.DecodeString("/" + b64[1:])
		if err != nil {
			t.Fatalf("decode modified b64: %v", err)
		}
		vec = BytesToFloat32Slice(raw)
	}
	payload := []byte(`{"object":"list","data":[{"embedding":"` + escaped + `"}]}`)

	got, err := decodeTEIEmbeddings(bytes.NewReader(payload), 1)
	if err != nil {
		t.Fatalf("decodeTEIEmbeddings escaped base64 error: %v", err)
	}
	if len(got) != 1 || len(got[0]) != testExpectedDim {
		t.Fatalf("unexpected decoded shape: %d", len(got))
	}
	for j := range vec {
		if math.Float32bits(got[0][j]) != math.Float32bits(vec[j]) {
			t.Fatalf("vec[0][%d] bits mismatch", j)
		}
	}
}

func TestTEIClientEmbedForwardsRequestIDAcrossRetries(t *testing.T) {
	okBody := marshalTEIEmbeddings(t, makeTestVector(testExpectedDim, 1))
	var attempts atomic.Int32
	var mu sync.Mutex
	var gotIDs []string
	var present []bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vals, ok := r.Header["X-Request-Id"]
		mu.Lock()
		present = append(present, ok)
		if ok && len(vals) > 0 {
			gotIDs = append(gotIDs, vals[0])
		} else {
			gotIDs = append(gotIDs, "")
		}
		mu.Unlock()
		if attempts.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(testContentTypeHdr, testContentTypeJSON)
		_, _ = w.Write(okBody)
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, testTEIModel, server.Client())
	client.retryBaseBackoff = time.Millisecond

	ctxWithID := reqctx.WithRequestID(context.Background(), "req-trace-42")
	if _, err := client.Embed(ctxWithID, []string{testInputFirst}); err != nil {
		t.Fatalf("Embed with request ID failed: %v", err)
	}

	mu.Lock()
	if len(gotIDs) != 2 || gotIDs[0] != "req-trace-42" || gotIDs[1] != "req-trace-42" || !present[0] || !present[1] {
		mu.Unlock()
		t.Fatalf("retry X-Request-Id headers = %v (present=%v), want [req-trace-42 req-trace-42]", gotIDs, present)
	}
	gotIDs = nil
	present = nil
	attempts.Store(1)
	mu.Unlock()

	if _, err := client.Embed(context.Background(), []string{testInputFirst}); err != nil {
		t.Fatalf("Embed without request ID failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(present) != 1 || present[0] {
		t.Fatalf("background ctx X-Request-Id present = %v (values=%v), want omitted", present, gotIDs)
	}
}

func BenchmarkDecodeTEIEmbeddings(b *testing.B) {
	const batchSize = 32
	vectors := make([][]float32, batchSize)
	for i := range vectors {
		vectors[i] = makeTestVector(testExpectedDim, float32(i)*0.01)
	}
	floatData := make([]map[string]any, batchSize)
	b64Data := make([]map[string]any, batchSize)
	for i, v := range vectors {
		floatData[i] = map[string]any{"embedding": v}
		b64Data[i] = map[string]any{"embedding": base64.StdEncoding.EncodeToString(Float32SliceToBytes(v))}
	}
	floatPayload, err := json.Marshal(map[string]any{"object": ObjectList, "data": floatData})
	if err != nil {
		b.Fatal(err)
	}
	b64Payload, err := json.Marshal(map[string]any{"object": ObjectList, "data": b64Data})
	if err != nil {
		b.Fatal(err)
	}

	b.Run("Float32JSON_32x1024", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(floatPayload)))
		for i := 0; i < b.N; i++ {
			embs, err := decodeTEIEmbeddings(bytes.NewReader(floatPayload), batchSize)
			if err != nil || len(embs) != batchSize {
				b.Fatalf("decode failed: len=%d err=%v", len(embs), err)
			}
		}
	})

	b.Run("Base64_32x1024", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(b64Payload)))
		for i := 0; i < b.N; i++ {
			embs, err := decodeTEIEmbeddings(bytes.NewReader(b64Payload), batchSize)
			if err != nil || len(embs) != batchSize {
				b.Fatalf("decode failed: len=%d err=%v", len(embs), err)
			}
		}
	})
}

func TestTEIClientFetchInfoSuccess(t *testing.T) {
	t.Run("cpu_tei_info", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/info" {
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write([]byte(`{"model_id":"/data/secret-path","model_dtype":"float32","max_concurrent_requests":512,"device":"cpu","max_input_length":8192,"max_batch_tokens":8192,"max_batch_requests":4,"max_client_batch_size":32}`))
		}))
		defer server.Close()

		client := NewTEIClient(server.URL+"/", testTEIModel, server.Client())
		info, err := client.FetchInfo(context.Background())
		if err != nil {
			t.Fatalf("FetchInfo error: %v", err)
		}
		want := TEIInfo{
			MaxBatchRequests:   4,
			MaxClientBatchSize: 32,
			MaxBatchTokens:     8192,
			MaxInputLength:     8192,
			Device:             "cpu",
		}
		if info != want {
			t.Fatalf("info = %+v, want %+v", info, want)
		}
	})

	t.Run("null_max_batch_requests_zero", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write([]byte(`{"max_batch_requests":null,"max_client_batch_size":32,"max_batch_tokens":16384,"max_input_length":null,"device":null}`))
		}))
		defer server.Close()

		client := NewTEIClient(server.URL, testTEIModel, server.Client())
		info, err := client.FetchInfo(context.Background())
		if err != nil {
			t.Fatalf("FetchInfo error: %v", err)
		}
		want := TEIInfo{MaxBatchRequests: 0, MaxClientBatchSize: 32, MaxBatchTokens: 16384}
		if info != want {
			t.Fatalf("info = %+v, want %+v", info, want)
		}
	})

	t.Run("device_trimmed_and_max_input_length_parsed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write([]byte(`{"max_input_length":2048,"device":"  cuda  "}`))
		}))
		defer server.Close()

		client := NewTEIClient(server.URL, testTEIModel, server.Client())
		info, err := client.FetchInfo(context.Background())
		if err != nil {
			t.Fatalf("FetchInfo error: %v", err)
		}
		want := TEIInfo{MaxInputLength: 2048, Device: "cuda"}
		if info != want {
			t.Fatalf("info = %+v, want %+v", info, want)
		}
	})

	t.Run("oversized_device_cleared", func(t *testing.T) {
		body := `{"max_batch_requests":4,"max_client_batch_size":32,"max_batch_tokens":8192,"max_input_length":2048,"device":"` + strings.Repeat("x", 65) + `"}`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write([]byte(body))
		}))
		defer server.Close()

		client := NewTEIClient(server.URL, testTEIModel, server.Client())
		info, err := client.FetchInfo(context.Background())
		if err != nil {
			t.Fatalf("FetchInfo error: %v", err)
		}
		want := TEIInfo{
			MaxBatchRequests:   4,
			MaxClientBatchSize: 32,
			MaxBatchTokens:     8192,
			MaxInputLength:     2048,
		}
		if info != want {
			t.Fatalf("info = %+v, want %+v", info, want)
		}
	})
}

func TestTEIClientFetchInfoRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"status_503", http.StatusServiceUnavailable, "starting", ""},
		{"bad_json", http.StatusOK, "{not json", ""},
		{"negative_limit", http.StatusOK, `{"max_batch_requests":-1}`, "negative limit"},
		{"negative_max_input_length", http.StatusOK, `{"max_input_length":-1}`, "negative limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			client := NewTEIClient(server.URL, testTEIModel, server.Client())
			_, err := client.FetchInfo(context.Background())
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestTEIClientOmitsModelWhenServedNameDiffers(t *testing.T) {
	respBody := marshalTEIBase64Embeddings(t, makeTestVector(testExpectedDim, 1))

	for _, tc := range []struct {
		name      string
		infoBody  string
		wantKey   bool
		wantModel string
	}{
		{
			name:     "local_snapshot_served_model_name_omits_model",
			infoBody: `{"model_id":"/data/snapshots/abc","served_model_name":"/data/snapshots/abc","max_batch_requests":4,"max_client_batch_size":32,"max_batch_tokens":8192}`,
			wantKey:  false,
		},
		{
			name:     "local_snapshot_model_id_fallback_omits_model",
			infoBody: `{"model_id":"/data/snapshots/abc","max_batch_requests":4}`,
			wantKey:  false,
		},
		{
			name:      "matching_served_model_name_sends_model",
			infoBody:  `{"model_id":"` + testTEIModel + `","served_model_name":"` + testTEIModel + `","max_batch_requests":4}`,
			wantKey:   true,
			wantModel: testTEIModel,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var capturedRaw map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(testContentTypeHdr, testContentTypeJSON)
				switch r.URL.Path {
				case "/info":
					_, _ = w.Write([]byte(tc.infoBody))
				case "/embeddings":
					if err := json.NewDecoder(r.Body).Decode(&capturedRaw); err != nil {
						t.Fatalf("decode /embeddings request: %v", err)
					}
					_, _ = w.Write(respBody)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client := NewTEIClient(server.URL, testTEIModel, server.Client())
			if _, err := client.FetchInfo(context.Background()); err != nil {
				t.Fatalf("FetchInfo error: %v", err)
			}
			if _, err := client.Embed(context.Background(), []string{testInputFirst}); err != nil {
				t.Fatalf("Embed error: %v", err)
			}

			gotVal, hasKey := capturedRaw["model"]
			if hasKey != tc.wantKey {
				t.Fatalf("request has model key = %v (val=%#v), want %v", hasKey, gotVal, tc.wantKey)
			}
			if tc.wantKey && gotVal != tc.wantModel {
				t.Fatalf("request model = %#v, want %q", gotVal, tc.wantModel)
			}
		})
	}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (fc *fakeClock) Now() time.Time {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.now
}

func (fc *fakeClock) Advance(d time.Duration) {
	fc.mu.Lock()
	fc.now = fc.now.Add(d)
	fc.mu.Unlock()
}

type teiCircuitMetrics struct {
	mu         sync.Mutex
	errReasons []string
	batchFills []int
}

func (m *teiCircuitMetrics) observers() Observers {
	return Observers{
		ObserveError: func(reason string) {
			m.mu.Lock()
			m.errReasons = append(m.errReasons, reason)
			m.mu.Unlock()
		},
		ObserveBatchFill: func(inputs int) {
			m.mu.Lock()
			m.batchFills = append(m.batchFills, inputs)
			m.mu.Unlock()
		},
	}
}

func (m *teiCircuitMetrics) reset() {
	m.mu.Lock()
	m.errReasons = nil
	m.batchFills = nil
	m.mu.Unlock()
}

func (m *teiCircuitMetrics) assertCircuitOpenFastFail(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.errReasons) != 1 || m.errReasons[0] != testErrCircuitOpen {
		t.Fatalf("ObserveError calls = %v, want [%q]", m.errReasons, testErrCircuitOpen)
	}
	if len(m.batchFills) != 0 {
		t.Fatalf("ObserveBatchFill calls = %v, want empty", m.batchFills)
	}
}

func TestTEIClientHalfOpenSingleProbeSucceeds(t *testing.T) {
	okBody := marshalTEIBase64Embeddings(t, makeTestVector(testExpectedDim, 1))
	clock := &fakeClock{now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}

	var calls atomic.Int32
	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	var closeProbeOnce sync.Once
	closeRelease := func() {
		closeProbeOnce.Do(func() { close(releaseProbe) })
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1, 2, 3:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 4:
			close(probeStarted)
			<-releaseProbe
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write(okBody)
		default:
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write(okBody)
		}
	}))
	defer server.Close()
	defer closeRelease()

	metrics := &teiCircuitMetrics{}
	client := NewTEIClient(server.URL, testTEIModel, server.Client()).WithObservers(metrics.observers())
	client.retryMaxAttempts = 1
	client.now = clock.Now

	// (a) Threshold failures open the circuit and fast-fail without hitting upstream.
	for i := range 3 {
		if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("call %d: Embed error = nil, want 503 error", i+1)
		}
	}
	metrics.reset()
	if _, err := client.Embed(context.Background(), []string{"x"}); err == nil || !strings.Contains(err.Error(), "TEI circuit open") {
		t.Fatalf("open-circuit Embed err = %v, want TEI circuit open", err)
	}
	metrics.assertCircuitOpenFastFail(t)
	if got := calls.Load(); got != 3 {
		t.Fatalf("upstream calls while open = %d, want 3", got)
	}

	// (b) After cooldown, first caller becomes the single half-open probe;
	// concurrent second caller fast-fails without hitting upstream.
	clock.Advance(client.circuitCooldown)
	probeErrCh := make(chan error, 1)
	go func() {
		_, err := client.Embed(context.Background(), []string{"probe"})
		probeErrCh <- err
	}()
	<-probeStarted

	metrics.reset()
	if _, err := client.Embed(context.Background(), []string{"concurrent"}); err == nil || !strings.Contains(err.Error(), "TEI circuit open") {
		t.Fatalf("concurrent Embed during probe err = %v, want TEI circuit open", err)
	}
	metrics.assertCircuitOpenFastFail(t)
	if got := calls.Load(); got != 4 {
		t.Fatalf("upstream calls during probe = %d, want 4", got)
	}

	// (c) Successful probe closes the circuit and later calls succeed.
	closeRelease()
	if err := <-probeErrCh; err != nil {
		t.Fatalf("probe Embed err = %v, want nil", err)
	}
	if _, err := client.Embed(context.Background(), []string{"after"}); err != nil {
		t.Fatalf("post-probe Embed err = %v, want nil", err)
	}
	if got := calls.Load(); got != 5 {
		t.Fatalf("upstream calls after close = %d, want 5", got)
	}
}

type probeGate struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newProbeGate() *probeGate {
	return &probeGate{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (g *probeGate) close() {
	g.once.Do(func() { close(g.release) })
}

func tripTEICircuit(t *testing.T, client *TEIClient, count int) {
	t.Helper()
	for i := range count {
		if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("call %d: Embed error = nil, want 503 error", i+1)
		}
	}
}

func startAsyncEmbed(ctx context.Context, client *TEIClient, text string) <-chan error {
	errCh := make(chan error, 1)
	go func() {
		_, err := client.Embed(ctx, []string{text})
		errCh <- err
	}()
	return errCh
}

func assertCircuitOpenCall(t *testing.T, client *TEIClient, metrics *teiCircuitMetrics, calls *atomic.Int32, wantCalls int32, label string, wantSubstrs ...string) {
	t.Helper()
	metrics.reset()
	_, err := client.Embed(context.Background(), []string{label})
	if err == nil || !strings.Contains(err.Error(), "TEI circuit open") {
		t.Fatalf("Embed(%s) err = %v, want TEI circuit open", label, err)
	}
	for _, sub := range wantSubstrs {
		if !strings.Contains(err.Error(), sub) {
			t.Fatalf("Embed(%s) err = %v, want substring %q", label, err, sub)
		}
	}
	metrics.assertCircuitOpenFastFail(t)
	if got := calls.Load(); got != wantCalls {
		t.Fatalf("upstream calls on %s = %d, want %d", label, got, wantCalls)
	}
}

func assertEmbedSuccess(t *testing.T, client *TEIClient, text string) {
	t.Helper()
	if _, err := client.Embed(context.Background(), []string{text}); err != nil {
		t.Fatalf("Embed(%s) err = %v, want nil", text, err)
	}
}

func TestTEIClientHalfOpenFailedRetriableProbeReopensCooldown(t *testing.T) {
	okBody := marshalTEIBase64Embeddings(t, makeTestVector(testExpectedDim, 1))
	clock := &fakeClock{now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}

	var calls atomic.Int32
	probe1 := newProbeGate()
	probe2 := newProbeGate()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1, 2, 3:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 4:
			close(probe1.started)
			<-probe1.release
			http.Error(w, "still unavailable", http.StatusServiceUnavailable)
		case 5:
			close(probe2.started)
			<-probe2.release
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write(okBody)
		default:
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write(okBody)
		}
	}))
	defer server.Close()
	defer probe1.close()
	defer probe2.close()

	metrics := &teiCircuitMetrics{}
	client := NewTEIClient(server.URL, testTEIModel, server.Client()).WithObservers(metrics.observers())
	client.retryMaxAttempts = 1
	client.now = clock.Now

	tripTEICircuit(t, client, 3)

	// First half-open probe fails with retriable 503.
	clock.Advance(client.circuitCooldown)
	probe1ErrCh := startAsyncEmbed(context.Background(), client, "probe1")
	<-probe1.started
	assertCircuitOpenCall(t, client, metrics, &calls, 4, "blocked1")

	probe1.close()
	if err := <-probe1ErrCh; err == nil {
		t.Fatal("probe1 Embed err = nil, want 503 error")
	}

	// Circuit is reopened for another full cooldown.
	clock.Advance(client.circuitCooldown - time.Second)
	assertCircuitOpenCall(t, client, metrics, &calls, 4, "still-open")

	// After the next cooldown, exactly one probe is admitted again.
	clock.Advance(time.Second)
	probe2ErrCh := startAsyncEmbed(context.Background(), client, "probe2")
	<-probe2.started
	assertCircuitOpenCall(t, client, metrics, &calls, 5, "blocked2")

	probe2.close()
	if err := <-probe2ErrCh; err != nil {
		t.Fatalf("probe2 Embed err = %v, want nil", err)
	}
	assertEmbedSuccess(t, client, "after")
	if got := calls.Load(); got != 6 {
		t.Fatalf("upstream calls after recovery = %d, want 6", got)
	}
}

func TestTEIClientHalfOpenNonRetriableProbeClosesCircuit(t *testing.T) {
	okBody := marshalTEIBase64Embeddings(t, makeTestVector(testExpectedDim, 1))
	clock := &fakeClock{now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1, 2, 3:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 4:
			http.Error(w, "bad request", http.StatusBadRequest)
		default:
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write(okBody)
		}
	}))
	defer server.Close()

	client := NewTEIClient(server.URL, testTEIModel, server.Client())
	client.retryMaxAttempts = 1
	client.now = clock.Now

	for i := range 3 {
		if _, err := client.Embed(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("call %d: Embed error = nil, want 503 error", i+1)
		}
	}

	clock.Advance(client.circuitCooldown)
	if _, err := client.Embed(context.Background(), []string{"probe-400"}); err == nil || !strings.Contains(err.Error(), "status 400") {
		t.Fatalf("non-retriable probe err = %v, want status 400", err)
	}

	if _, err := client.Embed(context.Background(), []string{"after"}); err != nil {
		t.Fatalf("post non-retriable probe Embed err = %v, want nil", err)
	}
	if got := calls.Load(); got != 5 {
		t.Fatalf("upstream calls = %d, want 5", got)
	}
}

func TestTEIClientHalfOpenCanceledProbeKeepsCircuitOpen(t *testing.T) {
	okBody := marshalTEIBase64Embeddings(t, makeTestVector(testExpectedDim, 1))
	clock := &fakeClock{now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}

	var calls atomic.Int32
	probe := newProbeGate()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1, 2, 3:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 4:
			_, _ = io.Copy(io.Discard, r.Body)
			close(probe.started)
			select {
			case <-r.Context().Done():
			case <-probe.release:
			}
		default:
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write(okBody)
		}
	}))
	defer server.Close()
	defer probe.close()

	metrics := &teiCircuitMetrics{}
	client := NewTEIClient(server.URL, testTEIModel, server.Client()).WithObservers(metrics.observers())
	client.retryMaxAttempts = 1
	client.now = clock.Now

	tripTEICircuit(t, client, 3)

	clock.Advance(client.circuitCooldown)
	probeCtx, cancelProbe := context.WithCancel(context.Background())
	defer cancelProbe()

	probeErrCh := startAsyncEmbed(probeCtx, client, "canceled-probe")
	<-probe.started
	cancelProbe()

	if err := <-probeErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe err = %v, want context.Canceled", err)
	}

	assertCircuitOpenCall(t, client, metrics, &calls, 4, "after-cancel")

	clock.Advance(client.circuitCooldown - time.Second)
	assertCircuitOpenCall(t, client, metrics, &calls, 4, "still-open")

	clock.Advance(time.Second)
	assertEmbedSuccess(t, client, "recovery-probe")
	assertEmbedSuccess(t, client, "after-recovery")
	if got := calls.Load(); got != 6 {
		t.Fatalf("upstream calls after recovery = %d, want 6", got)
	}
}

func runStaleNonProbeCase(t *testing.T, okBody []byte, cancelStale bool) {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}

	var calls atomic.Int32
	stale := newProbeGate()
	probe := newProbeGate()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			_, _ = io.Copy(io.Discard, r.Body)
			close(stale.started)
			select {
			case <-stale.release:
			case <-r.Context().Done():
				return
			}
			http.Error(w, "bad request", http.StatusBadRequest)
		case 2, 3, 4:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 5:
			close(probe.started)
			<-probe.release
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write(okBody)
		default:
			w.Header().Set(testContentTypeHdr, testContentTypeJSON)
			_, _ = w.Write(okBody)
		}
	}))
	defer server.Close()
	defer stale.close()
	defer probe.close()

	metrics := &teiCircuitMetrics{}
	client := NewTEIClient(server.URL, testTEIModel, server.Client()).WithObservers(metrics.observers())
	client.retryMaxAttempts = 1
	client.now = clock.Now

	// Start slow non-probe request while circuit is closed.
	staleCtx, cancelStaleReq := context.WithCancel(context.Background())
	defer cancelStaleReq()
	staleErrCh := startAsyncEmbed(staleCtx, client, "stale")
	<-stale.started

	tripTEICircuit(t, client, 3)

	// Advance past cooldown and start the single half-open probe.
	clock.Advance(client.circuitCooldown)
	probeErrCh := startAsyncEmbed(context.Background(), client, "probe")
	<-probe.started

	// Finish the stale pre-open request while the real probe is in flight.
	finishStaleNonProbe(t, cancelStale, cancelStaleReq, stale, staleErrCh)

	// Stale completion must not clear probe ownership or close the circuit,
	// even if the clock advances past another cooldown.
	assertCircuitOpenCall(t, client, metrics, &calls, 5, "blocked", "probe in flight")
	clock.Advance(client.circuitCooldown)
	assertCircuitOpenCall(t, client, metrics, &calls, 5, "blocked-after-advance", "probe in flight")

	// Release the real probe successfully and verify recovery.
	probe.close()
	if err := <-probeErrCh; err != nil {
		t.Fatalf("probe Embed err = %v, want nil", err)
	}
	assertEmbedSuccess(t, client, "after-recovery")
	if got := calls.Load(); got != 6 {
		t.Fatalf("upstream calls after recovery = %d, want 6", got)
	}
}

func finishStaleNonProbe(t *testing.T, cancel bool, cancelReq context.CancelFunc, stale *probeGate, errCh <-chan error) {
	t.Helper()
	if cancel {
		cancelReq()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("stale canceled Embed err = %v, want context.Canceled", err)
		}
		return
	}
	stale.close()
	if err := <-errCh; err == nil || !strings.Contains(err.Error(), "status 400") {
		t.Fatalf("stale 400 Embed err = %v, want status 400", err)
	}
}

func TestTEIClientStaleNonProbeDoesNotMutateActiveProbe(t *testing.T) {
	okBody := marshalTEIBase64Embeddings(t, makeTestVector(testExpectedDim, 1))
	t.Run("non_retriable_400", func(t *testing.T) {
		runStaleNonProbeCase(t, okBody, false)
	})
	t.Run("canceled_context", func(t *testing.T) {
		runStaleNonProbeCase(t, okBody, true)
	})
}

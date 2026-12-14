package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	fdcache "fd-api/cache"
	"fd-api/embed"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	helloInputJSON     = `{"model":"test","input":"hello"}`
	helloText          = "hello"
	testEmbeddingsPath = "/v1/embeddings"
	testBatchPath      = "/embeddings/batch"
	testModelName      = "test-model"
)

type testEmbeddingsPayload struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	Dimensions     int      `json:"dimensions,omitempty"`
	EncodingFormat string   `json:"encoding_format,omitempty"`
}

type mockEmbedder struct {
	embedFunc func(ctx context.Context, texts []string) ([][]float32, error)
	calls     int
}

func (m *mockEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	m.calls++
	return m.embedFunc(ctx, texts)
}

type mockEmbeddingCache struct {
	getOrLoadFunc        func(ctx context.Context, key string, dim int, loader func(context.Context) ([]float32, error)) ([]float32, error)
	getManyIfPresentFunc func(ctx context.Context, keys []string, dim int) map[int][]float32
	getIfPresentCalls    int
	getManyCalls         int
	setCalls             int
	setManyCalls         int
	// In-memory canonical store keyed by raw text (mirrors production
	// TieredCache's canonical 1024-d storage and cap-clipped [:dim:dim] reads).
	store map[string][]float32
}

func (m *mockEmbeddingCache) lookupLocked(key string, dim int) ([]float32, bool) {
	if m.store == nil || dim <= 0 {
		return nil, false
	}
	v, ok := m.store[key]
	if !ok || len(v) < dim {
		return nil, false
	}
	return v[:dim:dim], true
}

func (m *mockEmbeddingCache) GetIfPresent(_ context.Context, key string, dim int) ([]float32, bool) {
	m.getIfPresentCalls++
	return m.lookupLocked(key, dim)
}

func (m *mockEmbeddingCache) GetManyIfPresent(ctx context.Context, keys []string, dim int) map[int][]float32 {
	m.getManyCalls++
	if m.getManyIfPresentFunc != nil {
		return m.getManyIfPresentFunc(ctx, keys, dim)
	}
	hits := make(map[int][]float32, len(keys))
	for i, key := range keys {
		if v, ok := m.lookupLocked(key, dim); ok {
			hits[i] = v
		}
	}
	return hits
}

func (m *mockEmbeddingCache) storeOne(key string, dim int, emb []float32) {
	if m.store == nil {
		m.store = make(map[string][]float32)
	}
	if dim <= 0 || len(emb) < dim {
		return
	}
	cp := make([]float32, len(emb))
	copy(cp, emb)
	m.store[key] = cp
}

func (m *mockEmbeddingCache) Set(_ context.Context, key string, dim int, emb []float32) {
	m.setCalls++
	m.storeOne(key, dim, emb)
}

func (m *mockEmbeddingCache) SetMany(_ context.Context, keys []string, dim int, embs [][]float32) {
	m.setManyCalls++
	n := min(len(keys), len(embs))
	for i := 0; i < n; i++ {
		m.storeOne(keys[i], dim, embs[i])
	}
}

func (m *mockEmbeddingCache) GetOrLoad(ctx context.Context, key string, dim int, loader func(context.Context) ([]float32, error)) ([]float32, error) {
	if m.getOrLoadFunc != nil {
		return m.getOrLoadFunc(ctx, key, dim, loader)
	}
	return loader(ctx)
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func bufferLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func postJSON(router *gin.Engine, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestCreateEmbeddingUsesBatchedCachePeek(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cache := &mockEmbeddingCache{
		getManyIfPresentFunc: func(ctx context.Context, keys []string, dim int) map[int][]float32 {
			if dim != 1024 {
				t.Fatalf("dim = %d, want 1024", dim)
			}
			if fmt.Sprint(keys) != "[a b c]" {
				t.Fatalf("keys = %v, want [a b c]", keys)
			}
			vec := make([]float32, 1024)
			vec[0] = 20
			return map[int][]float32{1: vec}
		},
	}
	var seen [][]string
	embedder := &mockEmbedder{embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		seen = append(seen, append([]string(nil), texts...))
		vectors := make([][]float32, len(texts))
		for i, text := range texts {
			vec := make([]float32, 1024)
			vec[0] = float32(len(text))
			vec[1] = float32(i)
			vectors[i] = vec
		}
		return vectors, nil
	}}
	handler := NewEmbeddingsHandler(embedder, cache, "test-model", testLogger())
	router := gin.New()
	router.POST("/v1/embeddings", handler.CreateEmbedding)

	w := postJSON(router, "/v1/embeddings", `{"model":"test","input":["a","b","c"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if cache.getManyCalls != 1 {
		t.Fatalf("GetManyIfPresent calls = %d, want 1", cache.getManyCalls)
	}
	if cache.getIfPresentCalls != 0 {
		t.Fatalf("GetIfPresent calls = %d, want 0", cache.getIfPresentCalls)
	}
	if embedder.calls != 1 {
		t.Fatalf("embedder calls = %d, want 1", embedder.calls)
	}
	if fmt.Sprint(seen) != "[[a c]]" {
		t.Fatalf("embedder texts = %v, want [[a c]]", seen)
	}
}

//nolint:gocyclo // table-driven production integration coverage intentionally exercises many request/error/cache paths in one matrix.
func TestCreateEmbedding_ProductionHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name          string
		body          string
		embedFunc     func(ctx context.Context, texts []string) ([][]float32, error)
		cacheFunc     func(ctx context.Context, key string, dim int, loader func(context.Context) ([]float32, error)) ([]float32, error)
		cacheSetup    func(c *mockEmbeddingCache) // pre-populate cache for GetIfPresent path
		wantStatus    int
		checkResponse func(*testing.T, *httptest.ResponseRecorder, *mockEmbedder)
	}{
		{
			name: "valid single text",
			body: helloInputJSON,
			embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
				return [][]float32{{0.1, 0.2, 0.3}}, nil
			},
			wantStatus: http.StatusOK,
			checkResponse: func(t *testing.T, w *httptest.ResponseRecorder, _ *mockEmbedder) {
				var resp embed.EmbeddingsResponse
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				if resp.Object != "list" {
					t.Errorf("expected object=list, got %s", resp.Object)
				}
				if len(resp.Data) != 1 {
					t.Fatalf("expected 1 embedding, got %d", len(resp.Data))
				}
				if resp.Data[0].Index != 0 {
					t.Errorf("expected index=0, got %d", resp.Data[0].Index)
				}
				if resp.Data[0].Dimensions != 1024 {
					t.Errorf("expected dimensions=1024, got %d", resp.Data[0].Dimensions)
				}
			},
		},
		{
			name: "base64 encoding format response",
			body: `{"model":"test","input":"hello","encoding_format":"base64"}`,
			embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
				return [][]float32{{1, 2, 3, 4}}, nil
			},
			wantStatus: http.StatusOK,
			checkResponse: func(t *testing.T, w *httptest.ResponseRecorder, _ *mockEmbedder) {
				var resp embed.EmbeddingsResponse
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				embedding, ok := resp.Data[0].Embedding.(string)
				if !ok {
					t.Fatalf("expected base64 string embedding, got %T", resp.Data[0].Embedding)
				}
				decoded, err := base64.StdEncoding.DecodeString(embedding)
				if err != nil {
					t.Fatalf("decode base64 embedding: %v", err)
				}
				if len(decoded) != 16 {
					t.Fatalf("decoded length = %d, want 16 bytes", len(decoded))
				}
			},
		},
		{
			name: "priority and user are accepted",
			body: `{"model":"test","input":"hello","priority":"high","user":"caller-123"}`,
			embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
				return [][]float32{{0.1, 0.2, 0.3}}, nil
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "512 dimensions slices embedding",
			body: `{"model":"test","input":"hello","dimensions":512}`,
			embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
				vec := make([]float32, 1024)
				for i := range vec {
					vec[i] = float32(i) / 1024.0
				}
				return [][]float32{vec}, nil
			},
			wantStatus: http.StatusOK,
			checkResponse: func(t *testing.T, w *httptest.ResponseRecorder, _ *mockEmbedder) {
				var resp embed.EmbeddingsResponse
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				if resp.Data[0].Dimensions != 512 {
					t.Errorf("expected dimensions=512, got %d", resp.Data[0].Dimensions)
				}
				// JSON round-trip via interface{} yields []interface{} of
				// float64 (Go's json package has no native float32). Re-marshal
				// to []float32 to verify the wire shape is correct.
				raw, ok := resp.Data[0].Embedding.([]interface{})
				if !ok {
					t.Fatalf("expected []interface{} embedding after JSON round-trip, got %T", resp.Data[0].Embedding)
				}
				if len(raw) != 512 {
					t.Errorf("expected embedding len=512, got %d", len(raw))
				}
			},
		},
		{
			name: "cache hit does not call embedder",
			body: `{"model":"test","input":"cached text"}`,
			embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
				t.Fatal("embedder should not be called on cache hit")
				return nil, nil
			},
			// Pre-populate the mock cache with a 1024-dim vector, so the
			// new GetIfPresent-based handler code path short-circuits
			// without hitting the embedder. Mock Set requires len(emb)
			// >= dim (mirrors production TieredCache.Set).
			cacheSetup: func(c *mockEmbeddingCache) {
				cached := make([]float32, 1024)
				cached[0] = 0.5
				cached[1] = 0.6
				cached[2] = 0.7
				c.Set(context.Background(), "cached text", 1024, cached)
			},
			wantStatus: http.StatusOK,
			checkResponse: func(t *testing.T, w *httptest.ResponseRecorder, embedder *mockEmbedder) {
				if got := w.Header().Get(HeaderCache); got != cacheHit {
					t.Fatalf("X-Cache = %q, want %q", got, cacheHit)
				}
				if embedder.calls != 0 {
					t.Fatalf("embedder calls=%d, want 0", embedder.calls)
				}
				var resp embed.EmbeddingsResponse
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				raw, ok := resp.Data[0].Embedding.([]interface{})
				if !ok {
					t.Fatalf("expected []interface{} embedding, got %T", resp.Data[0].Embedding)
				}
				if len(raw) == 0 {
					t.Fatalf("expected non-empty embedding")
				}
				first, ok := raw[0].(float64)
				if !ok {
					t.Fatalf("expected float64 element, got %T", raw[0])
				}
				if first != 0.5 {
					t.Errorf("expected first element=0.5, got %v", first)
				}
				if len(raw) != 1024 {
					t.Errorf("expected embedding len=1024, got %d", len(raw))
				}
			},
		},
		{
			name:       "invalid json",
			body:       `{"model":"test","input":}`,
			embedFunc:  func(ctx context.Context, texts []string) ([][]float32, error) { return nil, nil },
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty input array",
			body:       `{"model":"test","input":[]}`,
			embedFunc:  func(ctx context.Context, texts []string) ([][]float32, error) { return nil, nil },
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid priority",
			body:       `{"model":"test","input":"hello","priority":"urgent"}`,
			embedFunc:  func(ctx context.Context, texts []string) ([][]float32, error) { return nil, nil },
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "tei error returns 500",
			body: helloInputJSON,
			embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
				return nil, errors.New("TEI unavailable")
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "invalid dimensions",
			body:       `{"model":"test","input":helloText,"dimensions":256}`,
			embedFunc:  func(ctx context.Context, texts []string) ([][]float32, error) { return nil, nil },
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			embedder := &mockEmbedder{embedFunc: tt.embedFunc}
			cache := &mockEmbeddingCache{getOrLoadFunc: tt.cacheFunc}
			if tt.cacheSetup != nil {
				tt.cacheSetup(cache)
			}
			handler := NewEmbeddingsHandler(embedder, cache, "test-model", testLogger())
			router := gin.New()
			router.POST("/v1/embeddings", handler.CreateEmbedding)

			w := postJSON(router, "/v1/embeddings", tt.body)
			if w.Code != tt.wantStatus {
				t.Fatalf("expected status %d, got %d. body: %s", tt.wantStatus, w.Code, w.Body.String())
			}
			if tt.checkResponse != nil {
				tt.checkResponse(t, w, embedder)
			}
		})
	}
}

func TestCreateBatchEmbeddings_Validation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	embedder := &mockEmbedder{embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		vec := make([]float32, 1024)
		return [][]float32{vec}, nil
	}}
	cache := &mockEmbeddingCache{}
	handler := NewBatchHandler(embedder, cache, "test-model", testLogger())
	router := gin.New()
	router.POST("/embeddings/batch", handler.CreateBatchEmbeddings)

	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{
			name:       "valid default request",
			body:       `{"inputs":["hello"]}`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "valid 512d float request",
			body:       `{"inputs":["hello"],"dimensions":512,"encoding_format":"float"}`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "invalid dimensions rejected",
			body:       `{"inputs":["hello"],"dimensions":256}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid encoding format rejected",
			body:       `{"inputs":["hello"],"encoding_format":"hex"}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty inputs rejected",
			body:       `{"inputs":[]}`,
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := postJSON(router, "/embeddings/batch", tt.body)
			if w.Code != tt.wantStatus {
				t.Fatalf("expected status %d, got %d. body: %s", tt.wantStatus, w.Code, w.Body.String())
			}
		})
	}
}

func TestCreateBatchEmbeddingsUsesSingleEmbedCallForMisses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var seen [][]string
	embedder := &mockEmbedder{embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		seen = append(seen, append([]string(nil), texts...))
		vectors := make([][]float32, len(texts))
		for i, text := range texts {
			vec := make([]float32, 1024)
			vec[0] = float32(len(text))
			vec[1] = float32(i)
			vectors[i] = vec
		}
		return vectors, nil
	}}
	handler := NewBatchHandler(embedder, &mockEmbeddingCache{}, "test-model", testLogger())
	router := gin.New()
	router.POST("/embeddings/batch", handler.CreateBatchEmbeddings)

	w := postJSON(router, "/embeddings/batch", `{"inputs":["a","b","c","d"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if embedder.calls != 1 {
		t.Fatalf("embedder calls = %d, want 1", embedder.calls)
	}
	wantSeen := [][]string{{"a", "b", "c", "d"}}
	if !reflect.DeepEqual(seen, wantSeen) {
		t.Fatalf("embedder texts = %#v, want %#v", seen, wantSeen)
	}

	w = postJSON(router, "/embeddings/batch", `{"inputs":["a","b","c","d"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if embedder.calls != 1 {
		t.Fatalf("embedder calls after cache hit = %d, want 1", embedder.calls)
	}
}

func TestCreateBatchEmbeddingsRejectsTooLongInputBeforeEmbedder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	embedder := &mockEmbedder{embedFunc: func(context.Context, []string) ([][]float32, error) {
		t.Fatal("embedder should not be called for invalid input")
		return nil, nil
	}}
	handler := NewBatchHandler(embedder, &mockEmbeddingCache{}, "test-model", testLogger())
	router := gin.New()
	router.POST("/embeddings/batch", handler.CreateBatchEmbeddings)

	body, err := json.Marshal(gin.H{"inputs": []string{string(make([]byte, maxBatchInputChars+1))}})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	w := postJSON(router, "/embeddings/batch", string(body))
	assertV1BatchError(t, w, CodeInputTooLong, http.StatusRequestEntityTooLarge, "inputs[0]")
	if embedder.calls != 0 {
		t.Fatalf("embedder calls = %d, want 0", embedder.calls)
	}
}

func TestCreateBatchEmbeddings_Base64Response(t *testing.T) {
	gin.SetMode(gin.TestMode)
	embedder := &mockEmbedder{embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		return [][]float32{{1, 2, 3, 4}}, nil
	}}
	handler := NewBatchHandler(embedder, &mockEmbeddingCache{}, "test-model", testLogger())
	router := gin.New()
	router.POST("/embeddings/batch", handler.CreateBatchEmbeddings)

	w := postJSON(router, "/embeddings/batch", `{"inputs":["hello"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d. body: %s", w.Code, w.Body.String())
	}

	var resp embed.BatchEmbeddingsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), "unmarshal response")
	assert.Equal(t, 1, resp.Count)
	assert.Equal(t, 1024, resp.Dimensions)
	_, err := base64.StdEncoding.DecodeString(resp.Embeddings[0])
	assert.NoError(t, err, "embedding should be valid base64")
}

func TestCreateEmbedding_ModelRequestFieldIsCompatibilityMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)

	embedder := &mockEmbedder{embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		return [][]float32{{0.1, 0.2, 0.3}}, nil
	}}
	handler := NewEmbeddingsHandler(embedder, &mockEmbeddingCache{}, "configured-model", testLogger())
	router := gin.New()
	router.POST("/v1/embeddings", handler.CreateEmbedding)

	w := postJSON(router, "/v1/embeddings", `{"model":"client-placeholder","input":"hello"}`)
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

	var resp embed.EmbeddingsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), "unmarshal response")
	assert.Equal(t, "configured-model", resp.Model, "response model should be authoritative")
	assert.Equal(t, 1, embedder.calls, "mismatched request model should not block embedding generation")
}

func TestCreateEmbedding_SuccessDoesNotEmitInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var logs bytes.Buffer
	embedder := &mockEmbedder{embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		return [][]float32{{0.1, 0.2, 0.3}}, nil
	}}
	handler := NewEmbeddingsHandler(embedder, &mockEmbeddingCache{}, "test-model", bufferLogger(&logs))
	router := gin.New()
	router.POST("/v1/embeddings", handler.CreateEmbedding)

	w := postJSON(router, "/v1/embeddings", helloInputJSON)
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Empty(t, logs.String(), "successful embedding request should not emit info logs")
}

func TestCreateBatchEmbeddings_SuccessDoesNotEmitInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var logs bytes.Buffer
	embedder := &mockEmbedder{embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		return [][]float32{{1, 2, 3, 4}}, nil
	}}
	handler := NewBatchHandler(embedder, &mockEmbeddingCache{}, "test-model", bufferLogger(&logs))
	router := gin.New()
	router.POST("/embeddings/batch", handler.CreateBatchEmbeddings)

	w := postJSON(router, "/embeddings/batch", `{"inputs":["hello"]}`)
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Empty(t, logs.String(), "successful batch request should not emit info logs")
}

func TestEmbeddingsRequest_Unmarshal(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name:     "single string input",
			input:    helloInputJSON,
			expected: []string{helloText},
		},
		{
			name:     "array string input",
			input:    `{"model":"test","input":["hello","world"]}`,
			expected: []string{helloText, "world"},
		},
		{
			name:     "dimensions field parsed",
			input:    `{"model":"test","input":"hello","dimensions":512}`,
			expected: []string{helloText},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req embed.EmbeddingsRequest
			err := json.Unmarshal([]byte(tt.input), &req)
			if err != nil {
				t.Fatalf("unmarshal error: %v", err)
			}
			if len(req.Input) != len(tt.expected) {
				t.Errorf("expected %d inputs, got %d", len(tt.expected), len(req.Input))
			}
			for i, exp := range tt.expected {
				if req.Input[i] != exp {
					t.Errorf("expected input[%d]=%q, got %q", i, exp, req.Input[i])
				}
			}
		})
	}
}

func deterministicTestVector(text string) []float32 {
	sum := sha256.Sum256([]byte(text))
	vec := make([]float32, 1024)
	vec[0] = float32(len(text))
	vec[1] = float32(sum[0]) + float32(sum[1])/256.0
	vec[511] = float32(sum[2]) + 0.5
	vec[512] = float32(sum[3]) + 0.25
	vec[1023] = float32(sum[4]) + 0.125
	return vec
}

func newRecordingEmbedder(seen *[][]string) *mockEmbedder {
	return &mockEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
		*seen = append(*seen, append([]string(nil), texts...))
		vectors := make([][]float32, len(texts))
		for i, text := range texts {
			vectors[i] = deterministicTestVector(text)
		}
		return vectors, nil
	}}
}

func decodeFloatEmbedding(t *testing.T, obj embed.EmbeddingObj) []float32 {
	t.Helper()
	raw, ok := obj.Embedding.([]interface{})
	require.True(t, ok, "expected []interface{} embedding, got %T", obj.Embedding)
	out := make([]float32, len(raw))
	for i, v := range raw {
		f, ok := v.(float64)
		require.True(t, ok, "expected float64 at index %d, got %T", i, v)
		out[i] = float32(f)
	}
	return out
}

func TestCreateEmbeddingPartialHit128DeduplicatesSortsAndPreservesOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cachedTexts, inputs := buildPartialHit128TestInputs()

	mockCache := &mockEmbeddingCache{}
	for _, text := range cachedTexts {
		mockCache.Set(context.Background(), text, 1024, deterministicTestVector(text))
	}
	mockCache.setCalls = 0

	var seen [][]string
	embedder := newRecordingEmbedder(&seen)
	handler := NewEmbeddingsHandler(embedder, mockCache, testModelName, testLogger())
	router := gin.New()
	router.POST(testEmbeddingsPath, handler.CreateEmbedding)

	body, err := json.Marshal(testEmbeddingsPayload{Model: testModelName, Input: inputs})
	require.NoError(t, err)

	w := postJSON(router, testEmbeddingsPath, string(body))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Equal(t, cacheMiss, w.Header().Get(HeaderCache))
	require.Equal(t, 1, mockCache.getManyCalls, "expected single whole-request GetManyIfPresent")
	require.Equal(t, 0, mockCache.getIfPresentCalls)
	require.Equal(t, 1, embedder.calls, "expected single TEI Embed call for 18 unique misses")
	require.Equal(t, 1, mockCache.setManyCalls, "expected single SetMany backfill call")
	require.Equal(t, 0, mockCache.setCalls, "expected no per-item Set calls")

	require.Len(t, seen, 1)
	require.Len(t, seen[0], 18)
	for i := 1; i < len(seen[0]); i++ {
		assert.LessOrEqual(t, len(seen[0][i-1]), len(seen[0][i]), "misses must be sorted by byte length")
	}

	var resp embed.EmbeddingsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data, len(inputs))

	wantTokens := 0
	for i, text := range inputs {
		wantTokens += len(text) / 4
		assert.Equal(t, i, resp.Data[i].Index)
		gotVec := decodeFloatEmbedding(t, resp.Data[i])
		assert.Equal(t, deterministicTestVector(text), gotVec, "slot %d mismatch for %q", i, text)
	}
	assert.Equal(t, wantTokens, resp.Usage.PromptTokens)
	assert.Equal(t, wantTokens, resp.Usage.TotalTokens)

	// Repeat request should be a 100% cache hit with zero extra Embed calls.
	w2 := postJSON(router, testEmbeddingsPath, string(body))
	require.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, cacheHit, w2.Header().Get(HeaderCache))
	assert.Equal(t, 1, embedder.calls)
	assert.Equal(t, w.Body.Bytes(), w2.Body.Bytes())
}

func buildPartialHit128TestInputs() (cachedTexts, inputs []string) {
	cachedTexts = make([]string, 100)
	for i := range cachedTexts {
		cachedTexts[i] = fmt.Sprintf("cached-doc-%03d", i)
	}
	uniqueMisses := make([]string, 18)
	for i := range uniqueMisses {
		uniqueMisses[i] = fmt.Sprintf("miss-%02d-", i) + strings.Repeat("m", (18-i)*17)
	}
	allMisses := make([]string, 0, 28)
	allMisses = append(allMisses, uniqueMisses...)
	allMisses = append(allMisses, uniqueMisses[:10]...)

	inputs = make([]string, 0, 128)
	cachedIdx := 0
	for chunk := 0; chunk < 4; chunk++ {
		for i := 0; i < 25; i++ {
			inputs = append(inputs, cachedTexts[cachedIdx])
			cachedIdx++
		}
		for m := 0; m < 7; m++ {
			inputs = append(inputs, allMisses[m*4+chunk])
		}
	}
	return cachedTexts, inputs
}

func TestCreateEmbeddingHitMissByteForByteIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	combos := []struct {
		name           string
		dims           int
		encodingFormat string
	}{
		{name: "float_1024", dims: 1024, encodingFormat: embed.EncodingFormatFloat},
		{name: "float_512", dims: 512, encodingFormat: embed.EncodingFormatFloat},
		{name: "base64_1024", dims: 1024, encodingFormat: embed.EncodingFormatBase64},
		{name: "base64_512", dims: 512, encodingFormat: embed.EncodingFormatBase64},
	}

	const (
		longInputText   = "longer input text here"
		mediumInputText = "medium text"
		shortInputText  = "short"
	)
	inputs := []string{longInputText, shortInputText, longInputText, mediumInputText, shortInputText}

	for _, tc := range combos {
		t.Run(tc.name, func(t *testing.T) {
			local := fdcache.NewLocalCache(64, 0)
			t.Cleanup(func() { _ = local.Close() })
			tiered := fdcache.NewTieredCacheWithLogger(local, nil, time.Hour, testLogger())

			var seen [][]string
			embedder := newRecordingEmbedder(&seen)
			handler := NewEmbeddingsHandler(embedder, tiered, testModelName, testLogger())
			router := gin.New()
			router.POST(testEmbeddingsPath, handler.CreateEmbedding)

			payload, err := json.Marshal(testEmbeddingsPayload{
				Model:          testModelName,
				Input:          inputs,
				Dimensions:     tc.dims,
				EncodingFormat: tc.encodingFormat,
			})
			require.NoError(t, err)

			first := postJSON(router, testEmbeddingsPath, string(payload))
			require.Equal(t, http.StatusOK, first.Code, "body=%s", first.Body.String())
			require.Equal(t, cacheMiss, first.Header().Get(HeaderCache))
			require.Equal(t, 1, embedder.calls)
			require.Equal(t, [][]string{{shortInputText, mediumInputText, longInputText}}, seen)

			second := postJSON(router, testEmbeddingsPath, string(payload))
			require.Equal(t, http.StatusOK, second.Code, "body=%s", second.Body.String())
			require.Equal(t, cacheHit, second.Header().Get(HeaderCache))
			require.Equal(t, 1, embedder.calls)

			assert.Equal(t, first.Body.Bytes(), second.Body.Bytes(), "cache hit body must match cache miss byte-for-byte")
			assert.Equal(t, sha256.Sum256(first.Body.Bytes()), sha256.Sum256(second.Body.Bytes()), "SHA-256 ETag digest must match across miss and hit")
		})
	}
}

func TestCreateEmbeddingMultiChunkMissAndPartialFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	inputs := make([]string, 70)
	for i := range inputs {
		inputs[i] = fmt.Sprintf("chunk-item-%02d-", i) + strings.Repeat("z", (70-i)*5)
	}
	payload, err := json.Marshal(testEmbeddingsPayload{Model: testModelName, Input: inputs})
	require.NoError(t, err)

	t.Run("splits_70_unique_misses_into_32_32_6", func(t *testing.T) {
		mockCache := &mockEmbeddingCache{}
		var seen [][]string
		embedder := newRecordingEmbedder(&seen)
		handler := NewEmbeddingsHandler(embedder, mockCache, testModelName, testLogger())
		router := gin.New()
		router.POST(testEmbeddingsPath, handler.CreateEmbedding)

		w := postJSON(router, testEmbeddingsPath, string(payload))
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.Equal(t, 1, mockCache.getManyCalls)
		require.Equal(t, 3, embedder.calls)
		require.Equal(t, 3, mockCache.setManyCalls)
		require.Equal(t, 0, mockCache.setCalls)
		require.Equal(t, []int{32, 32, 6}, []int{len(seen[0]), len(seen[1]), len(seen[2])})

		var resp embed.EmbeddingsResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Data, 70)
		for i, text := range inputs {
			assert.Equal(t, deterministicTestVector(text), decodeFloatEmbedding(t, resp.Data[i]))
		}
	})

	t.Run("chunk_2_failure_preserves_chunk_1_backfill", func(t *testing.T) {
		mockCache := &mockEmbeddingCache{}
		var seen [][]string
		embedder := &mockEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
			seen = append(seen, append([]string(nil), texts...))
			if len(seen) == 2 {
				return nil, errors.New("backend chunk 2 failed")
			}
			vectors := make([][]float32, len(texts))
			for i, text := range texts {
				vectors[i] = deterministicTestVector(text)
			}
			return vectors, nil
		}}
		handler := NewEmbeddingsHandler(embedder, mockCache, testModelName, testLogger())
		router := gin.New()
		router.POST(testEmbeddingsPath, handler.CreateEmbedding)

		w := postJSON(router, testEmbeddingsPath, string(payload))
		require.Equal(t, http.StatusInternalServerError, w.Code, "body=%s", w.Body.String())
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, CodeInternalError, errResp.Error.Code)
		assert.Equal(t, "embedding generation failed", errResp.Error.Message)

		assert.Equal(t, 2, embedder.calls, "must stop after chunk 2 error without dispatching chunk 3")
		assert.Equal(t, 1, mockCache.setManyCalls, "chunk 1 must be backfilled before chunk 2 fails")
		require.Len(t, seen, 2)
		for _, text := range seen[0] {
			_, ok := mockCache.GetIfPresent(context.Background(), text, 1024)
			assert.True(t, ok, "chunk 1 text %q should already be cached", text)
		}
		for _, text := range seen[1] {
			_, ok := mockCache.GetIfPresent(context.Background(), text, 1024)
			assert.False(t, ok, "failed chunk 2 text %q must not be cached", text)
		}
	})

	t.Run("count_mismatch_returns_distinct_message", func(t *testing.T) {
		mockCache := &mockEmbeddingCache{}
		embedder := &mockEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
			return [][]float32{deterministicTestVector(texts[0])}, nil
		}}
		handler := NewEmbeddingsHandler(embedder, mockCache, testModelName, testLogger())
		router := gin.New()
		router.POST(testEmbeddingsPath, handler.CreateEmbedding)

		w := postJSON(router, testEmbeddingsPath, `{"model":"test","input":["one","two"]}`)
		require.Equal(t, http.StatusInternalServerError, w.Code)
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, CodeInternalError, errResp.Error.Code)
		assert.Equal(t, "embedding generation failed: model returned wrong count", errResp.Error.Message)
		assert.Equal(t, 0, mockCache.setManyCalls)
	})

	t.Run("real_tei_client_count_mismatch_returns_distinct_message", func(t *testing.T) {
		vec := make([]float32, 1024)
		vec[0] = 0.25
		teiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"embedding": vec},
				},
			})
		}))
		defer teiServer.Close()

		teiClient := embed.NewTEIClient(teiServer.URL, testModelName, teiServer.Client())
		mockCache := &mockEmbeddingCache{}
		handler := NewEmbeddingsHandler(teiClient, mockCache, testModelName, testLogger())
		router := gin.New()
		router.POST(testEmbeddingsPath, handler.CreateEmbedding)

		w := postJSON(router, testEmbeddingsPath, `{"model":"test","input":["one","two"]}`)
		require.Equal(t, http.StatusInternalServerError, w.Code)
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, CodeInternalError, errResp.Error.Code)
		assert.Equal(t, "embedding generation failed: model returned wrong count", errResp.Error.Message)
		assert.Equal(t, 0, mockCache.setManyCalls)
	})
}

func TestCreateEmbeddingEmptyStringAndStableEqualLengthOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mockCache := &mockEmbeddingCache{}
	var seen [][]string
	embedder := newRecordingEmbedder(&seen)
	handler := NewEmbeddingsHandler(embedder, mockCache, testModelName, testLogger())
	router := gin.New()
	router.POST(testEmbeddingsPath, handler.CreateEmbedding)

	inputs := []string{"", "bb", "long-text", "", "aa", "cc", "bb"}
	payload, err := json.Marshal(testEmbeddingsPayload{Model: testModelName, Input: inputs})
	require.NoError(t, err)

	w := postJSON(router, testEmbeddingsPath, string(payload))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Equal(t, 1, embedder.calls)
	require.Equal(t, 1, mockCache.setManyCalls)
	// Stable byte-length sort: "" (0), then equal-length "bb", "aa", "cc" in first-seen order, then "long-text" (9).
	require.Equal(t, [][]string{{"", "bb", "aa", "cc", "long-text"}}, seen)

	var resp embed.EmbeddingsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data, len(inputs))
	for i, text := range inputs {
		assert.Equal(t, deterministicTestVector(text), decodeFloatEmbedding(t, resp.Data[i]))
	}
}

func TestTruncateEmbeddingCapClips512View(t *testing.T) {
	full := make([]float32, 1024)
	full[511] = 11.5
	full[512] = 42.25

	short := truncateEmbedding(full, 512)
	require.Len(t, short, 512)
	require.Equal(t, 512, cap(short), "512-d view must be cap-clipped so append cannot mutate index 512")

	short = append(short, 999.0)
	assert.Equal(t, float32(999.0), short[512])
	assert.Equal(t, float32(42.25), full[512], "appending to truncated view must not mutate backing canonical slice")
}

func TestCreateBatchEmbeddingsDeduplicatesAndSortsMisses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mockCache := &mockEmbeddingCache{}
	mockCache.Set(context.Background(), "cached", 1024, deterministicTestVector("cached"))
	mockCache.setCalls = 0

	var seen [][]string
	embedder := newRecordingEmbedder(&seen)
	handler := NewBatchHandler(embedder, mockCache, testModelName, testLogger())
	router := gin.New()
	router.POST(testBatchPath, handler.CreateBatchEmbeddings)

	w := postJSON(router, testBatchPath, `{"inputs":["longer-text","cached","short","longer-text"]}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, 1, mockCache.getManyCalls)
	assert.Equal(t, 1, embedder.calls)
	assert.Equal(t, 1, mockCache.setManyCalls)
	assert.Equal(t, 0, mockCache.setCalls)
	assert.Equal(t, [][]string{{"short", "longer-text"}}, seen)

	var resp embed.BatchEmbeddingsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, 4, resp.Count)
	require.Len(t, resp.Embeddings, 4)
	assert.Equal(t, resp.Embeddings[0], resp.Embeddings[3], "duplicate inputs must produce identical base64 vectors")
}

func TestCreateEmbeddingTimeoutReturns504AndBackfillsCompletedSubBatches(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mockCache := &mockEmbeddingCache{}
	var seen [][]string
	embedder := &mockEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
		seen = append(seen, append([]string(nil), texts...))
		if len(seen) == 2 {
			return nil, fmt.Errorf("Post \"http://tei:80/embeddings\": %w", context.DeadlineExceeded)
		}
		vecs := make([][]float32, len(texts))
		for i, text := range texts {
			vecs[i] = deterministicTestVector(text)
		}
		return vecs, nil
	}}

	handler := NewEmbeddingsHandler(embedder, mockCache, testModelName, testLogger())
	handler.SetSubBatchSizeProvider(func() int { return 4 })
	router := gin.New()
	router.POST(testEmbeddingsPath, handler.CreateEmbedding)

	inputs := []string{"a1", "a2", "a3", "a4", "b1", "b2", "b3", "b4", "c1", "c2"}
	payload, err := json.Marshal(testEmbeddingsPayload{Model: testModelName, Input: inputs})
	require.NoError(t, err)

	w := postJSON(router, testEmbeddingsPath, string(payload))
	require.Equal(t, http.StatusGatewayTimeout, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, "5", w.Header().Get("Retry-After"))
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
	assert.Equal(t, CodeRequestTimeout, errResp.Error.Code)
	assert.Equal(t, TypeTimeoutError, errResp.Error.Type)

	// Chunk 1 (4 items) completed and was backfilled into cache before chunk 2 timed out.
	require.Len(t, seen, 2)
	assert.Len(t, seen[0], 4)
	assert.Len(t, seen[1], 4)
	assert.Equal(t, 1, mockCache.setManyCalls)
	for _, cachedText := range seen[0] {
		_, hit := mockCache.GetIfPresent(context.Background(), cachedText, 1024)
		assert.True(t, hit, "completed chunk entry %q should be cached before later timeout", cachedText)
	}
}

func TestCreateEmbeddingAdaptiveSubBatchSplits32IntoChunksOf4(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mockCache := &mockEmbeddingCache{}
	var seen [][]string
	embedder := newRecordingEmbedder(&seen)
	handler := NewEmbeddingsHandler(embedder, mockCache, testModelName, testLogger())
	handler.SetSubBatchSizeProvider(func() int { return 4 })
	router := gin.New()
	router.POST(testEmbeddingsPath, handler.CreateEmbedding)

	inputs := make([]string, 10)
	for i := range inputs {
		inputs[i] = fmt.Sprintf("clause-%02d", i)
	}
	payload, err := json.Marshal(testEmbeddingsPayload{Model: testModelName, Input: inputs})
	require.NoError(t, err)

	w := postJSON(router, testEmbeddingsPath, string(payload))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Len(t, seen, 3)
	assert.Len(t, seen[0], 4)
	assert.Len(t, seen[1], 4)
	assert.Len(t, seen[2], 2)
}

func TestCreateBatchEmbeddingsTimeoutReturns504(t *testing.T) {
	gin.SetMode(gin.TestMode)
	embedder := &mockEmbedder{embedFunc: func(_ context.Context, _ []string) ([][]float32, error) {
		return nil, context.DeadlineExceeded
	}}
	handler := NewBatchHandler(embedder, &mockEmbeddingCache{}, testModelName, testLogger())
	router := gin.New()
	router.POST(testBatchPath, handler.CreateBatchEmbeddings)

	w := postJSON(router, testBatchPath, `{"inputs":["a","b"]}`)
	require.Equal(t, http.StatusGatewayTimeout, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, "5", w.Header().Get("Retry-After"))
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
	assert.Equal(t, CodeRequestTimeout, errResp.Error.Code)
}

func TestCreateEmbeddingClientCancelDoesNotReturn504(t *testing.T) {
	gin.SetMode(gin.TestMode)
	embedder := &mockEmbedder{embedFunc: func(_ context.Context, _ []string) ([][]float32, error) {
		return nil, context.Canceled
	}}
	handler := NewEmbeddingsHandler(embedder, &mockEmbeddingCache{}, testModelName, testLogger())
	router := gin.New()
	router.POST(testEmbeddingsPath, handler.CreateEmbedding)

	w := postJSON(router, testEmbeddingsPath, helloInputJSON)
	require.Equal(t, http.StatusInternalServerError, w.Code, "client cancel must not map to 504; body=%s", w.Body.String())
	assert.Empty(t, w.Header().Get("Retry-After"))
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
	assert.Equal(t, CodeInternalError, errResp.Error.Code)
}

func TestCreateEmbeddingHTTPClientTimeoutReturns504(t *testing.T) {
	gin.SetMode(gin.TestMode)
	release := make(chan struct{})
	slowTEI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer slowTEI.Close()
	defer close(release)

	httpClient := &http.Client{Timeout: 25 * time.Millisecond}
	teiClient := embed.NewTEIClient(slowTEI.URL, testModelName, httpClient)
	handler := NewEmbeddingsHandler(teiClient, &mockEmbeddingCache{}, testModelName, testLogger())
	router := gin.New()
	router.POST(testEmbeddingsPath, handler.CreateEmbedding)

	w := postJSON(router, testEmbeddingsPath, helloInputJSON)
	require.Equal(t, http.StatusGatewayTimeout, w.Code, "http.Client timeout must map to 504; body=%s", w.Body.String())
	assert.Equal(t, "5", w.Header().Get("Retry-After"))
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
	assert.Equal(t, CodeRequestTimeout, errResp.Error.Code)
}

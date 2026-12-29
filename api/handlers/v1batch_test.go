package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testV1BatchPath = "/v1/batch"

func TestV1BatchHandlerCreatesEmbeddingsForBatches(t *testing.T) {
	gin.SetMode(gin.TestMode)
	embedder := &mockEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
		vectors := make([][]float32, len(texts))
		for i := range texts {
			vectors[i] = []float32{float32(len(texts[i])), float32(i)}
		}
		return vectors, nil
	}}
	router := gin.New()
	handler := NewV1BatchHandler(embedder, &mockEmbeddingCache{}, testLogger())
	router.POST("/v1/batch", handler.CreateBatch)

	w := postJSON(router, "/v1/batch", `{"batches":[["a","b","c","d"],["e","f","g","h"]]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp v1BatchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(resp.Batches) != 2 {
		t.Fatalf("outer batches = %d, want 2", len(resp.Batches))
	}
	for i, batch := range resp.Batches {
		if len(batch) != 4 {
			t.Fatalf("batch %d embeddings = %d, want 4", i, len(batch))
		}
		for j, vector := range batch {
			if len(vector) != 2 {
				t.Fatalf("batch %d embedding %d length = %d, want 2", i, j, len(vector))
			}
		}
	}
}

func TestV1BatchFlattensGroupsIntoSingleEmbedCall(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var seen [][]string
	embedder := &mockEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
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
	mockCache := &mockEmbeddingCache{}
	router := gin.New()
	handler := NewV1BatchHandler(embedder, mockCache, testLogger())
	router.POST(testV1BatchPath, handler.CreateBatch)

	w := postJSON(router, testV1BatchPath, `{"batches":[["a","b","c","d"],["e","f","g","h"]]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if mockCache.getManyCalls != 1 {
		t.Fatalf("GetManyIfPresent calls = %d, want 1", mockCache.getManyCalls)
	}
	if mockCache.setManyCalls != 1 {
		t.Fatalf("SetMany calls = %d, want 1", mockCache.setManyCalls)
	}
	if embedder.calls != 1 {
		t.Fatalf("embedder calls = %d, want 1", embedder.calls)
	}
	wantSeen := [][]string{{"a", "b", "c", "d", "e", "f", "g", "h"}}
	if !reflect.DeepEqual(seen, wantSeen) {
		t.Fatalf("embedder texts = %#v, want %#v", seen, wantSeen)
	}

	w = postJSON(router, testV1BatchPath, `{"batches":[["a","b","c","d"],["e","f","g","h"]]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if embedder.calls != 1 {
		t.Fatalf("embedder calls after cache hit = %d, want 1", embedder.calls)
	}
}

func TestV1BatchCrossGroupDeduplicationAndLengthSorting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		hitText    = "hit-text"
		longClause = "very-long-clause"
		midLenText = "mid-len"
	)
	mockCache := &mockEmbeddingCache{}
	mockCache.Set(context.Background(), hitText, 1024, deterministicTestVector(hitText))
	mockCache.setCalls = 0

	var seen [][]string
	embedder := newRecordingEmbedder(&seen)
	router := gin.New()
	handler := NewV1BatchHandler(embedder, mockCache, testLogger())
	router.POST(testV1BatchPath, handler.CreateBatch)

	batches := [][]string{
		{longClause, hitText},
		{"a", longClause, midLenText},
		{midLenText, "a", hitText},
	}
	body, err := json.Marshal(v1BatchRequest{Batches: batches})
	require.NoError(t, err)

	w := postJSON(router, testV1BatchPath, string(body))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, 1, mockCache.getManyCalls)
	assert.Equal(t, 1, embedder.calls)
	assert.Equal(t, 1, mockCache.setManyCalls)
	assert.Equal(t, 0, mockCache.setCalls)
	assert.Equal(t, [][]string{{"a", midLenText, longClause}}, seen)

	var resp v1BatchResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Batches, len(batches))
	for g, group := range batches {
		require.Len(t, resp.Batches[g], len(group))
		for i, text := range group {
			assert.Equal(t, deterministicTestVector(text), resp.Batches[g][i], "group %d item %d mismatch", g, i)
		}
	}
}

func TestV1BatchChunksFlattenedMissesAt32AndPreservesGroupOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mockCache := &mockEmbeddingCache{}
	batches := make([][]string, 3)
	for g := range batches {
		batches[g] = make([]string, 25)
		for i := range batches[g] {
			idx := g*25 + i
			text := fmt.Sprintf("nested-%02d-", idx) + strings.Repeat("q", (75-idx)*4)
			batches[g][i] = text
			if idx < 5 {
				mockCache.Set(context.Background(), text, 1024, deterministicTestVector(text))
			}
		}
	}
	mockCache.setCalls = 0

	var seen [][]string
	embedder := newRecordingEmbedder(&seen)
	router := gin.New()
	handler := NewV1BatchHandler(embedder, mockCache, testLogger())
	router.POST(testV1BatchPath, handler.CreateBatch)

	body, err := json.Marshal(v1BatchRequest{Batches: batches})
	require.NoError(t, err)

	w := postJSON(router, testV1BatchPath, string(body))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, 1, mockCache.getManyCalls)
	assert.Equal(t, 3, embedder.calls)
	assert.Equal(t, 3, mockCache.setManyCalls)
	require.Equal(t, []int{32, 32, 6}, []int{len(seen[0]), len(seen[1]), len(seen[2])})

	var resp v1BatchResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Batches, len(batches))
	for g, group := range batches {
		require.Len(t, resp.Batches[g], len(group))
		for i, text := range group {
			assert.Equal(t, deterministicTestVector(text), resp.Batches[g][i], "group %d item %d mismatch", g, i)
		}
	}
}

func TestV1BatchHandlerRejectsOversizedInnerBatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := NewV1BatchHandler(&mockEmbedder{}, &mockEmbeddingCache{}, testLogger())
	router.POST("/v1/batch", handler.CreateBatch)

	inputs := make([]string, maxV1BatchInputs+1)
	for i := range inputs {
		inputs[i] = "x"
	}
	body, err := json.Marshal(gin.H{"batches": [][]string{inputs}})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	w := postJSON(router, "/v1/batch", string(body))
	assertV1BatchError(t, w, CodeBatchTooLarge, http.StatusRequestEntityTooLarge, "batches[0]")
}

func TestV1BatchHandlerRejectsEmptyBatches(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := NewV1BatchHandler(&mockEmbedder{}, &mockEmbeddingCache{}, testLogger())
	router.POST("/v1/batch", handler.CreateBatch)

	w := postJSON(router, "/v1/batch", `{"batches":[]}`)
	assertV1BatchError(t, w, CodeInputRequired, http.StatusBadRequest, "batches")
}

func TestV1BatchHandlerRejectsTooLongInputBeforeEmbedder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	embedder := &mockEmbedder{embedFunc: func(context.Context, []string) ([][]float32, error) {
		t.Fatal("embedder should not be called for invalid input")
		return nil, nil
	}}
	router := gin.New()
	handler := NewV1BatchHandler(embedder, &mockEmbeddingCache{}, testLogger())
	router.POST("/v1/batch", handler.CreateBatch)

	body, err := json.Marshal(gin.H{"batches": [][]string{{string(make([]byte, maxBatchInputChars+1))}}})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	w := postJSON(router, "/v1/batch", string(body))
	assertV1BatchError(t, w, CodeInputTooLong, http.StatusRequestEntityTooLarge, "batches[0][0]")
	if embedder.calls != 0 {
		t.Fatalf("embedder calls = %d, want 0", embedder.calls)
	}
}

func assertV1BatchError(t *testing.T, w *httptest.ResponseRecorder, wantCode string, wantStatus int, wantParam string) {
	t.Helper()
	if w.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, wantStatus, w.Body.String())
	}
	var resp ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal error response: %v; body=%s", err, w.Body.String())
	}
	if resp.Error.Code != wantCode {
		t.Fatalf("error.code = %q, want %q", resp.Error.Code, wantCode)
	}
	if resp.Error.Param != wantParam {
		t.Fatalf("error.param = %q, want %q", resp.Error.Param, wantParam)
	}
}

func TestV1BatchHandlerTimeoutReturns504AndRespectsSubBatchProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var chunks []int
	embedder := &mockEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
		chunks = append(chunks, len(texts))
		if len(chunks) == 2 {
			return nil, context.DeadlineExceeded
		}
		vecs := make([][]float32, len(texts))
		for i, text := range texts {
			vecs[i] = deterministicTestVector(text)
		}
		return vecs, nil
	}}
	router := gin.New()
	handler := NewV1BatchHandler(embedder, &mockEmbeddingCache{}, testLogger())
	handler.SetSubBatchSizeProvider(func() int { return 4 })
	router.POST(testV1BatchPath, handler.CreateBatch)

	w := postJSON(router, testV1BatchPath, `{"batches":[["a","b","c"],["d","e","f"]]}`)
	assertV1BatchError(t, w, CodeRequestTimeout, http.StatusGatewayTimeout, "")
	assert.Equal(t, "5", w.Header().Get("Retry-After"))
	assert.Equal(t, []int{4, 2}, chunks)
}

func TestV1BatchInputLengthCountsRunes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("accepts_2048_cyrillic_runes", func(t *testing.T) {
		embedder := &mockEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
			return [][]float32{deterministicTestVector(texts[0])}, nil
		}}
		router := gin.New()
		router.POST(testV1BatchPath, NewV1BatchHandler(embedder, &mockEmbeddingCache{}, testLogger()).CreateBatch)

		body, err := json.Marshal(gin.H{"batches": [][]string{{strings.Repeat("я", maxBatchInputChars)}}})
		require.NoError(t, err)
		w := postJSON(router, testV1BatchPath, string(body))
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, 1, embedder.calls)
	})

	t.Run("rejects_2049_cyrillic_runes", func(t *testing.T) {
		embedder := &mockEmbedder{embedFunc: func(context.Context, []string) ([][]float32, error) {
			t.Fatal("embedder should not be called for invalid input")
			return nil, nil
		}}
		router := gin.New()
		router.POST(testV1BatchPath, NewV1BatchHandler(embedder, &mockEmbeddingCache{}, testLogger()).CreateBatch)

		body, err := json.Marshal(gin.H{"batches": [][]string{{"ok"}, {"a", strings.Repeat("я", maxBatchInputChars+1)}}})
		require.NoError(t, err)
		w := postJSON(router, testV1BatchPath, string(body))
		assertV1BatchError(t, w, CodeInputTooLong, http.StatusRequestEntityTooLarge, "batches[1][1]")
		assert.Equal(t, 0, embedder.calls)
	})
}

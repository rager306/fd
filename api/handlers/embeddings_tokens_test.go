package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"fd-api/embed"
	"fd-api/internal/embedkit"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func embeddingCacheMethodNames(t reflect.Type) map[string]struct{} {
	names := make(map[string]struct{}, t.NumMethod())
	for i := range t.NumMethod() {
		names[t.Method(i).Name] = struct{}{}
	}
	return names
}

func TestEmbeddingCacheMethodSetMatchesEmbedkitCache(t *testing.T) {
	got := embeddingCacheMethodNames(reflect.TypeOf((*EmbeddingCache)(nil)).Elem())
	want := map[string]struct{}{
		"GetManyIfPresent": {},
		"SetMany":          {},
	}
	require.Equal(t, want, got, "EmbeddingCache must expose the canonical two-method cache surface")

	canonical := embeddingCacheMethodNames(reflect.TypeOf((*embedkit.Cache)(nil)).Elem())
	require.Equal(t, canonical, got, "EmbeddingCache must match embedkit.Cache")
}

func TestEmbeddingsHandlerPromptTokensMatchSharedEstimate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	texts := []string{"привет", "мир"}
	wantTokens := embed.EstimatePromptTokens(texts...)
	require.Equal(t, 2, wantTokens, "fixture must pin the Cyrillic prompt token total")

	embedder := &mockEmbedder{embedFunc: func(_ context.Context, batch []string) ([][]float32, error) {
		vectors := make([][]float32, len(batch))
		for i, text := range batch {
			vectors[i] = deterministicTestVector(text)
		}
		return vectors, nil
	}}
	handler := NewEmbeddingsHandler(embedder, &mockEmbeddingCache{}, testModelName, testLogger())
	router := gin.New()
	router.POST(testEmbeddingsPath, handler.CreateEmbedding)

	payload, err := json.Marshal(testEmbeddingsPayload{Model: testModelName, Input: texts})
	require.NoError(t, err)
	recorder := postJSON(router, testEmbeddingsPath, string(payload))
	require.Equal(t, http.StatusOK, recorder.Code, "body=%s", recorder.Body.String())

	var resp embed.EmbeddingsResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))
	require.Len(t, resp.Data, len(texts))
	assert.Equal(t, wantTokens, resp.Usage.PromptTokens)
	assert.Equal(t, wantTokens, resp.Usage.TotalTokens)
}

package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddingsETagDeterminismAndBoundaries(t *testing.T) {
	base := EmbeddingsETag("model-a", "ns:v2", 1024, "float", []string{"ab", "c"})
	require.NotEmpty(t, base)
	require.True(t, strings.HasPrefix(base, `"`))
	require.True(t, strings.HasSuffix(base, `"`))

	assert.Equal(t, base, EmbeddingsETag("model-a", "ns:v2", 1024, "float", []string{"ab", "c"}))
	assert.NotEqual(t, base, EmbeddingsETag("model-b", "ns:v2", 1024, "float", []string{"ab", "c"}))
	assert.NotEqual(t, base, EmbeddingsETag("model-a", "ns:v3", 1024, "float", []string{"ab", "c"}))
	assert.NotEqual(t, base, EmbeddingsETag("model-a", "ns:v2", 512, "float", []string{"ab", "c"}))
	assert.NotEqual(t, base, EmbeddingsETag("model-a", "ns:v2", 1024, "base64", []string{"ab", "c"}))
	assert.NotEqual(t, base, EmbeddingsETag("model-a", "ns:v2", 1024, "float", []string{"a", "bc"}))
	assert.NotEqual(t, base, EmbeddingsETag("model-a", "ns:v2", 1024, "float", []string{"c", "ab"}))
}

func TestETagMatchesHandlesListsAndWildcard(t *testing.T) {
	const etag = `"abc"`
	assert.False(t, ETagMatches("", etag))
	assert.False(t, ETagMatches(etag, ""))
	assert.True(t, ETagMatches(etag, etag))
	assert.True(t, ETagMatches("*", etag))
	assert.True(t, ETagMatches(`"zzz", "abc"`, etag))
	assert.True(t, ETagMatches(`abc`, etag))
	assert.False(t, ETagMatches(`W/"abc"`, etag))
	assert.False(t, ETagMatches(`"def"`, etag))
}

func TestCreateEmbeddingDeterministicETagAnd304SkipsBackend(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var seen [][]string
	embedder := newRecordingEmbedder(&seen)
	mockCache := &mockEmbeddingCache{}
	handler := NewEmbeddingsHandler(embedder, mockCache, testModelName, testLogger())
	handler.SetCacheNamespace("embed:cache:v2")

	router := gin.New()
	router.POST(testEmbeddingsPath, handler.CreateEmbedding)

	body := `{"model":"deepvk/USER-bge-m3","input":["hello","world"],"dimensions":512}`
	first := postJSON(router, testEmbeddingsPath, body)
	require.Equal(t, http.StatusOK, first.Code, "body=%s", first.Body.String())

	etag := first.Header().Get(HeaderETag)
	require.NotEmpty(t, etag)
	assert.Equal(t, CacheControlPrivate, first.Header().Get(HeaderCacheControl))
	assert.Equal(t, 1, embedder.calls)
	assert.Equal(t, 1, mockCache.getManyCalls)

	req := httptest.NewRequest(http.MethodPost, testEmbeddingsPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderIfNoneMatch, etag)
	second := httptest.NewRecorder()
	router.ServeHTTP(second, req)

	require.Equal(t, http.StatusNotModified, second.Code)
	assert.Empty(t, second.Body.Bytes())
	assert.Equal(t, etag, second.Header().Get(HeaderETag))
	assert.Equal(t, CacheControlPrivate, second.Header().Get(HeaderCacheControl))
	assert.Equal(t, 1, embedder.calls, "304 must skip embedder call")
	assert.Equal(t, 1, mockCache.getManyCalls, "304 must skip cache lookup")

	singleStr := postJSON(router, testEmbeddingsPath, `{"model":"deepvk/USER-bge-m3","input":"same"}`)
	singleArr := postJSON(router, testEmbeddingsPath, `{"model":"deepvk/USER-bge-m3","input":["same"]}`)
	require.Equal(t, http.StatusOK, singleStr.Code)
	require.Equal(t, http.StatusOK, singleArr.Code)
	assert.Equal(t, singleStr.Header().Get(HeaderETag), singleArr.Header().Get(HeaderETag))

	explicitDefaults := postJSON(router, testEmbeddingsPath, `{"model":"deepvk/USER-bge-m3","input":"same","dimensions":1024,"encoding_format":"float"}`)
	require.Equal(t, http.StatusOK, explicitDefaults.Code)
	assert.Equal(t, singleStr.Header().Get(HeaderETag), explicitDefaults.Header().Get(HeaderETag))
}

func TestEmbeddingsETagLongStringsConcurrentPoolSafety(t *testing.T) {
	longA := strings.Repeat("договор-поставки-44-фз-", 400) // > 4096 bytes
	longB := longA + "!"
	wantA := EmbeddingsETag("model-a", "ns:v2", 1024, "float", []string{longA})
	wantB := EmbeddingsETag("model-a", "ns:v2", 1024, "float", []string{longB})
	require.NotEqual(t, wantA, wantB)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				assert.Equal(t, wantA, EmbeddingsETag("model-a", "ns:v2", 1024, "float", []string{longA}))
			} else {
				assert.Equal(t, wantB, EmbeddingsETag("model-a", "ns:v2", 1024, "float", []string{longB}))
			}
		}(i)
	}
	wg.Wait()
}

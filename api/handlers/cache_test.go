package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

type fakeCacheInvalidator struct {
	deleted []struct {
		input string
		dim   int
	}
	flushCount int
	flushN     int64
	err        error
}

func (f *fakeCacheInvalidator) Delete(ctx context.Context, input string, dim int) error {
	if f.err != nil {
		return f.err
	}
	f.deleted = append(f.deleted, struct {
		input string
		dim   int
	}{input: input, dim: dim})
	return nil
}

func (f *fakeCacheInvalidator) Flush(ctx context.Context) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.flushCount++
	return f.flushN, nil
}

func serveCacheRequest(handler *CacheHandler, path, body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/cache/flush", handler.Flush)
	r.POST("/v1/cache/delete", handler.Delete)

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestCacheHandlerFlushReportsDeletedCount(t *testing.T) {
	invalidator := &fakeCacheInvalidator{flushN: 7}
	w := serveCacheRequest(NewCacheHandler(invalidator), "/v1/cache/flush", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if invalidator.flushCount != 1 {
		t.Fatalf("flushCount = %d, want 1", invalidator.flushCount)
	}
	var resp struct {
		Flushed bool  `json:"flushed"`
		Deleted int64 `json:"deleted"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Flushed || resp.Deleted != 7 {
		t.Fatalf("response = %+v, want flushed=true deleted=7", resp)
	}
}

func TestCacheHandlerDeleteAcceptsStringAndArrayInput(t *testing.T) {
	invalidator := &fakeCacheInvalidator{}
	body := `{"input":["first","second"],"dimensions":512}`
	w := serveCacheRequest(NewCacheHandler(invalidator), "/v1/cache/delete", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if len(invalidator.deleted) != 2 {
		t.Fatalf("deleted = %d, want 2", len(invalidator.deleted))
	}
	if invalidator.deleted[0].input != "first" || invalidator.deleted[0].dim != 512 {
		t.Fatalf("first delete = %+v", invalidator.deleted[0])
	}
	if invalidator.deleted[1].input != "second" || invalidator.deleted[1].dim != 512 {
		t.Fatalf("second delete = %+v", invalidator.deleted[1])
	}
}

func TestCacheHandlerDeleteDefaultsDimensionsTo1024(t *testing.T) {
	invalidator := &fakeCacheInvalidator{}
	w := serveCacheRequest(NewCacheHandler(invalidator), "/v1/cache/delete", `{"input":"hello"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if got := invalidator.deleted[0].dim; got != 1024 {
		t.Fatalf("dim = %d, want 1024", got)
	}
}

func TestCacheHandlerDeleteRejectsMalformedInput(t *testing.T) {
	w := serveCacheRequest(NewCacheHandler(&fakeCacheInvalidator{}), "/v1/cache/delete", `{"input":[123]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestCacheHandlerMapsInvalidatorErrors(t *testing.T) {
	w := serveCacheRequest(NewCacheHandler(&fakeCacheInvalidator{err: errors.New("boom")}), "/v1/cache/flush", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
	}
}

func TestCacheHandlerFlushNotifiesObserver(t *testing.T) {
	var outcomes []bool
	h := NewCacheHandler(&fakeCacheInvalidator{flushN: 4})
	h.SetOnFlush(func(succeeded bool) { outcomes = append(outcomes, succeeded) })

	if w := serveCacheRequest(h, "/v1/cache/flush", ""); w.Code != http.StatusOK {
		t.Fatalf("success flush status = %d, want 200", w.Code)
	}

	errH := NewCacheHandler(&fakeCacheInvalidator{err: errors.New("valkey down")})
	errH.SetOnFlush(func(succeeded bool) { outcomes = append(outcomes, succeeded) })
	if w := serveCacheRequest(errH, "/v1/cache/flush", ""); w.Code != http.StatusInternalServerError {
		t.Fatalf("error flush status = %d, want 500", w.Code)
	}

	if len(outcomes) != 2 || !outcomes[0] || outcomes[1] {
		t.Fatalf("flush observer outcomes = %v, want [true false]", outcomes)
	}
}

func TestCacheHandlerDeletePreservesExactSingleWhitespaceAndEnforcesLimits(t *testing.T) {
	invalidator := &fakeCacheInvalidator{}
	w := serveCacheRequest(NewCacheHandler(invalidator), "/v1/cache/delete", `{"input":" hello\n"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if len(invalidator.deleted) != 1 || invalidator.deleted[0].input != " hello\n" {
		t.Fatalf("deleted = %+v, want exact untrimmed single input", invalidator.deleted)
	}

	for _, body := range []string{`{"input":"   "}`, `{"input":["   "]}`} {
		if w := serveCacheRequest(NewCacheHandler(&fakeCacheInvalidator{}), "/v1/cache/delete", body); w.Code != http.StatusBadRequest {
			t.Fatalf("body=%s status = %d, want 400", body, w.Code)
		}
	}

	if w := serveCacheRequest(NewCacheHandler(&fakeCacheInvalidator{}), "/v1/cache/delete", `{"input":"ok","dimensions":256}`); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid dims status = %d, want 400", w.Code)
	}

	tooMany := make([]string, MaxEmbeddingsBatchSize+1)
	for i := range tooMany {
		tooMany[i] = "x"
	}
	rawTooMany, _ := json.Marshal(map[string]any{"input": tooMany})
	if w := serveCacheRequest(NewCacheHandler(&fakeCacheInvalidator{}), "/v1/cache/delete", string(rawTooMany)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized delete batch status = %d, want 413; body=%s", w.Code, w.Body.String())
	}

	if w := serveCacheRequest(NewCacheHandler(&fakeCacheInvalidator{err: errors.New("valkey down")}), "/v1/cache/delete", `{"input":"ok"}`); w.Code != http.StatusInternalServerError {
		t.Fatalf("delete backend error status = %d, want 500", w.Code)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/cache/delete", func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8)
		NewCacheHandler(&fakeCacheInvalidator{}).Delete(c)
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/cache/delete", strings.NewReader(`{"input":"this-exceeds-eight-bytes"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("max bytes status = %d, want 413; body=%s", rec.Code, rec.Body.String())
	}
}

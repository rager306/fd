package handlers

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fd-api/queue"

	"github.com/gin-gonic/gin"
)

func TestStandaloneHandlersEnforceUnifiedEmbeddingsValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	embedHandler := NewEmbeddingsHandler(nil, nil, "test-model", logger)
	store := queue.NewResultStoreWithLimits(queue.DefaultResultMaxBytes, queue.DefaultResultMaxEntries)
	t.Cleanup(func() { _ = store.Close() })
	items := make(chan queue.Item, 4)
	queueHandler := NewQueueHandler(store, items, "test-model", logger)

	r := gin.New()
	// Mount both handlers directly without middleware.ValidateEmbeddingsRequest
	// to verify standalone callers share identical validation & body limits.
	r.POST("/v1/embeddings", embedHandler.CreateEmbedding)
	r.POST("/v1/queue", queueHandler.Submit)

	endpoints := []string{"/v1/embeddings", "/v1/queue"}
	for _, endpoint := range endpoints {
		t.Run(endpoint+"/aggregate_total_chars_413", func(t *testing.T) {
			body := `{"input":"` + strings.Repeat("a", MaxTotalInputChars+1) + `"}`
			req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			assertValidationErrorEnvelope(t, w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "input")
		})

		t.Run(endpoint+"/wrong_type_400_no_go_leak", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"input":[123]}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			assertValidationErrorEnvelope(t, w, http.StatusBadRequest, CodeInputRequired, "input")
			if strings.Contains(w.Body.String(), "cannot unmarshal") {
				t.Fatalf("response leaked Go unmarshal internals: %s", w.Body.String())
			}
		})

		t.Run(endpoint+"/invalid_dimensions_400", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"input":"hello","dimensions":256}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			assertValidationErrorEnvelope(t, w, http.StatusBadRequest, CodeDimensionsInvalid, "dimensions")
		})

		t.Run(endpoint+"/oversized_user_413", func(t *testing.T) {
			body := `{"input":"hello","user":"` + strings.Repeat("u", MaxUserIDChars+1) + `"}`
			req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			assertValidationErrorEnvelope(t, w, http.StatusRequestEntityTooLarge, CodeInputTooLong, "user")
		})

		t.Run(endpoint+"/declared_oversize_413", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"input":"hello"}`))
			req.ContentLength = MaxRequestBodyBytes + 1
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			assertValidationErrorEnvelope(t, w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "")
		})

		t.Run(endpoint+"/chunked_max_bytes_413", func(t *testing.T) {
			oversize := MaxRequestBodyBytes + 1024
			body := io.MultiReader(
				strings.NewReader(`{"input":"`),
				io.LimitReader(bytes.NewReader(bytes.Repeat([]byte("x"), oversize)), int64(oversize)),
				strings.NewReader(`"}`),
			)
			req := httptest.NewRequest(http.MethodPost, endpoint, body)
			req.ContentLength = -1
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			assertValidationErrorEnvelope(t, w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "")
		})
	}
}

func assertValidationErrorEnvelope(t *testing.T, w *httptest.ResponseRecorder, wantStatus int, wantCode, wantParam string) {
	t.Helper()
	if w.Code != wantStatus {
		t.Fatalf("HTTP = %d, want %d; body=%s", w.Code, wantStatus, w.Body.String())
	}
	var resp ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal error envelope: %v; body=%s", err, w.Body.String())
	}
	if resp.Error.Code != wantCode {
		t.Fatalf("error.code = %q, want %q", resp.Error.Code, wantCode)
	}
	if resp.Error.Param != wantParam {
		t.Fatalf("error.param = %q, want %q", resp.Error.Param, wantParam)
	}
	if resp.Error.Type != TypeInvalidRequest {
		t.Fatalf("error.type = %q, want %q", resp.Error.Type, TypeInvalidRequest)
	}
}

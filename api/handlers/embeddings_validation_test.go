package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

func TestHandleEmbeddingsBindErrorClassifiesFieldAndRootTypes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/embeddings", func(c *gin.Context) {
		if _, ok := BindAndValidateEmbeddingsRequest(c); !ok {
			return
		}
		c.Status(http.StatusOK)
	})
	batchHandler := NewBatchHandler(nil, nil, "test-model", slog.New(slog.NewTextHandler(io.Discard, nil)))
	v1BatchHandler := NewV1BatchHandler(nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.POST("/embeddings/batch", batchHandler.CreateBatchEmbeddings)
	r.POST("/v1/batch", v1BatchHandler.CreateBatch)

	cases := []struct {
		name      string
		path      string
		body      string
		wantCode  string
		wantParam string
	}{
		{name: "non_object_root", path: "/v1/embeddings", body: `[]`, wantCode: CodeInvalidJSON, wantParam: ""},
		{name: "dimensions_string", path: "/v1/embeddings", body: `{"input":"hi","dimensions":"1024"}`, wantCode: CodeDimensionsInvalid, wantParam: "dimensions"},
		{name: "encoding_format_number", path: "/v1/embeddings", body: `{"input":"hi","encoding_format":123}`, wantCode: CodeEncodingInvalid, wantParam: "encoding_format"},
		{name: "priority_number", path: "/v1/embeddings", body: `{"input":"hi","priority":1}`, wantCode: CodePriorityInvalid, wantParam: "priority"},
		{name: "user_number", path: "/v1/embeddings", body: `{"input":"hi","user":123}`, wantCode: CodeInvalidJSON, wantParam: "user"},
		{name: "model_number", path: "/v1/embeddings", body: `{"input":"hi","model":42}`, wantCode: CodeInvalidJSON, wantParam: "model"},
		{name: "legacy_batch_type_mismatch", path: "/embeddings/batch", body: `{"inputs":"not-array"}`, wantCode: CodeInvalidJSON, wantParam: ""},
		{name: "v1_batch_type_mismatch", path: "/v1/batch", body: `{"batches":"not-array"}`, wantCode: CodeInvalidJSON, wantParam: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			assertValidationErrorEnvelope(t, w, http.StatusBadRequest, tc.wantCode, tc.wantParam)
			if strings.Contains(w.Body.String(), "cannot unmarshal") || strings.Contains(w.Body.String(), "rawRequest") || strings.Contains(w.Body.String(), "BatchEmbeddingsRequest") || strings.Contains(w.Body.String(), "v1BatchRequest") {
				t.Fatalf("response leaked Go struct details: %s", w.Body.String())
			}
		})
	}
}

func TestValidateEmbeddingsInputLengthsCountsRunes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// "я" is 2 UTF-8 bytes, so MaxTotalInputChars Cyrillic runes exceed MaxTotalInputChars bytes.
	exact := strings.Repeat("я", MaxTotalInputChars)
	half := strings.Repeat("я", MaxTotalInputChars/2)

	t.Run("accepts_aggregate_cyrillic_at_rune_limit", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		if !validateEmbeddingsInputLengths(c, []string{half, half}) {
			t.Fatalf("expected %d Cyrillic runes (%d bytes) to be accepted; status=%d body=%s",
				MaxTotalInputChars, len(half)*2, w.Code, w.Body.String())
		}
	})

	t.Run("rejects_aggregate_cyrillic_above_rune_limit", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		if validateEmbeddingsInputLengths(c, []string{exact, "я"}) {
			t.Fatalf("expected %d Cyrillic runes to be rejected", MaxTotalInputChars+1)
		}
		assertValidationErrorEnvelope(t, w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "input")
		wantCount := fmt.Sprintf("%d chars", MaxTotalInputChars+1)
		if !strings.Contains(w.Body.String(), wantCount) {
			t.Fatalf("error message should report rune count %q, got %s", wantCount, w.Body.String())
		}
	})

	t.Run("handler_accepts_cyrillic_over_byte_limit", func(t *testing.T) {
		r := gin.New()
		r.POST("/v1/embeddings", func(c *gin.Context) {
			if _, ok := BindAndValidateEmbeddingsRequest(c); !ok {
				return
			}
			c.Status(http.StatusOK)
		})
		body := `{"input":"` + exact + `"}`
		req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("HTTP = %d, want 200; body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("user_limit_remains_bytes", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		user := strings.Repeat("я", MaxUserIDChars/2+1) // > MaxUserIDChars bytes, < MaxUserIDChars runes
		if validateEmbeddingsUser(c, &user) {
			t.Fatalf("expected user with %d bytes (%d Cyrillic runes) to be rejected", len(user), MaxUserIDChars/2+1)
		}
		assertValidationErrorEnvelope(t, w, http.StatusRequestEntityTooLarge, CodeInputTooLong, "user")
	})
}

func TestLegacyBatchInputLengthCountsRunes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("accepts_2048_cyrillic_runes", func(t *testing.T) {
		embedder := &mockEmbedder{embedFunc: func(_ context.Context, texts []string) ([][]float32, error) {
			return [][]float32{deterministicTestVector(texts[0])}, nil
		}}
		r := gin.New()
		r.POST("/embeddings/batch", NewBatchHandler(embedder, &mockEmbeddingCache{}, "test-model", testLogger()).CreateBatchEmbeddings)

		body, err := json.Marshal(gin.H{"inputs": []string{strings.Repeat("я", maxBatchInputChars)}})
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		w := postJSON(r, "/embeddings/batch", string(body))
		if w.Code != http.StatusOK {
			t.Fatalf("HTTP = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		if embedder.calls != 1 {
			t.Fatalf("embedder calls = %d, want 1", embedder.calls)
		}
	})

	t.Run("rejects_2049_cyrillic_runes", func(t *testing.T) {
		embedder := &mockEmbedder{embedFunc: func(context.Context, []string) ([][]float32, error) {
			t.Fatal("embedder should not be called for invalid input")
			return nil, nil
		}}
		r := gin.New()
		r.POST("/embeddings/batch", NewBatchHandler(embedder, &mockEmbeddingCache{}, "test-model", testLogger()).CreateBatchEmbeddings)

		body, err := json.Marshal(gin.H{"inputs": []string{"ok", strings.Repeat("я", maxBatchInputChars+1)}})
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		w := postJSON(r, "/embeddings/batch", string(body))
		assertValidationErrorEnvelope(t, w, http.StatusRequestEntityTooLarge, CodeInputTooLong, "inputs[1]")
		if embedder.calls != 0 {
			t.Fatalf("embedder calls = %d, want 0", embedder.calls)
		}
	})
}

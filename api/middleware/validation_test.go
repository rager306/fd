package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fd-api/embed"
	"fd-api/handlers"

	"github.com/gin-gonic/gin"
)

const (
	paramInput          = "input"
	testV1BatchPath     = "/v1/batch"
	testLegacyBatchPath = "/embeddings/batch"
	testCacheDeletePath = "/v1/cache/delete"
	testNonObjectJSON   = `[1,2,3]`
)

func TestLimitRequestBodyRejectsDeclaredOversizeBeforeDownstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	downstreamCalled := false
	r := gin.New()
	r.POST("/batch", LimitRequestBody(), func(c *gin.Context) {
		downstreamCalled = true
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/batch", strings.NewReader(`{"inputs":["ok"]}`))
	req.ContentLength = handlers.MaxRequestBodyBytes + 1
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	assertCode(t, w, handlers.CodePayloadTooLarge, http.StatusRequestEntityTooLarge, "")
	if downstreamCalled {
		t.Fatal("downstream handler should not be called for oversized request")
	}
}

// runMiddleware runs a single request through the validation middleware
// and returns the recorder. The middleware is wired to a downstream
// handler that simply stores the validated request in the context for
// later inspection (so we can assert both the error path AND the happy
// path delivers the parsed request to downstream handlers).
func runMiddleware(t *testing.T, body string, contentLen int64) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bodyReader)
	if contentLen > 0 {
		req.ContentLength = contentLen
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	c.Request = req // gin v1.12 CreateTestContext does NOT set c.Request
	ValidateEmbeddingsRequest()(c)
	// If middleware did NOT abort, simulate the downstream handler.
	if !c.IsAborted() {
		validated, ok := c.Get(handlers.ContextKeyValidatedRequest)
		if !ok {
			t.Fatal("middleware passed but ContextKeyValidatedRequest not set")
		}
		_ = validated.(*embed.EmbeddingsRequest)
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
	return w
}

func TestValidationHappyPathFloat(t *testing.T) {
	body := `{"input":["hello","world"],"dimensions":1024}`
	w := runMiddleware(t, body, int64(len(body)))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestValidationHappyPathBase64(t *testing.T) {
	body := `{"input":["hello"],"encoding_format":"base64"}`
	w := runMiddleware(t, body, int64(len(body)))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestValidationHappyPathPriorityAndUser(t *testing.T) {
	body := `{"input":["hello"],"priority":"high","user":"caller-123"}`
	w := runMiddleware(t, body, int64(len(body)))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestValidationEmptyInput(t *testing.T) {
	body := `{"input":[]}`
	w := runMiddleware(t, body, int64(len(body)))
	assertCode(t, w, handlers.CodeInputRequired, http.StatusBadRequest, "input")
}

func TestValidationMissingInput(t *testing.T) {
	// {} — input field absent
	w := runMiddleware(t, `{}`, 2)
	assertCode(t, w, handlers.CodeInputRequired, http.StatusBadRequest, "input")
}

func TestValidationBatchTooLarge(t *testing.T) {
	// 129 > maxBatchSize=128 (raised June 2026 to better match OpenAI v1 behavior;
	// TEI sub-batches of 32 are handled in the handler).
	inputs := make([]string, 129)
	for i := range inputs {
		inputs[i] = "x"
	}
	body, _ := json.Marshal(gin.H{paramInput: inputs})
	w := runMiddleware(t, string(body), int64(len(body)))
	assertCode(t, w, handlers.CodeBatchTooLarge, http.StatusRequestEntityTooLarge, paramInput)
}

func TestValidationBatchAt128Boundary(t *testing.T) {
	// 128 == maxBatchSize, should pass validation (TEI chunking handles).
	inputs := make([]string, 128)
	for i := range inputs {
		inputs[i] = "x"
	}
	body, _ := json.Marshal(gin.H{"input": inputs})
	w := runMiddleware(t, string(body), int64(len(body)))
	if w.Code != http.StatusOK {
		t.Errorf("batch=128 should pass; got status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestValidationDoesNotGuessTokenCountFromCharacters(t *testing.T) {
	// Per-input admission is token-based and belongs to the backend tokenizer.
	// A 2049-character multilingual input must not be rejected by a fake
	// 4-chars/token heuristic in middleware.
	longText := strings.Repeat("я", 2049)
	body, _ := json.Marshal(gin.H{"input": []string{longText}})
	w := runMiddleware(t, string(body), int64(len(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("token-agnostic middleware rejected input: status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestValidationDimensionsInvalid(t *testing.T) {
	body := `{"input":["x"],"dimensions":99999}`
	w := runMiddleware(t, body, int64(len(body)))
	assertCode(t, w, handlers.CodeDimensionsInvalid, http.StatusBadRequest, "dimensions")
}

func TestValidationDimensions512(t *testing.T) {
	body := `{"input":["x"],"dimensions":512}`
	w := runMiddleware(t, body, int64(len(body)))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestValidationDimensions1024(t *testing.T) {
	body := `{"input":["x"],"dimensions":1024}`
	w := runMiddleware(t, body, int64(len(body)))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestValidationDimensionsMissing(t *testing.T) {
	body := `{"input":["x"]}` // no dimensions → default 1024 in handler
	w := runMiddleware(t, body, int64(len(body)))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestValidationEncodingFormatFloat(t *testing.T) {
	body := `{"input":["x"],"encoding_format":"float"}`
	w := runMiddleware(t, body, int64(len(body)))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
}

func TestValidationEncodingFormatBase64(t *testing.T) {
	body := `{"input":["x"],"encoding_format":"base64"}`
	w := runMiddleware(t, body, int64(len(body)))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
}

func TestValidationEncodingFormatInvalid(t *testing.T) {
	body := `{"input":["x"],"encoding_format":"hex"}`
	w := runMiddleware(t, body, int64(len(body)))
	assertCode(t, w, handlers.CodeEncodingInvalid, http.StatusBadRequest, "encoding_format")
}

func TestValidationPriorityInvalid(t *testing.T) {
	body := `{"input":["x"],"priority":"urgent"}`
	w := runMiddleware(t, body, int64(len(body)))
	assertCode(t, w, handlers.CodePriorityInvalid, http.StatusBadRequest, "priority")
}

func TestValidationInvalidJSONMalformed(t *testing.T) {
	body := `{bad json`
	w := runMiddleware(t, body, int64(len(body)))
	assertCode(t, w, handlers.CodeInvalidJSON, http.StatusBadRequest, "")
}

func TestValidationInvalidJSONNonString(t *testing.T) {
	// input:[123] — array element must be string. Direct array dispatch returns
	// a *json.UnmarshalTypeError with Value="number", mapped by handleBindError
	// to a clean 400 input_required envelope without leaking Go internals.
	body := `{"input":[123]}`
	w := runMiddleware(t, body, int64(len(body)))
	assertCode(t, w, handlers.CodeInputRequired, http.StatusBadRequest, paramInput)
	var resp handlers.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal envelope: %v; body=%s", err, w.Body.String())
	}
	if resp.Error.Message != "input must be an array of strings, got number" {
		t.Fatalf("message = %q, want %q", resp.Error.Message, "input must be an array of strings, got number")
	}
	if strings.Contains(resp.Error.Message, "input[") {
		t.Fatalf("message should not contain malformed input[ prefix: %q", resp.Error.Message)
	}

	// Body must NOT contain the leaky "json: cannot unmarshal" string.
	if strings.Contains(w.Body.String(), "json: cannot unmarshal") {
		t.Errorf("body leaks Go internals: %s", w.Body.String())
	}
}

func TestValidationNullInput(t *testing.T) {
	for _, body := range []string{`{"input":null}`, `{"input":  null  }`} {
		w := runMiddleware(t, body, int64(len(body)))
		assertCode(t, w, handlers.CodeInputRequired, http.StatusBadRequest, paramInput)
	}
}

func TestValidationNonStringInputTypes(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantMsg string
	}{
		{
			name:    "number_input",
			body:    `{"input":123}`,
			wantMsg: "input must be an array of strings, got number",
		},
		{
			name:    "object_input",
			body:    `{"input":{}}`,
			wantMsg: "input must be an array of strings, got object",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := runMiddleware(t, tc.body, int64(len(tc.body)))
			assertCode(t, w, handlers.CodeInputRequired, http.StatusBadRequest, paramInput)
			var resp handlers.ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal envelope: %v; body=%s", err, w.Body.String())
			}
			if resp.Error.Message != tc.wantMsg {
				t.Fatalf("message = %q, want %q", resp.Error.Message, tc.wantMsg)
			}
			if strings.Contains(w.Body.String(), "json: cannot unmarshal") {
				t.Errorf("body leaks Go internals: %s", w.Body.String())
			}
		})
	}
}

func TestValidationPayloadTooLarge(t *testing.T) {
	// Construct a body whose declared Content-Length exceeds the 10MB cap.
	// http.MaxBytesReader rejects reads past the limit; the subsequent
	// ShouldBindJSON returns *http.MaxBytesError which we map to
	// payload_too_large. We pass an explicitly huge Content-Length and a
	// truncated reader so the error is deterministic.
	big := bytes.Repeat([]byte("x"), 100) // actual body is small
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(big))
	req.ContentLength = int64(handlers.MaxRequestBodyBytes + 1) // declared as oversized
	req.Header.Set("Content-Type", "application/json")
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	ValidateEmbeddingsRequest()(c)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413; body=%s", w.Code, w.Body.String())
	}
}

type repeatingByteReader struct {
	prefix    []byte
	suffix    []byte
	fillByte  byte
	fillRem   int
	prefixOff int
	suffixOff int
}

func (r *repeatingByteReader) Read(p []byte) (int, error) {
	if r.prefixOff < len(r.prefix) {
		n := copy(p, r.prefix[r.prefixOff:])
		r.prefixOff += n
		return n, nil
	}
	if r.fillRem > 0 {
		n := min(len(p), r.fillRem)
		for i := 0; i < n; i++ {
			p[i] = r.fillByte
		}
		r.fillRem -= n
		return n, nil
	}
	if r.suffixOff < len(r.suffix) {
		n := copy(p, r.suffix[r.suffixOff:])
		r.suffixOff += n
		return n, nil
	}
	return 0, io.EOF
}

func TestValidationChunkedOversizePayloadReturns413(t *testing.T) {
	// Stream >10 MiB with ContentLength = -1 (chunked transfer) so the
	// Content-Length fast-path is bypassed and http.MaxBytesReader must
	// trigger *http.MaxBytesError inside ShouldBindJSON under both stdlib
	// and -tags=go_json builds.
	body := &repeatingByteReader{
		prefix:   []byte(`{"input":"`),
		fillByte: 'a',
		fillRem:  handlers.MaxRequestBodyBytes + 1024,
		suffix:   []byte(`"}`),
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", body)
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	ValidateEmbeddingsRequest()(c)

	assertCode(t, w, handlers.CodePayloadTooLarge, http.StatusRequestEntityTooLarge, "")
}

func TestValidationMalformedAndWrongTypedJSONEnvelopes(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "non_object_array",
			body: testNonObjectJSON,
		},
		{
			name: "wrong_typed_dimensions",
			body: `{"input":"ok","dimensions":"bad"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := runMiddleware(t, tc.body, int64(len(tc.body)))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
			}
			var resp handlers.ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal error envelope: %v; body=%s", err, w.Body.String())
			}
			if resp.Error.Type != handlers.TypeInvalidRequest {
				t.Errorf("error.type = %q, want %q", resp.Error.Type, handlers.TypeInvalidRequest)
			}
			if resp.Error.Code == "" || resp.Error.Message == "" {
				t.Errorf("error envelope missing code/message: %+v", resp.Error)
			}
			raw := w.Body.String()
			for _, leak := range []string{"cannot unmarshal", "Go struct", "EmbeddingsRequest"} {
				if strings.Contains(raw, leak) {
					t.Errorf("response leaks Go internals (%q): %s", leak, raw)
				}
			}
		})
	}
}

func TestBatchHandlersChunkedOversizeAndBindErrorEnvelopes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := gin.New()
	v1Batch := handlers.NewV1BatchHandler(nil, nil, logger)
	legacyBatch := handlers.NewBatchHandler(nil, nil, "test-model", logger)
	r.POST(testV1BatchPath, LimitRequestBody(), v1Batch.CreateBatch)
	r.POST(testLegacyBatchPath, LimitRequestBody(), legacyBatch.CreateBatchEmbeddings)

	chunkedCases := []struct {
		name   string
		path   string
		prefix string
		suffix string
	}{
		{
			name:   "v1_batch_chunked_oversize",
			path:   testV1BatchPath,
			prefix: `{"batches":[["`,
			suffix: `"]]}`,
		},
		{
			name:   "legacy_batch_chunked_oversize",
			path:   testLegacyBatchPath,
			prefix: `{"inputs":["`,
			suffix: `"]}`,
		},
	}
	for _, tc := range chunkedCases {
		t.Run(tc.name, func(t *testing.T) {
			body := &repeatingByteReader{
				prefix:   []byte(tc.prefix),
				fillByte: 'a',
				fillRem:  handlers.MaxRequestBodyBytes + 1024,
				suffix:   []byte(tc.suffix),
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, body)
			req.ContentLength = -1
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			assertCode(t, w, handlers.CodePayloadTooLarge, http.StatusRequestEntityTooLarge, "")
		})
	}

	malformedCases := []struct {
		name string
		path string
		body string
	}{
		{name: "v1_batch_non_object", path: testV1BatchPath, body: testNonObjectJSON},
		{name: "v1_batch_wrong_type", path: testV1BatchPath, body: `{"batches":"not-an-array"}`},
		{name: "legacy_batch_non_object", path: testLegacyBatchPath, body: testNonObjectJSON},
		{name: "legacy_batch_wrong_type", path: testLegacyBatchPath, body: `{"inputs":"not-an-array"}`},
	}
	for _, tc := range malformedCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			assertCode(t, w, handlers.CodeInvalidJSON, http.StatusBadRequest, "")
		})
	}
}

func TestCacheDeleteChunkedOversizeAndBindErrorEnvelopes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cacheHandler := handlers.NewCacheHandler(nil)
	r.POST(testCacheDeletePath, LimitRequestBody(), cacheHandler.Delete)

	t.Run("declared_oversize", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, testCacheDeletePath, strings.NewReader(`{"input":"ok"}`))
		req.ContentLength = handlers.MaxRequestBodyBytes + 1
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assertCode(t, w, handlers.CodePayloadTooLarge, http.StatusRequestEntityTooLarge, "")
	})

	t.Run("chunked_oversize", func(t *testing.T) {
		body := &repeatingByteReader{
			prefix:   []byte(`{"input":"`),
			fillByte: 'a',
			fillRem:  handlers.MaxRequestBodyBytes + 1024,
			suffix:   []byte(`"}`),
		}
		req := httptest.NewRequest(http.MethodPost, testCacheDeletePath, body)
		req.ContentLength = -1
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assertCode(t, w, handlers.CodePayloadTooLarge, http.StatusRequestEntityTooLarge, "")
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "non_object", body: testNonObjectJSON},
		{name: "wrong_type_dimensions", body: `{"input":"ok","dimensions":"bad"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, testCacheDeletePath, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			assertCode(t, w, handlers.CodeInvalidJSON, http.StatusBadRequest, "")
		})
	}
}

// assertCode verifies the response carries the expected OpenAI error envelope.
func assertCode(t *testing.T, w *httptest.ResponseRecorder, wantCode string, wantStatus int, wantParam string) {
	t.Helper()
	if w.Code != wantStatus {
		t.Errorf("HTTP = %d, want %d; body=%s", w.Code, wantStatus, w.Body.String())
		return
	}
	var resp handlers.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal envelope: %v; body=%s", err, w.Body.String())
	}
	if resp.Error.Code != wantCode {
		t.Errorf("error.code = %q, want %q", resp.Error.Code, wantCode)
	}
	if resp.Error.Param != wantParam {
		t.Errorf("error.param = %q, want %q", resp.Error.Param, wantParam)
	}
	// Sanity: type must be invalid_request_error for 4xx envelopes
	if wantStatus >= 400 && wantStatus < 500 && resp.Error.Type != handlers.TypeInvalidRequest {
		t.Errorf("error.type = %q, want %q", resp.Error.Type, handlers.TypeInvalidRequest)
	}
}

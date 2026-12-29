package middleware

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"fd-api/buildinfo"
	"fd-api/handlers"
	"fd-api/internal/reqctx"

	"github.com/gin-gonic/gin"
)

const headersTestModelID = "deepvk/USER-bge-m3"

func TestHeadersMiddlewareSetsServerAndConnection(t *testing.T) {
	w := serveHeadersRequest(t, "", http.MethodGet, "/ok", "", nil)

	if got := w.Header().Get("Server"); got != "fd/2.0.0" {
		t.Fatalf("Server = %q, want fd/2.0.0", got)
	}
	if got := w.Header().Get("Connection"); got != "keep-alive" {
		t.Fatalf("Connection = %q, want keep-alive", got)
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
}

func TestHeadersMiddlewareEchoesRequestID(t *testing.T) {
	w := serveHeadersRequest(t, "caller-request-id", http.MethodGet, "/ok", "", nil)

	if got := w.Header().Get(HeaderRequestID); got != "caller-request-id" {
		t.Fatalf("X-Request-Id = %q, want caller-request-id", got)
	}
}

func TestHeadersMiddlewareGeneratesRequestID(t *testing.T) {
	w := serveHeadersRequest(t, "", http.MethodGet, "/ok", "", nil)
	requestID := w.Header().Get(HeaderRequestID)
	if requestID == "" {
		t.Fatal("X-Request-Id should be generated")
	}
	pattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !pattern.MatchString(requestID) {
		t.Fatalf("X-Request-Id = %q, want UUIDv4 shape", requestID)
	}
}

func TestHeadersMiddlewareSetsEmbeddingModelAndDimensions(t *testing.T) {
	w := serveHeadersRequest(t, "", http.MethodPost, "/v1/embeddings", `{"model":"test","input":"hello","dimensions":512}`, nil)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if got := w.Header().Get(HeaderModelID); got != headersTestModelID {
		t.Fatalf("X-Model-Id = %q, want %q", got, headersTestModelID)
	}
	if got := w.Header().Get(HeaderDimensions); got != "512" {
		t.Fatalf("X-Dimensions = %q, want 512", got)
	}
}

func TestHeadersMiddlewareSetsDefaultEmbeddingDimensions(t *testing.T) {
	w := serveHeadersRequest(t, "", http.MethodPost, "/v1/embeddings", `{"model":"test","input":"hello"}`, nil)

	if got := w.Header().Get(HeaderDimensions); got != "1024" {
		t.Fatalf("X-Dimensions = %q, want 1024", got)
	}
}

func TestHeadersMiddlewarePreservesRetryAfterOn503(t *testing.T) {
	w := serveHeadersRequest(t, "", http.MethodGet, "/unready", "", func(c *gin.Context) {
		handlers.WriteErrorWithRetryAfter(c, handlers.CodeModelNotLoaded, "", "warming up", "5")
	})

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusServiceUnavailable, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("Retry-After = %q, want 5", got)
	}
	if got := w.Header().Get(HeaderRequestID); got == "" {
		t.Fatal("X-Request-Id should be present on error response")
	}
}

func TestHeadersMiddlewareUnwrapsForResponseControllerDeadlines(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(HeadersMiddleware(buildinfo.Info{Version: "2.0.0"}, headersTestModelID))
	var readErr, writeErr error
	r.GET("/deadline", func(c *gin.Context) {
		rc := http.NewResponseController(c.Writer)
		deadline := time.Now().Add(time.Minute)
		readErr = rc.SetReadDeadline(deadline)
		writeErr = rc.SetWriteDeadline(deadline)
		c.Status(http.StatusOK)
	})

	srv := httptest.NewServer(r)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/deadline")
	if err != nil {
		t.Fatalf("GET /deadline: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if readErr != nil || writeErr != nil {
		t.Fatalf("ResponseController deadlines failed through HeadersMiddleware: readErr=%v writeErr=%v", readErr, writeErr)
	}
}

func TestHeadersMiddlewareRejectsInvalidRequestIDsAndAttachesContext(t *testing.T) {
	uuidPattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	cases := []struct {
		name      string
		incoming  string
		wantExact string
	}{
		{name: "valid_simple", incoming: "abc", wantExact: "abc"},
		{name: "valid_caller_id", incoming: "caller-id", wantExact: "caller-id"},
		{name: "valid_punctuation", incoming: "req-123_abc:def.456", wantExact: "req-123_abc:def.456"},
		{name: "valid_uuid", incoming: "550e8400-e29b-41d4-a716-446655440000", wantExact: "550e8400-e29b-41d4-a716-446655440000"},
		{name: "valid_max_128", incoming: strings.Repeat("a", 128), wantExact: strings.Repeat("a", 128)},
		{name: "empty_generated", incoming: ""},
		{name: "oversize_129", incoming: strings.Repeat("a", 129)},
		{name: "crlf", incoming: "bad\r\nid"},
		{name: "nul_byte", incoming: "bad\x00id"},
		{name: "tab", incoming: "bad\tid"},
		{name: "space", incoming: "bad id"},
		{name: "del_char", incoming: "bad\x7fid"},
		{name: "non_ascii_cyrillic", incoming: "req-я"},
		{name: "non_ascii_emoji", incoming: "req-🚀"},
		{name: "slash", incoming: "bad/id"},
		{name: "angle_brackets", incoming: "bad<id>"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ctxID string
			w := serveHeadersRequest(t, tc.incoming, http.MethodGet, "/unready", "", func(c *gin.Context) {
				ctxID = reqctx.RequestIDFromContext(c.Request.Context())
				c.Status(http.StatusNoContent)
			})
			gotHeader := w.Header().Get(HeaderRequestID)
			assertRequestIDResult(t, tc.wantExact, gotHeader, ctxID, uuidPattern)
		})
	}
}

func assertRequestIDResult(t *testing.T, wantExact, gotHeader, ctxID string, uuidPattern *regexp.Regexp) {
	t.Helper()
	if ctxID != gotHeader {
		t.Fatalf("context request ID = %q, response header = %q, want equal", ctxID, gotHeader)
	}
	if wantExact != "" {
		if gotHeader != wantExact {
			t.Fatalf("X-Request-Id = %q, want %q", gotHeader, wantExact)
		}
		return
	}
	if !uuidPattern.MatchString(gotHeader) {
		t.Fatalf("X-Request-Id = %q, want generated UUIDv4", gotHeader)
	}
}

func serveHeadersRequest(t *testing.T, requestID, method, path, body string, customHandler gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(HeadersMiddleware(buildinfo.Info{Version: "2.0.0"}, headersTestModelID))
	r.GET("/ok", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	if customHandler == nil {
		customHandler = func(c *gin.Context) { c.Status(http.StatusNoContent) }
	}
	r.GET("/unready", customHandler)
	r.POST("/v1/embeddings", ValidateEmbeddingsRequest(), func(c *gin.Context) { c.Status(http.StatusOK) })

	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, http.NoBody)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if requestID != "" {
		req.Header.Set(HeaderRequestID, requestID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

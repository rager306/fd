package middleware

import (
	"bytes"
	"crypto/sha256"
	"net/http"

	"fd-api/handlers"

	"github.com/gin-gonic/gin"
)

const (
	headerETag         = handlers.HeaderETag
	headerIfNoneMatch  = handlers.HeaderIfNoneMatch
	headerCacheControl = handlers.HeaderCacheControl
	// private, not public: both cacheable paths (/v1/embeddings, /info) sit
	// behind API key auth and carry caller-specific data. `public` would let a
	// shared cache (proxy, CDN) store the response and serve it across callers.
	// The ETag still enables client-side revalidation.
	cacheControlValue = handlers.CacheControlPrivate

	maxBufferedETagBytes = 64 << 10
)

// CacheHeaders computes response-body ETags for cacheable fd v2 surfaces that
// did not already set a deterministic ETag before writing, while streaming
// pre-tagged or oversized responses directly without buffering.
func CacheHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isCacheHeaderPath(c.Request.URL.Path) {
			c.Next()
			return
		}

		original := c.Writer
		buffered := &cacheHeaderWriter{
			ResponseWriter: original,
			status:         http.StatusOK,
		}
		c.Writer = buffered
		defer func() { c.Writer = original }()
		c.Next()
		c.Writer = original

		if buffered.streaming {
			return
		}

		status := buffered.Status()
		body := buffered.body.Bytes()
		if status != http.StatusOK {
			original.WriteHeader(status)
			if len(body) > 0 && status != http.StatusNotModified {
				_, _ = original.Write(body)
			}
			return
		}

		etag := responseETag(body)
		original.Header().Set(headerETag, etag)
		original.Header().Set(headerCacheControl, cacheControlValue)
		if etagMatches(c.GetHeader(headerIfNoneMatch), etag) {
			original.WriteHeader(http.StatusNotModified)
			return
		}
		original.WriteHeader(status)
		if len(body) > 0 {
			_, _ = original.Write(body)
		}
	}
}

type cacheHeaderWriter struct {
	gin.ResponseWriter
	body        bytes.Buffer
	status      int
	streaming   bool
	wroteHeader bool
}

func (w *cacheHeaderWriter) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *cacheHeaderWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.status = code
	if w.streaming {
		w.ensureHeaderWritten()
	}
}

func (w *cacheHeaderWriter) WriteHeaderNow() {
	if !w.streaming && !w.shouldBypass() {
		return
	}
	w.streaming = true
	w.ensureHeaderWritten()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *cacheHeaderWriter) Write(data []byte) (int, error) {
	if w.prepareDirectWrite(len(data)) {
		return w.ResponseWriter.Write(data)
	}
	return w.body.Write(data)
}

func (w *cacheHeaderWriter) WriteString(data string) (int, error) {
	if w.prepareDirectWrite(len(data)) {
		return w.ResponseWriter.WriteString(data)
	}
	return w.body.WriteString(data)
}

func (w *cacheHeaderWriter) Flush() {
	if w.streaming {
		w.ResponseWriter.Flush()
	}
}

// Unwrap exposes the underlying gin.ResponseWriter for http.NewResponseController.
func (w *cacheHeaderWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *cacheHeaderWriter) prepareDirectWrite(incoming int) bool {
	if w.streaming {
		w.ensureHeaderWritten()
		return true
	}
	if w.shouldBypass() || w.body.Len()+incoming > maxBufferedETagBytes {
		w.startStreaming()
		return true
	}
	return false
}

func (w *cacheHeaderWriter) shouldBypass() bool {
	return w.Status() != http.StatusOK || w.Header().Get(headerETag) != ""
}

func (w *cacheHeaderWriter) startStreaming() {
	w.streaming = true
	if w.Status() == http.StatusOK && w.Header().Get(headerCacheControl) == "" {
		w.Header().Set(headerCacheControl, cacheControlValue)
	}
	w.ensureHeaderWritten()
	if w.body.Len() > 0 {
		_, _ = w.ResponseWriter.Write(w.body.Bytes())
		w.body.Reset()
	}
}

func (w *cacheHeaderWriter) ensureHeaderWritten() {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(w.Status())
	}
}

func isCacheHeaderPath(path string) bool {
	return path == "/v1/embeddings" || path == "/info"
}

func responseETag(body []byte) string {
	return handlers.FormatStrongETag(sha256.Sum256(body))
}

func etagMatches(ifNoneMatch, etag string) bool {
	return handlers.ETagMatches(ifNoneMatch, etag)
}

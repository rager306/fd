package middleware

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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

	// maxBufferedETagBytes bounds fallback response buffering (e.g. /info or
	// handlers that did not set a deterministic ETag before writing). Responses
	// exceeding this cap stream directly to the underlying ResponseWriter.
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
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *cacheHeaderWriter) WriteHeaderNow() {
	if !w.streaming && !w.shouldBypass() {
		return
	}
	w.streaming = true
	if !w.wroteHeader {
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(w.Status())
	}
	w.ResponseWriter.WriteHeaderNow()
}

func (w *cacheHeaderWriter) Write(data []byte) (int, error) {
	if w.streaming {
		return w.writeDirect(data)
	}
	if w.shouldBypass() {
		w.startStreaming(false)
		return w.writeDirect(data)
	}
	if w.body.Len()+len(data) > maxBufferedETagBytes {
		w.startStreaming(true)
		return w.writeDirect(data)
	}
	return w.body.Write(data)
}

func (w *cacheHeaderWriter) WriteString(data string) (int, error) {
	if w.streaming {
		w.ensureHeaderWritten()
		return w.ResponseWriter.WriteString(data)
	}
	if w.shouldBypass() {
		w.startStreaming(false)
		return w.ResponseWriter.WriteString(data)
	}
	if w.body.Len()+len(data) > maxBufferedETagBytes {
		w.startStreaming(true)
		return w.ResponseWriter.WriteString(data)
	}
	return w.body.WriteString(data)
}

func (w *cacheHeaderWriter) Flush() {
	if w.streaming {
		w.ResponseWriter.Flush()
	}
}

func (w *cacheHeaderWriter) shouldBypass() bool {
	return w.Status() != http.StatusOK || w.Header().Get(headerETag) != ""
}

func (w *cacheHeaderWriter) startStreaming(overflow bool) {
	w.streaming = true
	if overflow && w.Status() == http.StatusOK && w.Header().Get(headerCacheControl) == "" {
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

func (w *cacheHeaderWriter) writeDirect(data []byte) (int, error) {
	w.ensureHeaderWritten()
	return w.ResponseWriter.Write(data)
}

func isCacheHeaderPath(path string) bool {
	return path == "/v1/embeddings" || path == "/info"
}

func responseETag(body []byte) string {
	sum := sha256.Sum256(body)
	var dst [66]byte
	dst[0] = '"'
	hex.Encode(dst[1:], sum[:])
	dst[65] = '"'
	return string(dst[:])
}

func etagMatches(ifNoneMatch, etag string) bool {
	return handlers.ETagMatches(ifNoneMatch, etag)
}

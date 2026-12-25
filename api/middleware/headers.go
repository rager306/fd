package middleware

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"

	"fd-api/buildinfo"
	"fd-api/embed"
	"fd-api/handlers"
	"fd-api/internal/reqctx"

	"github.com/gin-gonic/gin"
)

const (
	// HeaderRequestID is the fd correlation-id response/request header.
	HeaderRequestID = "X-Request-Id"
	// HeaderModelID reports the authoritative embedding model id on responses.
	HeaderModelID = "X-Model-Id"
	// HeaderDimensions reports the embedding dimensionality used for a response.
	HeaderDimensions = "X-Dimensions"

	maxRequestIDLen = 128
)

type headerWriter struct {
	gin.ResponseWriter
	context *gin.Context
	modelID string
}

// HeadersMiddleware sets stable fd response headers and injects embedding
// metadata headers before the first response write.
func HeadersMiddleware(info buildinfo.Info, modelID string) gin.HandlerFunc {
	info = buildinfo.New(info)
	serverValue := "fd/" + info.Version
	return func(c *gin.Context) {
		requestID := c.GetHeader(HeaderRequestID)
		if !isValidRequestID(requestID) {
			requestID = newRequestID()
		}
		c.Request = c.Request.WithContext(reqctx.WithRequestID(c.Request.Context(), requestID))
		header := c.Writer.Header()
		header.Set("Server", serverValue)
		header.Set(HeaderRequestID, requestID)
		header.Set("Connection", "keep-alive")
		header.Set("X-Content-Type-Options", "nosniff")
		c.Writer = &headerWriter{ResponseWriter: c.Writer, context: c, modelID: modelID}
		c.Next()
	}
}

func (w *headerWriter) WriteHeader(code int) {
	w.setEmbeddingHeaders()
	w.ResponseWriter.WriteHeader(code)
}

func (w *headerWriter) WriteHeaderNow() {
	w.setEmbeddingHeaders()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *headerWriter) Write(data []byte) (int, error) {
	w.setEmbeddingHeaders()
	return w.ResponseWriter.Write(data)
}

func (w *headerWriter) WriteString(data string) (int, error) {
	w.setEmbeddingHeaders()
	return w.ResponseWriter.WriteString(data)
}

// Unwrap exposes the underlying gin.ResponseWriter so http.NewResponseController
// can reach the base net/http.ResponseWriter (e.g., SetReadDeadline/SetWriteDeadline).
func (w *headerWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *headerWriter) setEmbeddingHeaders() {
	if w.context.FullPath() != "/v1/embeddings" {
		return
	}
	value, ok := w.context.Get(handlers.ContextKeyValidatedRequest)
	if !ok {
		return
	}
	req, ok := value.(*embed.EmbeddingsRequest)
	if !ok {
		return
	}
	dimensions := 1024
	if req.Dimensions != nil {
		dimensions = *req.Dimensions
	}
	header := w.Header()
	header.Set(HeaderModelID, w.modelID)
	// Fast path for common dimensions to avoid strconv.Itoa heap allocation
	switch dimensions {
	case 1024:
		header.Set(HeaderDimensions, "1024")
	case 512:
		header.Set(HeaderDimensions, "512")
	default:
		header.Set(HeaderDimensions, strconv.Itoa(dimensions))
	}
}

func isValidRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for i := range len(id) {
		if !isRequestIDByte(id[i]) {
			return false
		}
	}
	return true
}

func isRequestIDByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == ':' || b == '-'
}

func newRequestID() string {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		panic("headers: crypto/rand unavailable: " + err.Error())
	}
	bytes[6] = (bytes[6] & 0x0f) | 0x40
	bytes[8] = (bytes[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(bytes[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

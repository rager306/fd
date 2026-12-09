package handlers

import (
	"context"
	"errors"
	"net/http"
	"time"

	"fd-api/embed"
	"fd-api/lifecycle"

	"github.com/gin-gonic/gin"
	"log/slog"
)

const (
	// HeaderCache reports whether /v1/embeddings used cache HIT or MISS.
	HeaderCache = "X-Cache"
	cacheHit    = "HIT"
	cacheMiss   = "MISS"
)

// EmbeddingCache is the cache surface used by the embeddings and batch handlers.
// GetIfPresent and GetManyIfPresent peek without triggering a model load, so a
// fully-cached batch can skip the TEI call entirely. Set and SetMany backfill
// the cache after a model call so future requests for the same text can hit
// cache. GetOrLoad remains for tests/back-compat.
type EmbeddingCache interface {
	GetIfPresent(ctx context.Context, key string, dim int) ([]float32, bool)
	GetManyIfPresent(ctx context.Context, keys []string, dim int) map[int][]float32
	Set(ctx context.Context, key string, dim int, emb []float32)
	SetMany(ctx context.Context, keys []string, dim int, embs [][]float32)
	GetOrLoad(ctx context.Context, key string, dim int, loader func(context.Context) ([]float32, error)) ([]float32, error)
}

// EmbeddingsHandler serves the OpenAI-compatible /v1/embeddings endpoint.
type EmbeddingsHandler struct {
	teiClient      embed.Embedder
	cache          EmbeddingCache
	modelID        string
	cacheNamespace string
	logger         *slog.Logger
}

// NewEmbeddingsHandler wires the embedder, cache, model ID, and logger used by
// the OpenAI-compatible /v1/embeddings endpoint.
func NewEmbeddingsHandler(teiClient embed.Embedder, c EmbeddingCache, modelID string, logger *slog.Logger) *EmbeddingsHandler {
	return &EmbeddingsHandler{
		teiClient: teiClient,
		cache:     c,
		modelID:   modelID,
		logger:    logger,
	}
}

// SetCacheNamespace binds the active L2 cache namespace into deterministic
// /v1/embeddings ETags so namespace or model revisions invalidate client caches.
// Must be called during startup before serving traffic.
func (h *EmbeddingsHandler) SetCacheNamespace(namespace string) {
	h.cacheNamespace = namespace
}

// CreateEmbedding serves POST /v1/embeddings.
//
// Validation (body size, JSON shape, input length, batch size, dimensions,
// encoding_format) is performed by middleware.ValidateEmbeddingsRequest
// and the parsed request is fetched from the gin context. This handler
// therefore only handles embedding generation and response shaping.
//
// All error envelopes go through handlers.WriteError (R-P0-18) so the
// wire shape is OpenAI-compatible and machine-readable.
func (h *EmbeddingsHandler) CreateEmbedding(c *gin.Context) {
	req, ok := ValidatedEmbeddingsRequest(c)
	if !ok {
		return
	}

	dims, encodingFormat := embeddingDefaults(req)
	etag := EmbeddingsETag(h.modelID, h.cacheNamespace, dims, encodingFormat, req.Input)
	if ETagMatches(c.GetHeader(HeaderIfNoneMatch), etag) {
		c.Header(HeaderETag, etag)
		c.Header(HeaderCacheControl, CacheControlPrivate)
		c.Status(http.StatusNotModified)
		c.Writer.WriteHeaderNow()
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	embeddings, promptTokens, cacheStatus, ok := h.embeddingsFromCacheOrModel(ctx, req.Input, dims, c)
	if !ok {
		return
	}
	c.Header(HeaderCache, cacheStatus)
	c.Header(HeaderETag, etag)
	c.Header(HeaderCacheControl, CacheControlPrivate)

	if state, ok := lifecycle.FromContext(c.Request.Context()); ok {
		state.MarkInferenceSuccess()
	}
	c.JSON(http.StatusOK, buildEmbeddingsResponse(embeddings, dims, encodingFormat, h.modelID, promptTokens))
}

func embeddingDefaults(req *embed.EmbeddingsRequest) (dims int, encodingFormat string) {
	// Default dimensions: 1024. Pointer absence means "use default".
	dims = 1024
	if req.Dimensions != nil {
		dims = *req.Dimensions
	}

	// Default encoding_format: float. Empty string from nil pointer maps here.
	encodingFormat = embed.EncodingFormatFloat
	if req.EncodingFormat != nil && *req.EncodingFormat != "" {
		encodingFormat = *req.EncodingFormat
	}
	return dims, encodingFormat
}

func (h *EmbeddingsHandler) embeddingsFromCacheOrModel(ctx context.Context, texts []string, dims int, c *gin.Context) (embeddings [][]float32, promptTokens int, cacheStatus string, ok bool) {
	vectors, cacheMissed, err := loadBatchEmbeddings(ctx, h.cache, h.teiClient, texts, dims)
	if err != nil {
		if errors.Is(err, errBatchEmbeddingCountMismatch) || errors.Is(err, embed.ErrWrongEmbeddingCount) {
			h.logger.Error("embedding count mismatch", "input_count", len(texts), "error", err)
			WriteError(c, CodeInternalError, "", "embedding generation failed: model returned wrong count")
			return nil, 0, "", false
		}
		h.logger.Error("embedding error", "error", err, "input_count", len(texts))
		WriteError(c, CodeInternalError, "", "embedding generation failed")
		return nil, 0, "", false
	}

	for _, text := range texts {
		promptTokens += len(text) / 4
	}
	cacheStatus = cacheHit
	if cacheMissed {
		cacheStatus = cacheMiss
	}
	return vectors, promptTokens, cacheStatus, true
}

func truncateEmbedding(emb []float32, dims int) []float32 {
	if dims == 512 && len(emb) >= 512 {
		return emb[:512:512]
	}
	return emb
}

func buildEmbeddingsResponse(embeddings [][]float32, dims int, encodingFormat, modelID string, promptTokens int) embed.EmbeddingsResponse {
	data := make([]embed.EmbeddingObj, len(embeddings))
	for i, emb := range embeddings {
		obj := embed.EmbeddingObj{
			Object:     embed.ObjectEmbedding,
			Index:      i,
			Dimensions: dims,
		}
		if encodingFormat == embed.EncodingFormatBase64 {
			obj.SetBase64(embed.EncodeEmbedding(emb, embed.EncodingFormatBase64))
		} else {
			obj.SetVector(emb)
		}
		data[i] = obj
	}

	return embed.EmbeddingsResponse{
		Object: embed.ObjectList,
		Data:   data,
		Model:  modelID,
		Usage: embed.Usage{
			PromptTokens: promptTokens,
			TotalTokens:  promptTokens,
		},
	}
}

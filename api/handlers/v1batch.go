package handlers

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"fd-api/embed"
	"fd-api/internal/reqctx"

	"github.com/gin-gonic/gin"
	"log/slog"
)

const (
	maxV1BatchGroups = 100
	maxV1BatchInputs = 32
)

// V1BatchHandler serves the OpenAI-compatible fd extension POST /v1/batch.
type V1BatchHandler struct {
	embedder       embed.Embedder
	cache          EmbeddingCache
	requestTimeout time.Duration
	subBatchSizeFn func() int
	logger         *slog.Logger
}

// NewV1BatchHandler wires the embedder/cache/logger used by /v1/batch.
func NewV1BatchHandler(embedder embed.Embedder, cache EmbeddingCache, logger *slog.Logger) *V1BatchHandler {
	return &V1BatchHandler{embedder: embedder, cache: cache, requestTimeout: defaultBatchReqTimeout, logger: logger}
}

// SetRequestTimeout configures the per-request context deadline for /v1/batch.
// Non-positive values keep the default 120s timeout.
func (h *V1BatchHandler) SetRequestTimeout(timeout time.Duration) {
	if timeout > 0 {
		h.requestTimeout = timeout
	}
}

// SetSubBatchSizeProvider configures a thread-safe provider returning the
// effective TEI sub-batch size (clamped to [1, 32]). Must be called at startup.
func (h *V1BatchHandler) SetSubBatchSizeProvider(fn func() int) {
	h.subBatchSizeFn = fn
}

type v1BatchRequest struct {
	Batches [][]string `json:"batches"`
}

type v1BatchResponse struct {
	Batches [][][]float32 `json:"batches"`
}

// CreateBatch serves POST /v1/batch.
func (h *V1BatchHandler) CreateBatch(c *gin.Context) {
	var req v1BatchRequest
	if err := decodeJSONBody(c, &req); err != nil {
		h.logger.Warn("invalid v1 batch request", "error", err)
		handleJSONBindError(c, err)
		return
	}
	if !validateV1BatchRequest(c, req.Batches) {
		return
	}
	flatTexts := slices.Concat(req.Batches...)
	reqctx.RecordInputCount(c.Request.Context(), len(flatTexts))

	timeout := h.requestTimeout
	if timeout <= 0 {
		timeout = defaultBatchReqTimeout
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	defer cancel()
	vectors, _, err := loadBatchEmbeddings(ctx, h.cache, h.embedder, flatTexts, canonicalEmbeddingDim, resolveSubBatchSize(h.subBatchSizeFn))
	if err != nil {
		writeEmbeddingBackendError(ctx, c, h.logger, "v1 batch embedding error", err, "batch_count", len(req.Batches), "input_count", len(flatTexts))
		return
	}

	c.JSON(http.StatusOK, v1BatchResponse{Batches: unflattenV1Batches(req.Batches, vectors)})
}

func validateV1BatchRequest(c *gin.Context, batches [][]string) bool {
	if len(batches) == 0 {
		WriteError(c, CodeInputRequired, "batches", "batches is required (non-empty array of string arrays)")
		return false
	}
	if len(batches) > maxV1BatchGroups {
		WriteError(c, CodeBatchTooLarge, "batches", "batch group count "+strconv.Itoa(len(batches))+" exceeds max "+strconv.Itoa(maxV1BatchGroups))
		return false
	}
	for i, batch := range batches {
		if len(batch) == 0 {
			WriteError(c, CodeInputRequired, "batches["+strconv.Itoa(i)+"]", "inner batch must contain at least one string")
			return false
		}
		if len(batch) > maxV1BatchInputs {
			WriteError(c, CodeBatchTooLarge, "batches["+strconv.Itoa(i)+"]", "inner batch size "+strconv.Itoa(len(batch))+" exceeds max "+strconv.Itoa(maxV1BatchInputs))
			return false
		}
		for j, text := range batch {
			if utf8.RuneCountInString(text) > maxBatchInputChars {
				WriteError(c, CodeInputTooLong, "batches["+strconv.Itoa(i)+"]["+strconv.Itoa(j)+"]", "batches["+strconv.Itoa(i)+"]["+strconv.Itoa(j)+"] exceeds max length "+strconv.Itoa(maxBatchInputChars)+" chars")
				return false
			}
		}
	}
	return true
}

func unflattenV1Batches(batches [][]string, vectors [][]float32) [][][]float32 {
	out := make([][][]float32, len(batches))
	offset := 0
	for i, batch := range batches {
		end := offset + len(batch)
		out[i] = vectors[offset:end:end]
		offset = end
	}
	return out
}

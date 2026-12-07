package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"fd-api/embed"

	"github.com/gin-gonic/gin"
	"log/slog"
)

const (
	maxV1BatchGroups = 100
	maxV1BatchInputs = 32
)

// V1BatchHandler serves the OpenAI-compatible fd extension POST /v1/batch.
type V1BatchHandler struct {
	embedder embed.Embedder
	cache    EmbeddingCache
	logger   *slog.Logger
}

// NewV1BatchHandler wires the embedder/cache/logger used by /v1/batch.
func NewV1BatchHandler(embedder embed.Embedder, cache EmbeddingCache, logger *slog.Logger) *V1BatchHandler {
	return &V1BatchHandler{embedder: embedder, cache: cache, logger: logger}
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
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Warn("invalid v1 batch request", "error", err)
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			WriteError(c, CodePayloadTooLarge, "", "request body exceeds max "+strconv.FormatInt(maxBytesErr.Limit, 10)+" bytes")
			return
		}
		WriteError(c, CodeInvalidJSON, "", "invalid JSON: "+err.Error())
		return
	}
	if !validateV1BatchRequest(c, req.Batches) {
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 120*time.Second)
	defer cancel()

	flatTexts := flattenV1Batches(req.Batches)
	vectors, _, err := loadBatchEmbeddings(ctx, h.cache, h.embedder, flatTexts, canonicalEmbeddingDim, maxV1BatchInputs)
	if err != nil {
		h.logger.Error("v1 batch embedding error", "error", err, "batch_count", len(req.Batches), "input_count", len(flatTexts))
		WriteError(c, CodeInternalError, "", "embedding generation failed")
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
			if len(text) > maxBatchInputChars {
				WriteError(c, CodeInputTooLong, "batches["+strconv.Itoa(i)+"]["+strconv.Itoa(j)+"]", "batches["+strconv.Itoa(i)+"]["+strconv.Itoa(j)+"] exceeds max length "+strconv.Itoa(maxBatchInputChars)+" chars")
				return false
			}
		}
	}
	return true
}

func flattenV1Batches(batches [][]string) []string {
	total := 0
	for _, batch := range batches {
		total += len(batch)
	}
	flat := make([]string, 0, total)
	for _, batch := range batches {
		flat = append(flat, batch...)
	}
	return flat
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

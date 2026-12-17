package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net"

	"fd-api/embed"
	"fd-api/internal/embedkit"

	"github.com/gin-gonic/gin"
)

const (
	canonicalEmbeddingDim = embedkit.CanonicalDim
	timeoutRetryAfterSec  = "5"
	logKeyError           = "error"
)

var errBatchEmbeddingCountMismatch = errors.New("embedding backend returned wrong vector count")

type uniqueMiss struct {
	text       string
	firstSlot  int
	extraSlots []int
}

func resolveSubBatchSize(provider func() int) int {
	if provider == nil {
		return embedkit.MaxChunkSize
	}
	return embedkit.NormalizeChunkSize(provider(), embedkit.MaxChunkSize)
}

func isTimeoutError(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func writeEmbeddingBackendError(ctx context.Context, c *gin.Context, logger *slog.Logger, logMsg string, err error, attrs ...any) {
	if errors.Is(err, errBatchEmbeddingCountMismatch) || errors.Is(err, embed.ErrWrongEmbeddingCount) {
		if logger != nil {
			args := append([]any{logKeyError, err}, attrs...)
			logger.Error("embedding count mismatch", args...)
		}
		WriteError(c, CodeInternalError, "", "embedding generation failed: model returned wrong count")
		return
	}
	if isTimeoutError(ctx, err) {
		if logger != nil {
			args := append([]any{logKeyError, err}, attrs...)
			logger.Warn(logMsg+" timed out", args...)
		}
		WriteErrorWithRetryAfter(
			c,
			CodeRequestTimeout,
			"",
			"embedding backend timed out; retry with a smaller batch or shorter inputs",
			timeoutRetryAfterSec,
		)
		return
	}
	if logger != nil {
		args := append([]any{logKeyError, err}, attrs...)
		logger.Error(logMsg, args...)
	}
	WriteError(c, CodeInternalError, "", "embedding generation failed")
}

func loadBatchEmbeddings(ctx context.Context, cache EmbeddingCache, embedder embed.Embedder, texts []string, dims, chunkSize int) (vectors [][]float32, cacheMissed bool, err error) {
	vectors = make([][]float32, len(texts))
	if len(texts) == 0 {
		return vectors, false, nil
	}

	hits := embedkit.Lookup(ctx, cache, texts, embedkit.LookupPolicy{Dim: dims})
	uniqueMisses := collectUniqueMisses(texts, hits, vectors, dims)
	if len(uniqueMisses) == 0 {
		return vectors, false, nil
	}

	missTexts := make([]string, len(uniqueMisses))
	for i, item := range uniqueMisses {
		missTexts[i] = item.text
	}
	resolved, err := embedkit.Run(ctx, embedder, cache, missTexts, embedkit.Policy{
		Order:         embedkit.LengthStable,
		ChunkSize:     chunkSize,
		ChunkFallback: embedkit.MaxChunkSize,
		Validate: func(chunk embedkit.Chunk) error {
			if len(chunk.Vectors) != len(chunk.Texts) {
				return errBatchEmbeddingCountMismatch
			}
			return nil
		},
	})
	if err != nil {
		return nil, true, err
	}
	for i, item := range uniqueMisses {
		vec := truncateEmbedding(resolved[i], dims)
		vectors[item.firstSlot] = vec
		for _, slot := range item.extraSlots {
			vectors[slot] = vec
		}
	}
	return vectors, true, nil
}

func collectUniqueMisses(texts []string, hits map[int][]float32, vectors [][]float32, dims int) []uniqueMiss {
	missCap := len(texts) - len(hits)
	if missCap <= 0 {
		allHit := true
		for i := range texts {
			emb, ok := hits[i]
			if !ok {
				allHit = false
				break
			}
			vectors[i] = truncateEmbedding(emb, dims)
		}
		if allHit {
			return nil
		}
		missCap = len(texts)
	}

	uniqueMisses := make([]uniqueMiss, 0, missCap)
	missPos := make(map[string]int, missCap)
	for i, text := range texts {
		if emb, ok := hits[i]; ok {
			vectors[i] = truncateEmbedding(emb, dims)
			continue
		}
		if pos, exists := missPos[text]; exists {
			uniqueMisses[pos].extraSlots = append(uniqueMisses[pos].extraSlots, i)
			continue
		}
		missPos[text] = len(uniqueMisses)
		uniqueMisses = append(uniqueMisses, uniqueMiss{
			text:      text,
			firstSlot: i,
		})
	}
	return uniqueMisses
}

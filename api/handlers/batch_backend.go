package handlers

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"

	"fd-api/embed"

	"github.com/gin-gonic/gin"
)

const (
	batchTEISubBatchSize  = 32
	canonicalEmbeddingDim = 1024
	timeoutRetryAfterSec  = "5"
	logKeyError           = "error"
)

var errBatchEmbeddingCountMismatch = errors.New("embedding backend returned wrong vector count")

type uniqueMiss struct {
	text       string
	firstSlot  int
	extraSlots []int
}

func normalizeTEISubBatchSize(size int) int {
	if size <= 0 || size > batchTEISubBatchSize {
		return batchTEISubBatchSize
	}
	return size
}

func resolveSubBatchSize(provider func() int) int {
	if provider == nil {
		return batchTEISubBatchSize
	}
	return normalizeTEISubBatchSize(provider())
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

	hits := cache.GetManyIfPresent(ctx, texts, dims)
	uniqueMisses := collectUniqueMisses(texts, hits, vectors, dims)
	if len(uniqueMisses) == 0 {
		return vectors, false, nil
	}

	slices.SortStableFunc(uniqueMisses, func(a, b uniqueMiss) int {
		return cmp.Compare(len(a.text), len(b.text))
	})

	step := normalizeTEISubBatchSize(chunkSize)
	for chunkStart := 0; chunkStart < len(uniqueMisses); chunkStart += step {
		chunkEnd := min(chunkStart+step, len(uniqueMisses))
		if err := embedAndBackfillChunk(ctx, cache, embedder, uniqueMisses[chunkStart:chunkEnd], vectors, dims); err != nil {
			return nil, true, err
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

func embedAndBackfillChunk(ctx context.Context, cache EmbeddingCache, embedder embed.Embedder, chunk []uniqueMiss, vectors [][]float32, dims int) error {
	chunkTexts := make([]string, len(chunk))
	for i, item := range chunk {
		chunkTexts[i] = item.text
	}

	embs, err := embedder.Embed(ctx, chunkTexts)
	if err != nil {
		return err
	}
	if len(embs) != len(chunkTexts) {
		return errBatchEmbeddingCountMismatch
	}

	cache.SetMany(ctx, chunkTexts, canonicalEmbeddingDim, embs)
	for i, item := range chunk {
		vec := truncateEmbedding(embs[i], dims)
		vectors[item.firstSlot] = vec
		for _, slot := range item.extraSlots {
			vectors[slot] = vec
		}
	}
	return nil
}

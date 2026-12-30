package queue

import (
	"testing"

	"fd-api/embed"
)

func TestQueueResultPromptTokensMatchSharedEstimate(t *testing.T) {
	texts := []string{"привет", "мир"}
	wantTokens := embed.EstimatePromptTokens(texts...)
	if wantTokens != 2 {
		t.Fatalf("fixture must pin the Cyrillic prompt token total, got %d", wantTokens)
	}

	item := Item{
		ID:             "token-item",
		Texts:          texts,
		Dims:           canonicalEmbeddingDim,
		EncodingFormat: "float",
	}
	vectors := [][]float32{canonicalTestVec(1), canonicalTestVec(2)}
	res := buildItemResult(item, []int{0, 1}, vectors)
	if res.Status != StatusCompleted {
		t.Fatalf("status = %s, want completed (err=%v)", res.Status, res.Err)
	}
	if res.PromptTokens != wantTokens {
		t.Fatalf("PromptTokens = %d, want %d", res.PromptTokens, wantTokens)
	}
}

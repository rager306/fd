package batch

import (
	"encoding/json"
	"strings"
	"testing"

	"fd-api/embed"
)

// cyrillicPromptTokensFixture returns the {"input": [...]} body for two Cyrillic
// texts and the shared prompt-token estimate they must both be charged.
func cyrillicPromptTokensFixture(t *testing.T) (body []byte, wantTokens int) {
	t.Helper()
	texts := []string{"привет", "мир"}
	wantTokens = embed.EstimatePromptTokens(texts...)
	if wantTokens != 2 {
		t.Fatalf("fixture must pin the Cyrillic prompt token total, got %d", wantTokens)
	}
	body, err := json.Marshal(map[string]any{"input": texts})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return body, wantTokens
}

func TestBatchPromptTokensMatchSharedEstimate(t *testing.T) {
	body, wantTokens := cyrillicPromptTokensFixture(t)

	req, itemErr := parseLineBody("token-line", json.RawMessage(body), 1)
	if itemErr != nil {
		t.Fatalf("parseLineBody error = %+v", itemErr)
	}
	if req.PromptTokens != wantTokens {
		t.Fatalf("parseLineBody PromptTokens = %d, want %d", req.PromptTokens, wantTokens)
	}
}

func TestBatchParseInputFileTokensMatchSharedEstimate(t *testing.T) {
	body, wantTokens := cyrillicPromptTokensFixture(t)

	line := `{"custom_id":"token-line","method":"POST","url":"/v1/embeddings","body":` + string(body) + "}\n"
	parsed, valErrs, err := ParseInputFile(strings.NewReader(line), 10)
	if err != nil {
		t.Fatalf("ParseInputFile error = %v", err)
	}
	if len(valErrs) != 0 {
		t.Fatalf("ParseInputFile validation errors = %+v", valErrs)
	}
	if len(parsed.Requests) != 1 {
		t.Fatalf("ParseInputFile requests = %d, want 1", len(parsed.Requests))
	}
	if parsed.Requests[0].PromptTokens != wantTokens {
		t.Fatalf("ParseInputFile PromptTokens = %d, want %d", parsed.Requests[0].PromptTokens, wantTokens)
	}
	if parsed.EstimatedTokens != wantTokens {
		t.Fatalf("ParseInputFile EstimatedTokens = %d, want %d", parsed.EstimatedTokens, wantTokens)
	}
}

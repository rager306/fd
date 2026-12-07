package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
)

// ObjectList is the OpenAI-compatible value for the top-level response
// "object" field. Shared so handlers do not repeat the literal.
const ObjectList = "list"

// ObjectEmbedding is the OpenAI-compatible value for one response data item's
// "object" field.
const ObjectEmbedding = "embedding"

// Embedder is the minimal inference interface shared by handlers and lifecycle warmup.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// EmbeddingsRequest is the OpenAI-compatible /v1/embeddings request body.
// Input accepts either a single string or []string via custom JSON unmarshaling.
type EmbeddingsRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`           // slice for batch, filled from string or []string
	Dimensions     *int     `json:"dimensions"`      // pointer: nil=1024 (default), 512, or explicitly 1024
	EncodingFormat *string  `json:"encoding_format"` // pointer: nil=float (default), "float", or "base64"
	User           *string  `json:"user"`            // optional caller identifier for compatibility/observability
	Priority       *string  `json:"priority"`        // optional priority: low, normal, or high
}

// UnmarshalJSON implements custom JSON unmarshaling to handle both string and []string input.
// When the input field is absent or null, r.Input is reset to nil so validation
// middleware can distinguish absent/null input from a non-empty value and emit
// input_required.
func (r *EmbeddingsRequest) UnmarshalJSON(data []byte) error {
	type rawRequest struct {
		Model          string          `json:"model"`
		Input          json.RawMessage `json:"input"`
		Dimensions     *int            `json:"dimensions"`
		EncodingFormat *string         `json:"encoding_format"`
		User           *string         `json:"user"`
		Priority       *string         `json:"priority"`
	}
	var raw rawRequest
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.Model = raw.Model
	r.Input = nil
	r.Dimensions = raw.Dimensions
	r.EncodingFormat = raw.EncodingFormat
	r.User = raw.User
	r.Priority = raw.Priority

	trimmed := bytes.TrimSpace(raw.Input)
	// Absent or explicit null — leave r.Input as nil; validation middleware emits input_required.
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	switch trimmed[0] {
	case '"':
		r.Input = make([]string, 1)
		if err := json.Unmarshal(trimmed, &r.Input[0]); err != nil {
			r.Input = nil
			return err
		}
		return nil
	case '[':
		if err := json.Unmarshal(trimmed, &r.Input); err != nil {
			r.Input = nil
			// Clear Field so Go 1.27 jsonv2 element-index paths ("0") and Go 1.26
			// empty fields produce identical validation error messages.
			var typeErr *json.UnmarshalTypeError
			if errors.As(err, &typeErr) {
				normalized := *typeErr
				normalized.Field = ""
				return &normalized
			}
			return err
		}
		return nil
	default:
		return json.Unmarshal(trimmed, &r.Input)
	}
}

// EmbeddingsResponse is the OpenAI-compatible /v1/embeddings response body.
type EmbeddingsResponse struct {
	Object string         `json:"object"`
	Data   []EmbeddingObj `json:"data"`
	Model  string         `json:"model"`
	Usage  Usage          `json:"usage"`
}

// EmbeddingObj is one item in the OpenAI-compatible response data array.
type EmbeddingObj struct {
	Object string `json:"object"`
	// Embedding carries the vector. When EncodingFormat=float (default),
	// this is []float32 marshaled as a JSON array. When EncodingFormat=base64,
	// this is a base64-encoded string of the float32 LE bytes.
	// Use EmbeddingObj.SetVector / SetBase64 to populate.
	Embedding  any `json:"embedding"`
	Index      int `json:"index"`
	Dimensions int `json:"dimensions"` // 1024 or 512
}

// SetVector stores a float32 slice. JSON marshals it as a numeric array.
func (e *EmbeddingObj) SetVector(v []float32) { e.Embedding = v }

// SetBase64 stores a base64-encoded float32 LE byte string.
func (e *EmbeddingObj) SetBase64(s string) { e.Embedding = s }

// Usage reports token accounting fields in the OpenAI-compatible response.
type Usage struct {
	PromptTokens int `json:"prompt_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// BatchEmbeddingsRequest is the legacy internal /embeddings/batch request
// shape used by FalkorDB callers.
type BatchEmbeddingsRequest struct {
	Inputs         []string `json:"inputs"`
	Dimensions     int      `json:"dimensions"`      // 1024 or 512, default 1024
	EncodingFormat string   `json:"encoding_format"` // "base64" or "float"
}

// BatchEmbeddingsResponse is the legacy internal /embeddings/batch response
// shape with base64-encoded embedding vectors.
type BatchEmbeddingsResponse struct {
	Embeddings []string `json:"embeddings"` // base64 encoded
	Count      int      `json:"count"`
	Dimensions int      `json:"dimensions"`
}

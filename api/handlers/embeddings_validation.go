package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"fd-api/embed"

	"github.com/gin-gonic/gin"
)

const (
	// MaxRequestBodyBytes is the upper bound for HTTP request bodies across
	// inference, batch, queue, and cache-delete endpoints (10 MiB).
	MaxRequestBodyBytes = 10 * 1024 * 1024

	// MaxEmbeddingsBatchSize is the maximum number of inputs per /v1/embeddings
	// or /v1/queue request. Handlers chunk internally into <=32-text TEI batches.
	MaxEmbeddingsBatchSize = 128

	// MaxTotalInputChars caps the sum of all input byte lengths in a single
	// request (~300k OpenAI token budget at 4 chars/token). Per-input token
	// admission belongs to the embedding backend tokenizer.
	MaxTotalInputChars = 300_000 * 4

	// MaxUserIDChars caps the byte length of the optional request.user field so
	// unbounded strings cannot bloat UserRateLimit map keys.
	MaxUserIDChars = 256
)

// ApplyRequestBodyLimit bounds c.Request.Body via http.MaxBytesReader and
// rejects declared oversized Content-Length headers upfront with 413.
func ApplyRequestBodyLimit(c *gin.Context) bool {
	if c.Request == nil {
		return true
	}
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, MaxRequestBodyBytes)
	}
	if c.Request.ContentLength <= MaxRequestBodyBytes {
		return true
	}
	WriteError(c, CodePayloadTooLarge, "",
		fmt.Sprintf("request body %d bytes exceeds max %d bytes", c.Request.ContentLength, MaxRequestBodyBytes))
	return false
}

// BindAndValidateEmbeddingsRequest enforces the request body cap, binds JSON
// into embed.EmbeddingsRequest, and validates input count, aggregate length,
// dimensions, encoding_format, and priority. On any failure it writes the
// canonical OpenAI-style error envelope and aborts the Gin context.
func BindAndValidateEmbeddingsRequest(c *gin.Context) (*embed.EmbeddingsRequest, bool) {
	if !ApplyRequestBodyLimit(c) {
		return nil, false
	}

	var req embed.EmbeddingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		handleEmbeddingsBindError(c, err)
		return nil, false
	}
	if !validateEmbeddingsPayload(c, &req) {
		return nil, false
	}
	return &req, true
}

// ValidatedEmbeddingsRequest returns the request validated by
// middleware.ValidateEmbeddingsRequest when present, or runs the identical
// BindAndValidateEmbeddingsRequest path inline for standalone handler mounts
// and caches the validated request in the Gin context.
func ValidatedEmbeddingsRequest(c *gin.Context) (*embed.EmbeddingsRequest, bool) {
	if v, ok := c.Get(ContextKeyValidatedRequest); ok {
		if req, ok := v.(*embed.EmbeddingsRequest); ok && req != nil {
			return req, true
		}
	}
	req, ok := BindAndValidateEmbeddingsRequest(c)
	if ok {
		c.Set(ContextKeyValidatedRequest, req)
	}
	return req, ok
}

func handleEmbeddingsBindError(c *gin.Context, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		WriteError(c, CodePayloadTooLarge, "",
			fmt.Sprintf("request body exceeds max %d bytes", MaxRequestBodyBytes))
		return
	}
	// Map type mismatches (e.g., input:[123]) to a clean envelope without
	// leaking Go struct names or reflection details.
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		message := fmt.Sprintf("input[%s] must be string, got %s", typeErr.Field, typeErr.Value)
		if typeErr.Field == "" {
			message = fmt.Sprintf("input must be an array of strings, got %s", typeErr.Value)
		}
		WriteError(c, CodeInputRequired, "input", message)
		return
	}
	WriteError(c, CodeInvalidJSON, "", "invalid JSON: "+err.Error())
}

func validateEmbeddingsPayload(c *gin.Context, req *embed.EmbeddingsRequest) bool {
	if len(req.Input) == 0 {
		WriteError(c, CodeInputRequired, "input", "input is required (non-empty array of strings)")
		return false
	}
	if len(req.Input) > MaxEmbeddingsBatchSize {
		WriteError(c, CodeBatchTooLarge, "input",
			fmt.Sprintf("batch size %d exceeds max %d; split into smaller batches", len(req.Input), MaxEmbeddingsBatchSize))
		return false
	}
	return validateEmbeddingsInputLengths(c, req.Input) &&
		validateEmbeddingsDimensions(c, req.Dimensions) &&
		validateEmbeddingsEncodingFormat(c, req.EncodingFormat) &&
		validateEmbeddingsPriority(c, req.Priority) &&
		validateEmbeddingsUser(c, req.User)
}

func validateEmbeddingsUser(c *gin.Context, user *string) bool {
	if user == nil || len(*user) <= MaxUserIDChars {
		return true
	}
	WriteError(c, CodeInputTooLong, "user",
		fmt.Sprintf("user length %d bytes exceeds max %d bytes", len(*user), MaxUserIDChars))
	return false
}

func validateEmbeddingsInputLengths(c *gin.Context, input []string) bool {
	totalChars := 0
	for _, text := range input {
		totalChars += len(text)
	}
	if totalChars <= MaxTotalInputChars {
		return true
	}
	WriteError(c, CodePayloadTooLarge, "input",
		fmt.Sprintf("total input length %d chars exceeds max %d chars (≈ OpenAI 300k token limit)", totalChars, MaxTotalInputChars))
	return false
}

func validateEmbeddingsDimensions(c *gin.Context, dimensions *int) bool {
	if dimensions == nil {
		return true
	}
	d := *dimensions
	if d == 512 || d == 1024 {
		return true
	}
	WriteError(c, CodeDimensionsInvalid, "dimensions",
		fmt.Sprintf("dimensions must be 1024 or 512, got %d", d))
	return false
}

func validateEmbeddingsEncodingFormat(c *gin.Context, encodingFormat *string) bool {
	if encodingFormat == nil {
		return true
	}
	ef := *encodingFormat
	if ef == embed.EncodingFormatFloat || ef == embed.EncodingFormatBase64 {
		return true
	}
	WriteError(c, CodeEncodingInvalid, "encoding_format",
		fmt.Sprintf("encoding_format must be float or base64, got %q", ef))
	return false
}

func validateEmbeddingsPriority(c *gin.Context, priority *string) bool {
	if priority == nil || *priority == "" {
		return true
	}
	p := *priority
	if p == "low" || p == "normal" || p == "high" {
		return true
	}
	WriteError(c, CodePriorityInvalid, "priority",
		fmt.Sprintf("priority must be low, normal, or high, got %q", p))
	return false
}

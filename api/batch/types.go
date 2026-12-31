// Package batch implements a persistent, OpenAI-compatible asynchronous batch
// embedding engine (/v1/files + /v1/batches) with disk Claim-Check storage,
// chunk-level crash recovery, canonical L2 cache deduplication, idle-aware
// local TEI execution, and a vendor-agnostic external GPU burst interface
// protected by a golden-vector numerical parity gate.
package batch

import (
	"errors"
	"time"

	"fd-api/internal/embedkit"
)

// OpenAI Batch API protocol constants.
const (
	FilePurposeBatch        = "batch"
	FilePurposeBatchOutput  = "batch_output"
	FilePurposeBatchError   = "batch_error"
	EndpointEmbeddings      = "/v1/embeddings"
	DefaultCompletionWindow = "24h"

	ObjectFile  = "file"
	ObjectBatch = "batch"
	ObjectList  = "list"

	CanonicalDim = embedkit.CanonicalDim
)

// Status represents the OpenAI Batch API 7-state lifecycle. fd materializes
// output atomically, so it never persists OpenAI's intermediate "finalizing"
// state and completes straight from validating/in_progress.
type Status string

// Canonical OpenAI Batch API lifecycle states.
const (
	StatusValidating Status = "validating"
	StatusInProgress Status = "in_progress"
	StatusCompleted  Status = "completed"
	StatusFailed     Status = "failed"
	StatusExpired    Status = "expired"
	StatusCancelling Status = "cancelling"
	StatusCancelled  Status = "cancelled"
)

// IsTerminal reports whether the batch has reached a final state.
func (s Status) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusExpired, StatusCancelled:
		return true
	default:
		return false
	}
}

// ExecutionMode controls whether a batch runs on the local background worker,
// waits for an external GPU burst runner, or chooses automatically by miss count.
type ExecutionMode string

// Execution mode values for fd_options.execution_mode.
const (
	ExecutionAuto     ExecutionMode = "auto"
	ExecutionLocal    ExecutionMode = "local"
	ExecutionExternal ExecutionMode = "external"

	RunnerLocal    = "local"
	RunnerExternal = "external"
	RunnerCache    = "cache"
)

// Default operational limits for persistent batch processing.
const (
	DefaultMaxFileBytes        int64 = 200 << 20 // 200 MiB (OpenAI Batch API limit)
	DefaultMaxStorageBytes     int64 = 2 << 30   // 2 GiB global storage directory quota
	DefaultMaxRequestsPerBatch       = 50000     // 50,000 lines per batch (OpenAI Batch API limit)
	DefaultRetention                 = 24 * time.Hour
	DefaultLocalAutoMaxTexts         = 5000
	DefaultMaxLineBytes              = 12 << 20 // 12 MiB per JSONL line
	DefaultParityMinCosine           = 0.9995
	DefaultParityMaxL2Diff           = 0.002
)

// Sentinel errors returned by package batch and mapped to HTTP status codes by handlers.
var (
	ErrNotFound             = errors.New("batch resource not found")
	ErrInvalidID            = errors.New("invalid batch resource id")
	ErrFileInUse            = errors.New("file is referenced by an active batch")
	ErrInvalidState         = errors.New("batch is not in a valid state for this operation")
	ErrInvalidBatchFile     = errors.New("invalid batch input file")
	ErrFileTooLarge         = errors.New("batch file exceeds configured maximum size")
	ErrStorageQuotaExceeded = errors.New("batch storage quota exceeded")
	ErrTooManyRequests      = errors.New("batch file exceeds maximum request count")
	ErrParityMismatch       = errors.New("external vectors failed golden-vector parity gate")
)

// Config configures the persistent batch store and background worker.
type Config struct {
	StorageDir          string
	ModelID             string
	MaxFileBytes        int64
	MaxIngestBytes      int64
	MaxStorageBytes     int64
	MaxRequestsPerBatch int
	Retention           time.Duration
	LocalAutoMaxTexts   int
	LocalWorkerEnabled  bool
	ParityMinCosine     float64
	ParityMaxL2Diff     float64
}

// Normalized returns a copy of Config with zero values replaced by safe defaults.
func (c Config) Normalized() Config {
	out := c
	out.MaxFileBytes = defaultPositive(out.MaxFileBytes, DefaultMaxFileBytes)
	out.MaxIngestBytes = defaultPositive(out.MaxIngestBytes, ResolveMaxIngestBytes(out.MaxFileBytes))
	out.MaxStorageBytes = defaultPositive(out.MaxStorageBytes, DefaultMaxStorageBytes)
	out.MaxRequestsPerBatch = defaultPositive(out.MaxRequestsPerBatch, DefaultMaxRequestsPerBatch)
	out.Retention = defaultPositive(out.Retention, DefaultRetention)
	out.LocalAutoMaxTexts = defaultPositive(out.LocalAutoMaxTexts, DefaultLocalAutoMaxTexts)
	out.ParityMinCosine = defaultPositive(out.ParityMinCosine, DefaultParityMinCosine)
	out.ParityMaxL2Diff = defaultPositive(out.ParityMaxL2Diff, DefaultParityMaxL2Diff)
	return out
}

// defaultPositive returns fallback when value is non-positive, otherwise value.
func defaultPositive[T ~int | ~int64 | ~float64](value, fallback T) T {
	if value <= 0 {
		return fallback
	}
	return value
}

// ResolveMaxIngestBytes returns the external ingest stream ceiling derived from
// the configured maximum batch file size, preserving the historical formula.
func ResolveMaxIngestBytes(fileBytes int64) int64 {
	const (
		minIngestCeiling    = 512 << 20
		minIngestFloorBytes = 64 << 10
	)
	if fileBytes > 0 && fileBytes < minIngestCeiling/4 {
		return max(fileBytes*4, minIngestFloorBytes)
	}
	return max(fileBytes*4, minIngestCeiling)
}

// FileObject matches the OpenAI /v1/files metadata shape.
type FileObject struct {
	ID        string `json:"id"`
	Object    string `json:"object"`
	Bytes     int64  `json:"bytes"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Filename  string `json:"filename"`
	Purpose   string `json:"purpose"`
	Status    string `json:"status"`
}

// RequestCounts tracks total, completed, and failed requests in a batch.
type RequestCounts struct {
	Total     int `json:"total"`
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
}

// ItemError describes a structured validation or execution error on a batch.
type ItemError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param,omitempty"`
	Line    int    `json:"line,omitempty"`
}

// ErrorList wraps batch errors in the OpenAI list envelope.
type ErrorList struct {
	Object      string      `json:"object"`
	Data        []ItemError `json:"data"`
	TotalErrors int         `json:"total_errors,omitempty"`
	Truncated   bool        `json:"truncated,omitempty"`
}

// FDEstimate reports cache deduplication and runtime projections calculated
// during batch validation so operators can decide between local CPU and GPU burst.
type FDEstimate struct {
	TotalTexts         int           `json:"total_texts"`
	UniqueTexts        int           `json:"unique_texts"`
	CacheHits          int           `json:"cache_hits"`
	CacheMisses        int           `json:"cache_misses"`
	EstimatedTokens    int           `json:"estimated_tokens"`
	EstLocalCPUSeconds float64       `json:"est_local_cpu_seconds"`
	ExecutionMode      ExecutionMode `json:"execution_mode"`
	ActiveRunner       string        `json:"active_runner"`
	IngestedVectors    int           `json:"ingested_vectors,omitempty"`
}

// Job matches the OpenAI /v1/batches resource with fd's estimate metadata.
type Job struct {
	ID               string            `json:"id"`
	Object           string            `json:"object"`
	Endpoint         string            `json:"endpoint"`
	Errors           *ErrorList        `json:"errors,omitempty"`
	InputFileID      string            `json:"input_file_id"`
	CompletionWindow string            `json:"completion_window"`
	Status           Status            `json:"status"`
	OutputFileID     string            `json:"output_file_id,omitempty"`
	ErrorFileID      string            `json:"error_file_id,omitempty"`
	CreatedAt        int64             `json:"created_at"`
	InProgressAt     int64             `json:"in_progress_at,omitempty"`
	ExpiresAt        int64             `json:"expires_at,omitempty"`
	CompletedAt      int64             `json:"completed_at,omitempty"`
	FailedAt         int64             `json:"failed_at,omitempty"`
	ExpiredAt        int64             `json:"expired_at,omitempty"`
	CancellingAt     int64             `json:"cancelling_at,omitempty"`
	CancelledAt      int64             `json:"cancelled_at,omitempty"`
	RequestCounts    RequestCounts     `json:"request_counts"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	FDEstimate       *FDEstimate       `json:"fd_estimate,omitempty"`
}

// FDCreateOptions carries optional fd-specific batch scheduling controls.
type FDCreateOptions struct {
	ExecutionMode ExecutionMode `json:"execution_mode,omitempty"`
	OutputTTLSec  int64         `json:"output_ttl_seconds,omitempty"`
}

// CreateBatchRequest is the JSON request body for POST /v1/batches.
type CreateBatchRequest struct {
	InputFileID      string            `json:"input_file_id"`
	Endpoint         string            `json:"endpoint"`
	CompletionWindow string            `json:"completion_window,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	FDOptions        *FDCreateOptions  `json:"fd_options,omitempty"`
}

// MissRecordType distinguishes golden canary records from batch cache misses
// in the /misses export and /ingest import JSONL streams.
const (
	MissRecordCanary = "canary"
	MissRecordMiss   = "miss"
)

// MissLine is one JSONL record emitted by GET /v1/batches/:id/misses.
type MissLine struct {
	Type   string `json:"type"`
	Digest string `json:"digest"`
	Text   string `json:"text"`
}

// IngestLine is one JSONL record accepted by POST /v1/batches/:id/ingest.
type IngestLine struct {
	Type      string `json:"type"`
	Digest    string `json:"digest"`
	Embedding string `json:"embedding"`
}

// ParityReport summarizes the Golden-Vector Parity Gate evaluation.
type ParityReport struct {
	Checked       int     `json:"checked"`
	MinCosine     float64 `json:"min_cosine"`
	MaxL2Diff     float64 `json:"max_l2_diff"`
	Passed        bool    `json:"passed"`
	FailureReason string  `json:"failure_reason,omitempty"`
}

// IngestSummary is returned by POST /v1/batches/:id/ingest.
type IngestSummary struct {
	BatchID         string       `json:"batch_id"`
	Status          Status       `json:"status"`
	Parity          ParityReport `json:"parity"`
	VectorsIngested int          `json:"vectors_ingested"`
	RemainingMisses int          `json:"remaining_misses"`
	OutputFileID    string       `json:"output_file_id,omitempty"`
	CompletedAt     int64        `json:"completed_at,omitempty"`
}

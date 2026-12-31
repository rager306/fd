package handlers

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"fd-api/batch"
	"fd-api/buildinfo"
	"fd-api/embed"
	"fd-api/internal/embedkit"
	"fd-api/lifecycle"

	"github.com/gin-gonic/gin"
)

const (
	helpAuthPublic       = "public"
	helpAuthBearer       = "bearer"
	helpDefaultBackend   = "tei"
	helpDefaultModelID   = "deepvk/USER-bge-m3"
	helpPathSelf         = "/help"
	helpPathDocs         = "/docs"
	helpPathOpenAPI      = "/openapi.json"
	helpPathEmbeddings   = "/v1/embeddings"
	helpCatProbes        = "probes"
	helpCatObservability = "observability"
	helpCatDocs          = "docs"
	helpCatFiles         = "files"
	helpCatBatches       = "batches"
	helpDirResponse      = "response"
)

// HelpOptions configures live runtime metadata and feature flags reported by
// GET /help. Never pass secrets or internal backend URLs into this struct.
type HelpOptions struct {
	BuildInfo              buildinfo.Info
	Runtime                *RuntimeHealth
	RuntimeProvider        func() *RuntimeHealth
	State                  *lifecycle.State
	QueueEnabled           bool
	BatchEnabled           bool
	CoalescingEnabled      bool
	RateLimitingEnabled    bool
	TracesEnabled          bool
	MaxInFlightCapacity    int64
	ValkeyConfigured       bool
	BatchMaxFileBytes      int64
	BatchMaxIngestBytes    int64
	BatchMaxStorageBytes   int64
	BatchMaxRequests       int
	BatchLocalAutoMaxTexts int
}

// HelpDocs lists machine- and human-readable documentation endpoints.
type HelpDocs struct {
	HelpJSON  string `json:"help_json"`
	HelpText  string `json:"help_text"`
	SwaggerUI string `json:"swagger_ui"`
	OpenAPI   string `json:"openapi"`
}

// HelpRuntime summarizes active model capabilities and live lifecycle readiness.
type HelpRuntime struct {
	Backend                string   `json:"backend"`
	Model                  string   `json:"model"`
	Dimensions             []int    `json:"dimensions"`
	DefaultDimensions      int      `json:"default_dimensions"`
	EncodingFormats        []string `json:"encoding_formats"`
	DefaultEncodingFormat  string   `json:"default_encoding_format"`
	MaxInputTokens         int      `json:"max_input_tokens"`
	CacheNamespace         string   `json:"cache_namespace,omitempty"`
	MaxBatchRequests       int      `json:"max_batch_requests,omitempty"`
	MaxClientBatchSize     int      `json:"max_client_batch_size,omitempty"`
	RecommendedBatchSize   int      `json:"recommended_batch_size,omitempty"`
	UpstreamTimeoutSeconds int      `json:"upstream_timeout_seconds,omitempty"`
	Ready                  bool     `json:"ready"`
	WarmupDone             bool     `json:"warmup_done"`
	ShuttingDown           bool     `json:"shutting_down"`
}

// HelpAuth documents the fail-closed Bearer authentication policy.
type HelpAuth struct {
	Scheme      string   `json:"scheme"`
	Header      string   `json:"header"`
	FailClosed  bool     `json:"fail_closed"`
	Note        string   `json:"note"`
	PublicPaths []string `json:"public_paths"`
}

// HelpFeatures reflects live optional capability flags configured at startup.
type HelpFeatures struct {
	QueueEnabled        bool  `json:"queue_enabled"`
	BatchEnabled        bool  `json:"batch_enabled"`
	CoalescingEnabled   bool  `json:"coalescing_enabled"`
	RateLimitingEnabled bool  `json:"rate_limiting_enabled"`
	TracesEnabled       bool  `json:"traces_enabled"`
	MaxInFlight         int64 `json:"max_in_flight"`
	L1CacheEnabled      bool  `json:"l1_cache_enabled"`
	L2ValkeyConfigured  bool  `json:"l2_valkey_configured"`
}

// HelpLimits reports enforced request and batching bounds sourced directly from
// the handler validation constants.
type HelpLimits struct {
	MaxRequestBodyBytes      int64 `json:"max_request_body_bytes"`
	EmbeddingsMaxInputs      int   `json:"embeddings_max_inputs"`
	EmbeddingsMaxTotalChars  int   `json:"embeddings_max_total_chars"`
	EmbeddingsMaxUserBytes   int   `json:"embeddings_max_user_bytes"`
	EmbeddingsTEIChunkSize   int   `json:"embeddings_tei_chunk_size"`
	V1BatchMaxGroups         int   `json:"v1_batch_max_groups"`
	V1BatchMaxInputsPerGroup int   `json:"v1_batch_max_inputs_per_group"`
	LegacyBatchMaxInputs     int   `json:"legacy_batch_max_inputs"`
	BatchMaxCharsPerInput    int   `json:"batch_max_chars_per_input"`
	CacheDeleteMaxInputs     int   `json:"cache_delete_max_inputs"`
	BatchMaxFileBytes        int64 `json:"batch_max_file_bytes,omitempty"`
	BatchMaxIngestBytes      int64 `json:"batch_max_ingest_bytes,omitempty"`
	BatchMaxStorageBytes     int64 `json:"batch_max_storage_bytes,omitempty"`
	BatchMaxRequests         int   `json:"batch_max_requests,omitempty"`
	BatchLocalAutoMaxTexts   int   `json:"batch_local_auto_max_texts,omitempty"`
}

// HelpEndpoint describes one HTTP operation exposed by the service.
type HelpEndpoint struct {
	Category string `json:"category"`
	Method   string `json:"method"`
	Path     string `json:"path"`
	Auth     string `json:"auth"`
	Enabled  bool   `json:"enabled"`
	Summary  string `json:"summary"`
	Notes    string `json:"notes,omitempty"`
}

// HelpHeader documents an HTTP request or response header supported by fd.
type HelpHeader struct {
	Name        string `json:"name"`
	Direction   string `json:"direction"`
	Scope       string `json:"scope"`
	Description string `json:"description"`
}

// HelpErrorGroup summarizes canonical OpenAI-style error codes by HTTP status.
type HelpErrorGroup struct {
	Status      int      `json:"status"`
	Codes       []string `json:"codes"`
	Description string   `json:"description"`
}

// HelpExample provides a ready-to-run curl snippet without hardcoded secrets.
type HelpExample struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Command     string `json:"command"`
}

// HelpResponse is the wire shape returned by GET /help in JSON mode.
type HelpResponse struct {
	Service        string           `json:"service"`
	Version        string           `json:"version"`
	Summary        string           `json:"summary"`
	Docs           HelpDocs         `json:"docs"`
	Runtime        HelpRuntime      `json:"runtime"`
	Authentication HelpAuth         `json:"authentication"`
	Features       HelpFeatures     `json:"features"`
	Limits         HelpLimits       `json:"limits"`
	Endpoints      []HelpEndpoint   `json:"endpoints"`
	Headers        []HelpHeader     `json:"headers"`
	Errors         []HelpErrorGroup `json:"errors"`
	QuickStart     []HelpExample    `json:"quick_start"`
}

// NewHelpHandler serves GET /help as structured JSON by default, or as a
// readable plain-text reference when ?format=text is passed or Accept prefers
// text/plain.
func NewHelpHandler(opts HelpOptions) gin.HandlerFunc {
	info := buildinfo.New(opts.BuildInfo)
	return func(c *gin.Context) {
		resp := buildHelpResponse(info, opts)
		if !slices.Contains(c.Writer.Header().Values("Vary"), "Accept") {
			c.Writer.Header().Add("Vary", "Accept")
		}
		if prefersPlainText(c) {
			c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(renderHelpText(resp)))
			return
		}
		c.JSON(http.StatusOK, resp)
	}
}

func buildHelpResponse(info buildinfo.Info, opts HelpOptions) HelpResponse {
	rt := opts.Runtime
	if opts.RuntimeProvider != nil {
		if live := opts.RuntimeProvider(); live != nil {
			rt = live
		}
	}
	backend := helpDefaultBackend
	modelID := info.Model
	cacheNamespace := ""
	maxBatchRequests := 0
	maxClientBatchSize := 0
	recommendedBatchSize := 0
	upstreamTimeoutSec := 0
	maxInputTokens := defaultModelMaxInputLengthTokens
	teiChunkSize := embedkit.MaxChunkSize
	if rt != nil {
		if rt.Backend != "" {
			backend = rt.Backend
		}
		if rt.Model != "" {
			modelID = rt.Model
		}
		cacheNamespace = rt.CacheNamespace
		maxBatchRequests = rt.MaxBatchRequests
		maxClientBatchSize = rt.MaxClientBatchSize
		recommendedBatchSize = rt.RecommendedBatchSize
		upstreamTimeoutSec = rt.UpstreamTimeoutSeconds
		if rt.MaxInputLengthTokens > 0 {
			maxInputTokens = rt.MaxInputLengthTokens
		}
		teiChunkSize = embedkit.NormalizeChunkSize(recommendedBatchSize, embedkit.MaxChunkSize)
	}
	if modelID == "" {
		modelID = helpDefaultModelID
	}

	ready := false
	warmupDone := false
	shuttingDown := false
	if opts.State != nil {
		ready = opts.State.IsReady()
		warmupDone = opts.State.IsWarmupDone()
		shuttingDown = opts.State.IsShuttingDown()
	}

	limits := HelpLimits{
		MaxRequestBodyBytes:      MaxRequestBodyBytes,
		EmbeddingsMaxInputs:      MaxEmbeddingsBatchSize,
		EmbeddingsMaxTotalChars:  MaxTotalInputChars,
		EmbeddingsMaxUserBytes:   MaxUserIDChars,
		EmbeddingsTEIChunkSize:   teiChunkSize,
		V1BatchMaxGroups:         maxV1BatchGroups,
		V1BatchMaxInputsPerGroup: maxV1BatchInputs,
		LegacyBatchMaxInputs:     maxLegacyBatchInputs,
		BatchMaxCharsPerInput:    maxBatchInputChars,
		CacheDeleteMaxInputs:     MaxEmbeddingsBatchSize,
	}
	limits = resolveBatchLimits(opts, limits)

	return HelpResponse{
		Service: info.Service,
		Version: info.Version,
		Summary: "OpenAI-compatible Russian/legal embedding service with canonical 1024-d L1/Valkey L2 caching, Matryoshka truncation (512/1024), ETag streaming, batching, and optional async queue.",
		Docs: HelpDocs{
			HelpJSON:  helpPathSelf,
			HelpText:  helpPathSelf + "?format=text",
			SwaggerUI: helpPathDocs,
			OpenAPI:   helpPathOpenAPI,
		},
		Runtime: HelpRuntime{
			Backend:                backend,
			Model:                  modelID,
			Dimensions:             []int{512, 1024},
			DefaultDimensions:      canonicalEmbeddingDim,
			EncodingFormats:        []string{embed.EncodingFormatFloat, embed.EncodingFormatBase64},
			DefaultEncodingFormat:  embed.EncodingFormatFloat,
			MaxInputTokens:         maxInputTokens,
			CacheNamespace:         cacheNamespace,
			MaxBatchRequests:       maxBatchRequests,
			MaxClientBatchSize:     maxClientBatchSize,
			RecommendedBatchSize:   recommendedBatchSize,
			UpstreamTimeoutSeconds: upstreamTimeoutSec,
			Ready:                  ready,
			WarmupDone:             warmupDone,
			ShuttingDown:           shuttingDown,
		},
		Authentication: HelpAuth{
			Scheme:      "Bearer",
			Header:      "Authorization: Bearer <FD_API_KEY>",
			FailClosed:  true,
			Note:        "Protected routes fail closed with 401 when FD_API_KEY is unset or mismatched. Public probe and documentation endpoints remain accessible without a token.",
			PublicPaths: []string{"/live", "/ready", "/health", "/v1/healthcheck", helpPathSelf, helpPathDocs, helpPathOpenAPI},
		},
		Features: HelpFeatures{
			QueueEnabled:        opts.QueueEnabled,
			BatchEnabled:        opts.BatchEnabled,
			CoalescingEnabled:   opts.CoalescingEnabled,
			RateLimitingEnabled: opts.RateLimitingEnabled,
			TracesEnabled:       opts.TracesEnabled,
			MaxInFlight:         opts.MaxInFlightCapacity,
			L1CacheEnabled:      true,
			L2ValkeyConfigured:  opts.ValkeyConfigured,
		},
		Limits:     limits,
		Endpoints:  helpEndpoints(opts.QueueEnabled, opts.BatchEnabled),
		Headers:    helpHeaders(),
		Errors:     helpErrors(),
		QuickStart: helpQuickStart(modelID, opts.QueueEnabled, opts.BatchEnabled),
	}
}

func resolveBatchLimits(opts HelpOptions, limits HelpLimits) HelpLimits {
	if !opts.BatchEnabled {
		return limits
	}
	limits.BatchMaxFileBytes = positiveOrDefault(opts.BatchMaxFileBytes, batch.DefaultMaxFileBytes)
	limits.BatchMaxIngestBytes = positiveOrDefault(opts.BatchMaxIngestBytes, batch.ResolveMaxIngestBytes(limits.BatchMaxFileBytes))
	limits.BatchMaxStorageBytes = positiveOrDefault(opts.BatchMaxStorageBytes, batch.DefaultMaxStorageBytes)
	limits.BatchMaxRequests = positiveOrDefault(opts.BatchMaxRequests, batch.DefaultMaxRequestsPerBatch)
	limits.BatchLocalAutoMaxTexts = positiveOrDefault(opts.BatchLocalAutoMaxTexts, batch.DefaultLocalAutoMaxTexts)
	return limits
}

func positiveOrDefault[T ~int | ~int64 | ~float64](value, fallback T) T {
	if value <= 0 {
		return fallback
	}
	return value
}

func helpEndpoints(queueEnabled, batchEnabled bool) []HelpEndpoint {
	queueNote := "Available when FD_QUEUE_ENABLED=true."
	if queueEnabled {
		queueNote = "Enabled on this instance."
	}
	batchNote := "Available when FD_BATCH_ENABLED=true."
	if batchEnabled {
		batchNote = "Enabled on this instance."
	}
	return []HelpEndpoint{
		{
			Category: "inference",
			Method:   http.MethodPost,
			Path:     helpPathEmbeddings,
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Generate OpenAI-compatible embeddings for a string or up to 128 strings",
			Notes:    "Supports dimensions=1024|512, encoding_format=float|base64, optional user (<=256 B) and priority, ETag/If-None-Match 304 short-circuit, and L1/L2 cache.",
		},
		{
			Category: "batch",
			Method:   http.MethodPost,
			Path:     "/v1/batch",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Embed up to 100 groups of up to 32 strings in one request",
			Notes:    "Returns canonical 1024-d float vectors preserving nested group structure; max 2048 chars per input.",
		},
		{
			Category: "batch",
			Method:   http.MethodPost,
			Path:     "/embeddings/batch",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Legacy batch embeddings endpoint (base64 by default)",
			Notes:    "Accepts up to 128 strings (max 2048 chars each), dimensions=1024|512, encoding_format=base64|float.",
		},
		{
			Category: "queue",
			Method:   http.MethodPost,
			Path:     "/v1/queue",
			Auth:     helpAuthBearer,
			Enabled:  queueEnabled,
			Summary:  "Submit an async bulk embedding job and receive a request_id (202 Accepted)",
			Notes:    queueNote + " Uses the same payload limits and shared cache as /v1/embeddings.",
		},
		{
			Category: "queue",
			Method:   http.MethodGet,
			Path:     "/v1/queue/:id",
			Auth:     helpAuthBearer,
			Enabled:  queueEnabled,
			Summary:  "Poll async queue job status (202 pending, 200 completed, 500 failed, 404 expired/unknown)",
			Notes:    queueNote + " Remains pollable during graceful shutdown.",
		},
		{
			Category: helpCatFiles,
			Method:   http.MethodPost,
			Path:     "/v1/files",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "Upload a JSONL batch input file (OpenAI multipart/form-data or raw/gzip stream)",
			Notes:    batchNote + " Streams directly to Claim-Check disk storage without buffering whole files in RAM.",
		},
		{
			Category: helpCatFiles,
			Method:   http.MethodGet,
			Path:     "/v1/files",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "List uploaded and generated batch files (optional ?purpose= filter)",
			Notes:    batchNote,
		},
		{
			Category: helpCatFiles,
			Method:   http.MethodGet,
			Path:     "/v1/files/:id",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "Retrieve metadata for a batch input, output, or error file",
			Notes:    batchNote,
		},
		{
			Category: helpCatFiles,
			Method:   http.MethodGet,
			Path:     "/v1/files/:id/content",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "Stream raw JSONL content of a stored batch file",
			Notes:    batchNote,
		},
		{
			Category: helpCatFiles,
			Method:   http.MethodDelete,
			Path:     "/v1/files/:id",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "Delete a stored file (returns 409 conflict while referenced by an active batch)",
			Notes:    batchNote,
		},
		{
			Category: helpCatBatches,
			Method:   http.MethodPost,
			Path:     "/v1/batches",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "Create a persistent asynchronous embedding batch from an uploaded input_file_id",
			Notes:    batchNote + " Deduplicates against L1/L2 cache, returns fd_estimate, and supports execution_mode=auto|local|external.",
		},
		{
			Category: helpCatBatches,
			Method:   http.MethodGet,
			Path:     "/v1/batches",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "List persistent batch jobs ordered newest-first (optional ?limit=1..100, default 20; returns effective limit)",
			Notes:    batchNote,
		},
		{
			Category: helpCatBatches,
			Method:   http.MethodGet,
			Path:     "/v1/batches/:id",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "Inspect persistent batch job status, request counts, output_file_id, and fd_estimate",
			Notes:    batchNote,
		},
		{
			Category: helpCatBatches,
			Method:   http.MethodPost,
			Path:     "/v1/batches/:id/cancel",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "Cancel a non-terminal persistent batch job",
			Notes:    batchNote,
		},
		{
			Category: helpCatBatches,
			Method:   http.MethodGet,
			Path:     "/v1/batches/:id/misses",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "Stream golden canary texts and remaining uncached unique texts (NDJSON) for an external GPU worker",
			Notes:    batchNote,
		},
		{
			Category: helpCatBatches,
			Method:   http.MethodPost,
			Path:     "/v1/batches/:id/ingest",
			Auth:     helpAuthBearer,
			Enabled:  batchEnabled,
			Summary:  "Ingest external GPU base64 vectors (optional gzip) gated by Golden-Vector Parity verification",
			Notes:    batchNote + " Rejects drifted models with 422 parity_mismatch before writing to Valkey.",
		},
		{
			Category: "cache",
			Method:   http.MethodPost,
			Path:     "/v1/cache/delete",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Evict one string or up to 128 strings from L1 and L2 caches",
			Notes:    "Preserves exact whitespace in keys; evicts canonical :d1024 and legacy :d512 entries.",
		},
		{
			Category: "cache",
			Method:   http.MethodPost,
			Path:     "/v1/cache/flush",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Flush the entire active L1 and Valkey L2 cache namespace (non-blocking UNLINK)",
		},
		{
			Category: helpCatProbes,
			Method:   http.MethodGet,
			Path:     "/live",
			Auth:     helpAuthPublic,
			Enabled:  true,
			Summary:  "Cheap process liveness probe (always 200 while process is up)",
		},
		{
			Category: helpCatProbes,
			Method:   http.MethodGet,
			Path:     "/ready",
			Auth:     helpAuthPublic,
			Enabled:  true,
			Summary:  "Readiness probe (200 after warmup; 503 while warming up or shutting down)",
		},
		{
			Category: helpCatProbes,
			Method:   http.MethodGet,
			Path:     "/health",
			Auth:     helpAuthPublic,
			Enabled:  true,
			Summary:  "Deep health check with runtime metadata, in-flight capacity, and concurrent TEI/Valkey probes",
		},
		{
			Category: helpCatProbes,
			Method:   http.MethodGet,
			Path:     "/v1/healthcheck",
			Auth:     helpAuthPublic,
			Enabled:  true,
			Summary:  "Alias for /health",
		},
		{
			Category: helpCatObservability,
			Method:   http.MethodGet,
			Path:     "/version",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Build version, git hash, build date, model ID, and process uptime",
		},
		{
			Category: helpCatObservability,
			Method:   http.MethodGet,
			Path:     "/info",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Active model dimensions, token/batch limits, and warmup state (supports ETag 304)",
		},
		{
			Category: helpCatObservability,
			Method:   http.MethodGet,
			Path:     "/metrics",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Prometheus metrics (requests, TEI, L1/L2 cache, coalescer, queue, lifecycle)",
		},
		{
			Category: helpCatObservability,
			Method:   http.MethodGet,
			Path:     "/v1/traces",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Recent in-memory request trace ring (excludes health/metrics/trace probes)",
		},
		{
			Category: helpCatObservability,
			Method:   http.MethodGet,
			Path:     "/warmup",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Inspect model warmup status and progress",
		},
		{
			Category: helpCatObservability,
			Method:   http.MethodPost,
			Path:     "/warmup",
			Auth:     helpAuthBearer,
			Enabled:  true,
			Summary:  "Trigger an asynchronous single-flight model warmup attempt",
		},
		{
			Category: helpCatDocs,
			Method:   http.MethodGet,
			Path:     helpPathSelf,
			Auth:     helpAuthPublic,
			Enabled:  true,
			Summary:  "This self-describing API guide (JSON default; ?format=text or Accept: text/plain for terminal view)",
		},
		{
			Category: helpCatDocs,
			Method:   http.MethodGet,
			Path:     helpPathDocs,
			Auth:     helpAuthPublic,
			Enabled:  true,
			Summary:  "Interactive Swagger UI documentation",
		},
		{
			Category: helpCatDocs,
			Method:   http.MethodGet,
			Path:     helpPathOpenAPI,
			Auth:     helpAuthPublic,
			Enabled:  true,
			Summary:  "Embedded OpenAPI 3.1.0 machine-readable specification",
		},
	}
}

func helpHeaders() []HelpHeader {
	return []HelpHeader{
		{Name: "Authorization", Direction: "request", Scope: "Protected routes", Description: "Bearer token matching FD_API_KEY (fail-closed)."},
		{Name: "If-None-Match", Direction: "request", Scope: "/v1/embeddings, /info", Description: "Matches prior ETag for 304 Not Modified (/v1/embeddings short-circuits before cache/TEI work; /info compares response-body ETag)."},
		{Name: "X-Request-Id", Direction: "both", Scope: "All responses", Description: "Echoes caller correlation ID or generates a random UUID."},
		{Name: "Server / X-Content-Type-Options", Direction: helpDirResponse, Scope: "All responses", Description: "Reports fd/<version> and nosniff (including OPTIONS preflights)."},
		{Name: "X-Model-Id / X-Dimensions / X-Cache", Direction: helpDirResponse, Scope: helpPathEmbeddings, Description: "Authoritative model ID, output dimensions (512|1024), and cache status (HIT|MISS)."},
		{Name: "ETag / Cache-Control", Direction: helpDirResponse, Scope: "/v1/embeddings, /info", Description: "Request-derived ETag on /v1/embeddings and response-body ETag on /info, with Cache-Control: private, max-age=86400."},
		{Name: "X-RateLimit-Limit/Remaining/Reset", Direction: helpDirResponse, Scope: "Rate-limited routes", Description: "Token-bucket quota state when FD_RATE_LIMIT_ENABLED=true."},
		{Name: "Retry-After", Direction: helpDirResponse, Scope: "429, 503, 504", Description: "Recommended backoff seconds on rate limit, overload, queue saturation, shutdown, or upstream timeout."},
		{Name: "Allow", Direction: helpDirResponse, Scope: "405", Description: "Supported HTTP methods for the matched route."},
	}
}

func helpErrors() []HelpErrorGroup {
	return []HelpErrorGroup{
		{Status: http.StatusBadRequest, Codes: []string{CodeInvalidJSON, CodeInputRequired, CodeDimensionsInvalid, CodeEncodingInvalid, CodePriorityInvalid}, Description: "Malformed JSON or invalid request fields."},
		{Status: http.StatusUnauthorized, Codes: []string{CodeUnauthorized}, Description: "Missing, invalid, or unconfigured FD_API_KEY bearer token."},
		{Status: http.StatusNotFound, Codes: []string{CodeNotFound}, Description: "Unknown route or expired/missing async queue request ID."},
		{Status: http.StatusMethodNotAllowed, Codes: []string{CodeMethodNotAllowed}, Description: "HTTP method not registered on path (see Allow header)."},
		{Status: http.StatusConflict, Codes: []string{CodeConflict}, Description: "Resource conflict (deleting a file referenced by an active batch, or invalid batch state transition)."},
		{Status: http.StatusRequestEntityTooLarge, Codes: []string{CodePayloadTooLarge, CodeBatchTooLarge, CodeInputTooLong}, Description: "Body >10 MiB, aggregate chars >1,200,000, too many inputs, batch input >2048 chars, user >256 bytes, or batch file/storage quota exceeded."},
		{Status: http.StatusUnprocessableEntity, Codes: []string{CodeParityMismatch}, Description: "External GPU batch ingest failed Golden-Vector Parity verification against local TEI."},
		{Status: http.StatusTooManyRequests, Codes: []string{CodeRateLimitExceeded}, Description: "Per-IP or per-user rate limit exceeded (see Retry-After)."},
		{Status: http.StatusInternalServerError, Codes: []string{CodeInternalError}, Description: "Backend inference, cache, or unexpected internal failure."},
		{Status: http.StatusServiceUnavailable, Codes: []string{CodeModelNotLoaded, CodeModelOverloaded, CodeShuttingDown}, Description: "Model still warming up, concurrency/queue capacity full, or service shutting down."},
		{Status: http.StatusGatewayTimeout, Codes: []string{CodeRequestTimeout}, Description: "Embedding backend timed out; retry with a smaller batch or shorter inputs (see Retry-After)."},
	}
}

func helpQuickStart(modelID string, queueEnabled, batchEnabled bool) []HelpExample {
	queueDesc := "Submit a non-blocking bulk job and poll its result (requires FD_QUEUE_ENABLED=true)."
	if queueEnabled {
		queueDesc = "Submit a non-blocking bulk job and poll GET /v1/queue/<request_id> for results."
	}
	batchDesc := "Upload a JSONL batch file and run a persistent OpenAI-compatible batch job (requires FD_BATCH_ENABLED=true)."
	if batchEnabled {
		batchDesc = "Upload a JSONL batch file, create a persistent batch, and download output_file_id when completed."
	}
	return []HelpExample{
		{
			Title:       "Check service health (public)",
			Description: "Inspect readiness, model metadata, and concurrent TEI/Valkey dependency reachability.",
			Command:     `curl -sS http://127.0.0.1:8000/health | jq .`,
		},
		{
			Title:       "Create embeddings (float, 1024-d default)",
			Description: "Generate embeddings for one or more texts using $FD_API_KEY from the environment.",
			Command:     fmt.Sprintf(`curl -sS -X POST http://127.0.0.1:8000/v1/embeddings -H "Authorization: Bearer $FD_API_KEY" -H "Content-Type: application/json" -d '{"model":%q,"input":["Федеральный закон 44-ФЗ","Контрактная система"]}'`, modelID),
		},
		{
			Title:       "Compact 512-d base64 embedding",
			Description: "Use Matryoshka 512-d truncation with base64 little-endian float32 encoding (~30% smaller payload).",
			Command:     `curl -sS -X POST http://127.0.0.1:8000/v1/embeddings -H "Authorization: Bearer $FD_API_KEY" -H "Content-Type: application/json" -d '{"input":"Закупки для государственных нужд","dimensions":512,"encoding_format":"base64"}'`,
		},
		{
			Title:       "Multi-group batch",
			Description: "Process up to 100 groups of up to 32 strings in one flattened cache-aware call.",
			Command:     `curl -sS -X POST http://127.0.0.1:8000/v1/batch -H "Authorization: Bearer $FD_API_KEY" -H "Content-Type: application/json" -d '{"batches":[["текст 1","текст 2"],["текст 3"]]}'`,
		},
		{
			Title:       "Evict a cached input",
			Description: "Invalidate specific text keys from both L1 and Valkey L2 caches.",
			Command:     `curl -sS -X POST http://127.0.0.1:8000/v1/cache/delete -H "Authorization: Bearer $FD_API_KEY" -H "Content-Type: application/json" -d '{"input":"Федеральный закон 44-ФЗ"}'`,
		},
		{
			Title:       "Async queue submit and poll",
			Description: queueDesc,
			Command:     `ID=$(curl -sS -X POST http://127.0.0.1:8000/v1/queue -H "Authorization: Bearer $FD_API_KEY" -H "Content-Type: application/json" -d '{"input":["асинхронный текст"]}' | jq -r .request_id) && curl -sS -H "Authorization: Bearer $FD_API_KEY" "http://127.0.0.1:8000/v1/queue/$ID"`,
		},
		{
			Title:       "Persistent batch upload and create (/v1/files + /v1/batches)",
			Description: batchDesc,
			Command:     `FID=$(curl -sS -X POST http://127.0.0.1:8000/v1/files -H "Authorization: Bearer $FD_API_KEY" -F purpose=batch -F file=@input.jsonl | jq -r .id) && curl -sS -X POST http://127.0.0.1:8000/v1/batches -H "Authorization: Bearer $FD_API_KEY" -H "Content-Type: application/json" -d "{\"input_file_id\":\"$FID\",\"endpoint\":\"/v1/embeddings\"}"`,
		},
	}
}

func prefersPlainText(c *gin.Context) bool {
	if format := strings.TrimSpace(c.Query("format")); format != "" {
		return strings.EqualFold(format, "text")
	}
	accept := strings.TrimSpace(c.GetHeader("Accept"))
	if accept == "" {
		return false
	}
	textQ := mediaTypeQuality(accept, "text/plain")
	if textQ <= 0 {
		return false
	}
	jsonQ := mediaTypeQuality(accept, "application/json")
	return textQ > jsonQ
}

func mediaTypeQuality(acceptHeader, target string) float64 {
	best := -1.0
	for part := range strings.SplitSeq(acceptHeader, ",") {
		mediaPart, params, hasParams := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(mediaPart), target) {
			continue
		}
		q, valid := parseAcceptQuality(params, hasParams)
		if valid && q > best {
			best = q
		}
	}
	return best
}

func parseAcceptQuality(params string, hasParams bool) (float64, bool) {
	q := 1.0
	for hasParams {
		var param string
		param, params, hasParams = strings.Cut(params, ";")
		k, v, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 || parsed > 1 {
			return 0, false
		}
		q = parsed
	}
	return q, true
}

func formatIntList(values []int) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}

func renderBatchLimitsText(b *strings.Builder, limits HelpLimits) {
	if limits.BatchMaxFileBytes <= 0 {
		return
	}
	fmt.Fprintf(b, "  batch api:       file <= %d bytes, ingest <= %d bytes, storage <= %d bytes, requests <= %d, local_auto <= %d texts\n",
		limits.BatchMaxFileBytes,
		limits.BatchMaxIngestBytes,
		limits.BatchMaxStorageBytes,
		limits.BatchMaxRequests,
		limits.BatchLocalAutoMaxTexts,
	)
}

func renderHelpText(resp HelpResponse) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s — %s\n\n", resp.Service, resp.Version, resp.Summary)

	fmt.Fprintf(&b, "RUNTIME\n")
	fmt.Fprintf(&b, "  model:           %s (backend: %s)\n", resp.Runtime.Model, resp.Runtime.Backend)
	fmt.Fprintf(&b, "  status:          ready=%v warmup_done=%v shutting_down=%v\n", resp.Runtime.Ready, resp.Runtime.WarmupDone, resp.Runtime.ShuttingDown)
	fmt.Fprintf(&b, "  dimensions:      %s (default %d)\n", formatIntList(resp.Runtime.Dimensions), resp.Runtime.DefaultDimensions)
	fmt.Fprintf(&b, "  formats:         %s (default %s)\n", strings.Join(resp.Runtime.EncodingFormats, ", "), resp.Runtime.DefaultEncodingFormat)
	fmt.Fprintf(&b, "  max_input:       %d tokens (TEI auto-truncates longer inputs)\n", resp.Runtime.MaxInputTokens)
	if resp.Runtime.CacheNamespace != "" {
		fmt.Fprintf(&b, "  cache_namespace: %s\n", resp.Runtime.CacheNamespace)
	}
	if resp.Runtime.RecommendedBatchSize > 0 || resp.Runtime.MaxBatchRequests > 0 || resp.Runtime.UpstreamTimeoutSeconds > 0 {
		fmt.Fprintf(&b, "  batch_guidance:  recommended=%d max_batch_requests=%d max_client_batch=%d upstream_timeout=%ds\n",
			resp.Runtime.RecommendedBatchSize,
			resp.Runtime.MaxBatchRequests,
			resp.Runtime.MaxClientBatchSize,
			resp.Runtime.UpstreamTimeoutSeconds,
		)
	}

	fmt.Fprintf(&b, "\nDOCS\n")
	fmt.Fprintf(&b, "  JSON guide:  %s\n", resp.Docs.HelpJSON)
	fmt.Fprintf(&b, "  Text guide:  %s\n", resp.Docs.HelpText)
	fmt.Fprintf(&b, "  Swagger UI:  %s\n", resp.Docs.SwaggerUI)
	fmt.Fprintf(&b, "  OpenAPI 3.1: %s\n", resp.Docs.OpenAPI)

	fmt.Fprintf(&b, "\nAUTHENTICATION\n")
	fmt.Fprintf(&b, "  %s (fail_closed=%v)\n", resp.Authentication.Header, resp.Authentication.FailClosed)
	fmt.Fprintf(&b, "  Public paths: %s\n", strings.Join(resp.Authentication.PublicPaths, ", "))

	fmt.Fprintf(&b, "\nFEATURES\n")
	fmt.Fprintf(&b, "  queue=%v batch=%v coalescing=%v rate_limiting=%v traces=%v max_in_flight=%d l2_valkey=%v\n",
		resp.Features.QueueEnabled,
		resp.Features.BatchEnabled,
		resp.Features.CoalescingEnabled,
		resp.Features.RateLimitingEnabled,
		resp.Features.TracesEnabled,
		resp.Features.MaxInFlight,
		resp.Features.L2ValkeyConfigured,
	)

	fmt.Fprintf(&b, "\nLIMITS\n")
	fmt.Fprintf(&b, "  body:            %d bytes (10 MiB)\n", resp.Limits.MaxRequestBodyBytes)
	fmt.Fprintf(&b, "  /v1/embeddings:  up to %d inputs, %d total chars, user <= %d bytes (TEI chunk <= %d)\n",
		resp.Limits.EmbeddingsMaxInputs,
		resp.Limits.EmbeddingsMaxTotalChars,
		resp.Limits.EmbeddingsMaxUserBytes,
		resp.Limits.EmbeddingsTEIChunkSize,
	)
	fmt.Fprintf(&b, "  /v1/batch:       up to %d groups x %d inputs, %d chars/input\n",
		resp.Limits.V1BatchMaxGroups,
		resp.Limits.V1BatchMaxInputsPerGroup,
		resp.Limits.BatchMaxCharsPerInput,
	)
	fmt.Fprintf(&b, "  legacy batch:    up to %d inputs, %d chars/input\n",
		resp.Limits.LegacyBatchMaxInputs,
		resp.Limits.BatchMaxCharsPerInput,
	)
	renderBatchLimitsText(&b, resp.Limits)
	fmt.Fprintf(&b, "  cache delete:    up to %d inputs\n", resp.Limits.CacheDeleteMaxInputs)

	fmt.Fprintf(&b, "\nENDPOINTS\n")
	lastCategory := ""
	for _, ep := range resp.Endpoints {
		if ep.Category != lastCategory {
			fmt.Fprintf(&b, "  [%s]\n", ep.Category)
			lastCategory = ep.Category
		}
		stateTag := ""
		if !ep.Enabled {
			stateTag = " [disabled]"
		}
		fmt.Fprintf(&b, "    %-4s %-18s (%s)%s — %s\n", ep.Method, ep.Path, ep.Auth, stateTag, ep.Summary)
	}

	fmt.Fprintf(&b, "\nKEY HEADERS\n")
	for _, h := range resp.Headers {
		fmt.Fprintf(&b, "  %-34s [%s] %s\n", h.Name, h.Scope, h.Description)
	}

	fmt.Fprintf(&b, "\nERROR CODES\n")
	for _, eg := range resp.Errors {
		fmt.Fprintf(&b, "  %d  %-58s %s\n", eg.Status, strings.Join(eg.Codes, ", "), eg.Description)
	}

	fmt.Fprintf(&b, "\nQUICK START\n")
	for _, ex := range resp.QuickStart {
		fmt.Fprintf(&b, "  # %s\n  %s\n\n", ex.Title, ex.Command)
	}
	return b.String()
}

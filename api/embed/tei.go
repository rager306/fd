package embed

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fd-api/internal/reqctx"
)

const (
	expectedTEIEmbeddingDim  = 1024
	maxTEIResponseDrainBytes = 64 << 10
	maxTEIInfoResponseBytes  = 64 << 10
	maxTEIDeviceBytes        = 64
	maxTEIResponseBytes      = 16 << 20
	maxTEIBase64Len          = 64 << 10
	float32ExpMask           = 0x7f800000

	teiErrReasonTimeout       = "timeout"
	teiErrReasonHTTPError     = "http_error"
	teiErrReasonCircuitOpen   = "circuit_open"
	teiErrReasonModelMismatch = "model_mismatch"
	teiErrReasonTransport     = "transport"
)

// TEIInfo captures safe batching and token limits reported by TEI GET /info.
// Local model paths, commit SHAs, and internal URLs are intentionally excluded.
type TEIInfo struct {
	MaxBatchRequests   int    `json:"max_batch_requests"`
	MaxClientBatchSize int    `json:"max_client_batch_size"`
	MaxBatchTokens     int    `json:"max_batch_tokens"`
	MaxInputLength     int    `json:"max_input_length"`
	Device             string `json:"device,omitempty"`
}

// ErrWrongEmbeddingCount is returned when TEI responds with a different number
// of vectors than requested inputs.
var ErrWrongEmbeddingCount = errors.New("TEI returned wrong count")

// Default retry and circuit-breaker policy for the TEI client.
const (
	DefaultTEIRetryMaxAttempts        = 3
	DefaultTEIRetryBaseBackoff        = 10 * time.Millisecond
	DefaultTEICircuitFailureThreshold = 3
	DefaultTEICircuitCooldown         = 5 * time.Second
)

// TEIClientOptions configures retry and circuit-breaker behavior for a
// TEIClient. Zero or negative fields fall back to the DefaultTEI* values.
type TEIClientOptions struct {
	RetryMaxAttempts        int
	RetryBaseBackoff        time.Duration
	CircuitFailureThreshold int
	CircuitCooldown         time.Duration
}

// TEIClient calls a Text Embeddings Inference (TEI) OpenAI-compatible
// endpoint and converts its nested response into fd's [][]float32 interface.
type TEIClient struct {
	baseURL    string
	modelID    string
	httpClient *http.Client

	retryMaxAttempts        int
	retryBaseBackoff        time.Duration
	circuitFailureThreshold int
	circuitCooldown         time.Duration
	now                     func() time.Time
	sleep                   func(context.Context, time.Duration) error

	mu                   sync.Mutex
	consecutiveFailures  int
	circuitOpenUntil     time.Time
	circuitProbeInFlight bool
	omitRequestModel     atomic.Bool

	// Observability hooks — filled by WithObservers, may be nil.
	metrics struct {
		observeDuration  func(time.Duration)
		observeError     func(reason string)
		incInFlight      func()
		decInFlight      func()
		observeBatchFill func(inputs int)
	}
}

// Observers carries optional metrics hooks. Any nil field is a no-op.
type Observers struct {
	ObserveDuration  func(time.Duration)
	ObserveError     func(reason string)
	IncInFlight      func()
	DecInFlight      func()
	ObserveBatchFill func(inputs int)
}

// WithObservers installs metrics hooks. Returns the receiver for chaining.
// Pass Observers{} to detach all hooks.
func (c *TEIClient) WithObservers(obs Observers) *TEIClient {
	c.metrics.observeDuration = obs.ObserveDuration
	c.metrics.observeError = obs.ObserveError
	c.metrics.incInFlight = obs.IncInFlight
	c.metrics.decInFlight = obs.DecInFlight
	c.metrics.observeBatchFill = obs.ObserveBatchFill
	return c
}

// NewTEIClient returns a TEIClient for baseURL/modelID using the supplied
// HTTP client and the default retry and circuit-breaker policy.
func NewTEIClient(baseURL, modelID string, client *http.Client) *TEIClient {
	return NewTEIClientWithOptions(baseURL, modelID, client, TEIClientOptions{})
}

// NewTEIClientWithOptions returns a TEIClient configured with the supplied
// retry and circuit-breaker options. Zero or negative option fields fall back
// to the DefaultTEI* values. The caller owns the HTTP client's timeout and
// transport settings.
func NewTEIClientWithOptions(baseURL, modelID string, client *http.Client, opts TEIClientOptions) *TEIClient {
	if client == nil {
		client = http.DefaultClient
	}
	opts = normalizeTEIClientOptions(opts)
	return &TEIClient{
		baseURL:                 strings.TrimRight(baseURL, "/"),
		modelID:                 modelID,
		httpClient:              client,
		retryMaxAttempts:        opts.RetryMaxAttempts,
		retryBaseBackoff:        opts.RetryBaseBackoff,
		circuitFailureThreshold: opts.CircuitFailureThreshold,
		circuitCooldown:         opts.CircuitCooldown,
		now:                     time.Now,
		sleep:                   sleepWithContext,
	}
}

func normalizeTEIClientOptions(opts TEIClientOptions) TEIClientOptions {
	if opts.RetryMaxAttempts <= 0 {
		opts.RetryMaxAttempts = DefaultTEIRetryMaxAttempts
	}
	if opts.RetryBaseBackoff <= 0 {
		opts.RetryBaseBackoff = DefaultTEIRetryBaseBackoff
	}
	if opts.CircuitFailureThreshold <= 0 {
		opts.CircuitFailureThreshold = DefaultTEICircuitFailureThreshold
	}
	if opts.CircuitCooldown <= 0 {
		opts.CircuitCooldown = DefaultTEICircuitCooldown
	}
	return opts
}

// TEI OpenAI-compatible request
type teiRequest struct {
	Input          any    `json:"input"` // string OR []string (OpenAI spec)
	Model          string `json:"model,omitempty"`
	EncodingFormat string `json:"encoding_format,omitempty"`
	Truncate       bool   `json:"truncate"`
}

// TEI OpenAI-compatible response — NESTED structure (data[0].embedding)
type teiResponse struct {
	Object string            `json:"object"`
	Data   []teiEmbeddingObj `json:"data"`
	Model  string            `json:"model"`
	Usage  Usage             `json:"usage"`
}

type teiEmbeddingObj struct {
	Embedding json.RawMessage `json:"embedding"`
}

// FetchInfo queries TEI's lightweight GET /info endpoint to discover active
// batching and token limits (such as max_batch_requests and max_client_batch_size).
func (c *TEIClient) FetchInfo(ctx context.Context) (TEIInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/info", http.NoBody)
	if err != nil {
		return TEIInfo{}, fmt.Errorf("build TEI /info request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return TEIInfo{}, fmt.Errorf("fetch TEI /info: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxTEIResponseDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return TEIInfo{}, fmt.Errorf("TEI /info returned status %d", resp.StatusCode)
	}

	var payload struct {
		TEIInfo
		ModelID         string `json:"model_id"`
		ServedModelName string `json:"served_model_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTEIInfoResponseBytes)).Decode(&payload); err != nil {
		return TEIInfo{}, fmt.Errorf("decode TEI /info: %w", err)
	}
	info := payload.TEIInfo
	if info.MaxBatchRequests < 0 || info.MaxClientBatchSize < 0 || info.MaxBatchTokens < 0 || info.MaxInputLength < 0 {
		return TEIInfo{}, fmt.Errorf("TEI /info returned negative limit")
	}
	info.Device = strings.TrimSpace(info.Device)
	if len(info.Device) > maxTEIDeviceBytes {
		info.Device = ""
	}
	served := strings.TrimSpace(payload.ServedModelName)
	if served == "" {
		served = strings.TrimSpace(payload.ModelID)
	}
	if served != "" && c.modelID != "" {
		// TEI logs a WARN on every /embeddings request when "model" does not
		// match its served_model_name (e.g., local snapshot path under /data)
		// and recommends omitting "model" for single-model runtimes. Keep the
		// local path strictly internal and never expose it in TEIInfo.
		c.omitRequestModel.Store(served != c.modelID)
	}
	return info, nil
}

// Embed sends texts to TEI's OpenAI-compatible embeddings endpoint and
// returns the embedding vectors in response order.
func (c *TEIClient) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, fmt.Errorf("no texts provided")
	}
	// Send the FULL slice as TEI input. TEI accepts both single string and
	// []string via the OpenAI-compatible endpoint (the spec's "input" field
	// is defined as either). Previously this code used texts[0] only,
	// which silently dropped batch elements when the caller passed >1
	// input — see S01-R01 for the bug pattern. Fixed 2026-06 when fd v2
	// raised maxBatchSize from 32 to 128, which made the per-item
	// chunking in the handler start sending multi-element chunks.
	model := c.modelID
	if c.omitRequestModel.Load() {
		model = ""
	}
	reqBody := teiRequest{
		Input:          texts, // marshal as JSON []string when slice, single string when len==1
		Model:          model,
		EncodingFormat: EncodingFormatBase64,
		Truncate:       true,
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal error: %w", err)
	}

	isProbe, err := c.checkCircuitOpen()
	if err != nil {
		c.observeError(teiErrReasonCircuitOpen)
		return nil, err
	}

	c.reportBatchFill(len(texts))

	maxAttempts := c.retryMaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		embeddings, retriable, err := c.doEmbedRequest(ctx, jsonBody, len(texts))
		if err == nil {
			c.recordTEISuccess(isProbe)
			return embeddings, nil
		}
		lastErr = err
		if !retriable || attempt == maxAttempts {
			c.recordTEIFailure(ctx, isProbe, retriable, err)
			if retriable && attempt == maxAttempts {
				return nil, fmt.Errorf("TEI retry exhausted after %d attempts: %w", attempt, err)
			}
			return nil, err
		}
		if err := c.sleep(ctx, c.retryBackoff(attempt)); err != nil {
			c.recordTEIFailure(ctx, isProbe, false, err)
			return nil, fmt.Errorf("TEI retry backoff: %w", err)
		}
	}
	return nil, lastErr
}

func (c *TEIClient) doEmbedRequest(ctx context.Context, jsonBody []byte, expectedCount int) (embeddings [][]float32, retriable bool, err error) {
	started := time.Now()
	if c.metrics.incInFlight != nil {
		c.metrics.incInFlight()
		defer c.metrics.decInFlight()
	}
	defer func() {
		reqctx.RecordTEIAttempt(ctx, time.Since(started))
		c.recordDuration(started, err)
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/embeddings", bytes.NewReader(jsonBody))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if requestID := reqctx.RequestIDFromContext(ctx); requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return nil, false, err
		}
		return nil, true, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxTEIResponseDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, isRetriableTEIStatus(resp.StatusCode), fmt.Errorf("TEI returned status %d", resp.StatusCode)
	}

	embeddings, err = decodeTEIEmbeddings(resp.Body, expectedCount)
	if err != nil {
		return nil, false, err
	}

	return embeddings, false, nil
}

func decodeTEIEmbeddings(body io.Reader, expectedCount int) ([][]float32, error) {
	result := teiResponse{
		Data: make([]teiEmbeddingObj, 0, expectedCount),
	}
	if err := json.NewDecoder(io.LimitReader(body, maxTEIResponseBytes)).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode error: %w", err)
	}

	if len(result.Data) == 0 {
		return nil, fmt.Errorf("TEI returned empty data")
	}
	if len(result.Data) != expectedCount {
		return nil, fmt.Errorf("%w: expected %d, got %d", ErrWrongEmbeddingCount, expectedCount, len(result.Data))
	}

	embeddings := make([][]float32, len(result.Data))
	scratch := make([]byte, expectedTEIEmbeddingDim*4+4)
	for i, d := range result.Data {
		vec, err := decodeTEIVector(i, d.Embedding, &scratch)
		if err != nil {
			return nil, err
		}
		embeddings[i] = vec
	}

	return embeddings, nil
}

func decodeTEIVector(idx int, raw json.RawMessage, scratch *[]byte) ([]float32, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("decode error: missing embedding at index %d", idx)
	}
	switch trimmed[0] {
	case '"':
		return decodeTEIBase64Vector(idx, trimmed, scratch)
	case '[':
		return decodeTEIFloatVector(idx, trimmed)
	default:
		return nil, fmt.Errorf("decode error: unexpected embedding token at index %d", idx)
	}
}

func decodeTEIBase64Vector(idx int, trimmed []byte, scratch *[]byte) ([]float32, error) {
	if len(trimmed) < 2 || trimmed[len(trimmed)-1] != '"' {
		return nil, fmt.Errorf("decode error: unterminated base64 string at index %d", idx)
	}
	src := trimmed[1 : len(trimmed)-1]
	if bytes.IndexByte(src, '\\') >= 0 {
		var unescaped string
		if err := json.Unmarshal(trimmed, &unescaped); err != nil {
			return nil, fmt.Errorf("decode error: %w", err)
		}
		src = []byte(unescaped)
	}
	if len(src) > maxTEIBase64Len {
		return nil, fmt.Errorf("decode error: base64 payload exceeds limit at index %d", idx)
	}
	if needed := base64.StdEncoding.DecodedLen(len(src)); needed > len(*scratch) {
		*scratch = make([]byte, needed)
	}
	n, err := base64.StdEncoding.Decode(*scratch, src)
	if err != nil {
		return nil, fmt.Errorf("decode error: invalid base64 at index %d: %w", idx, err)
	}
	if n%4 != 0 {
		return nil, fmt.Errorf("decode error: invalid float32 byte length %d at index %d", n, idx)
	}
	dim := n / 4
	if dim != expectedTEIEmbeddingDim {
		return nil, fmt.Errorf("TEI returned wrong dimension at index %d: expected %d, got %d", idx, expectedTEIEmbeddingDim, dim)
	}

	buf := (*scratch)[:n]
	vec := make([]float32, expectedTEIEmbeddingDim)
	for j := range vec {
		bits := binary.LittleEndian.Uint32(buf[j*4 : j*4+4])
		if bits&float32ExpMask == float32ExpMask {
			return nil, fmt.Errorf("decode error: non-finite float32 value at index %d[%d]", idx, j)
		}
		vec[j] = math.Float32frombits(bits)
	}
	return vec, nil
}

func decodeTEIFloatVector(idx int, trimmed []byte) ([]float32, error) {
	vec := make([]float32, 0, expectedTEIEmbeddingDim)
	if err := json.Unmarshal(trimmed, &vec); err != nil {
		return nil, fmt.Errorf("decode error: %w", err)
	}
	if len(vec) != expectedTEIEmbeddingDim {
		return nil, fmt.Errorf("TEI returned wrong dimension at index %d: expected %d, got %d", idx, expectedTEIEmbeddingDim, len(vec))
	}
	return vec, nil
}

func isRetriableTEIStatus(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// recordDuration observes the latency of a single TEI call. err is used to
// also classify the failure reason for the metrics counter.
func (c *TEIClient) recordDuration(started time.Time, err error) {
	if c.metrics.observeDuration != nil {
		c.metrics.observeDuration(time.Since(started))
	}
	if err != nil {
		c.observeError(classifyTEIError(err))
	}
}

func (c *TEIClient) observeError(reason string) {
	if c.metrics.observeError != nil {
		c.metrics.observeError(reason)
	}
}

// classifyTEIError maps an error returned by embed.Embed to a canonical
// reason label for fd_tei_errors_total. Returns "transport" for anything
// not classifiable.
func classifyTEIError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return teiErrReasonTimeout
	case strings.Contains(msg, "TEI returned status"):
		return teiErrReasonHTTPError
	case strings.Contains(msg, "circuit open"):
		return teiErrReasonCircuitOpen
	case strings.Contains(msg, "wrong count"),
		strings.Contains(msg, "dimension"),
		strings.Contains(msg, "empty data"):
		return teiErrReasonModelMismatch
	}
	return teiErrReasonTransport
}

func (c *TEIClient) reportBatchFill(inputs int) {
	if c.metrics.observeBatchFill != nil && inputs > 0 {
		c.metrics.observeBatchFill(inputs)
	}
}

func (c *TEIClient) retryBackoff(attempt int) time.Duration {
	base := c.retryBaseBackoff
	if base <= 0 {
		return 0
	}
	backoff := base << max(attempt-1, 0)
	// Half-to-full jitter: the backoff still grows with each attempt, but
	// concurrent callers no longer wake in lockstep after a TEI blip, which
	// otherwise turns a short outage into a synchronized retry storm.
	return backoff/2 + time.Duration(rand.Int64N(int64(backoff/2)+1)) //nolint:gosec // G404: retry jitter only; unpredictability is not a security requirement
}

func (c *TEIClient) checkCircuitOpen() (isProbe bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.circuitOpenUntil.IsZero() {
		return false, nil
	}
	if c.circuitProbeInFlight {
		return false, fmt.Errorf("TEI circuit open until %s after %d consecutive retriable failures (probe in flight)", c.circuitOpenUntil.Format(time.RFC3339Nano), c.consecutiveFailures)
	}
	now := c.now()
	if now.Before(c.circuitOpenUntil) {
		return false, fmt.Errorf("TEI circuit open until %s after %d consecutive retriable failures", c.circuitOpenUntil.Format(time.RFC3339Nano), c.consecutiveFailures)
	}
	c.circuitProbeInFlight = true
	return true, nil
}

func (c *TEIClient) recordTEISuccess(isProbe bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.circuitProbeInFlight && !isProbe {
		return
	}
	c.consecutiveFailures = 0
	c.circuitOpenUntil = time.Time{}
	c.circuitProbeInFlight = false
}

func isInconclusiveTEIError(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (c *TEIClient) recordTEIFailure(ctx context.Context, isProbe, retriable bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ownsProbe := isProbe && c.circuitProbeInFlight
	if ownsProbe {
		c.circuitProbeInFlight = false
	}
	if !retriable {
		if !ownsProbe {
			return
		}
		if isInconclusiveTEIError(ctx, err) {
			c.circuitOpenUntil = c.now().Add(c.circuitCooldown)
			return
		}
		c.consecutiveFailures = 0
		c.circuitOpenUntil = time.Time{}
		return
	}
	c.consecutiveFailures++
	if c.circuitFailureThreshold > 0 && c.consecutiveFailures >= c.circuitFailureThreshold {
		c.circuitOpenUntil = c.now().Add(c.circuitCooldown)
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

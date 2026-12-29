package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	maxMissLineBytes    = 12 << 20
	maxErrorBodyBytes   = 64 << 10
	maxIngestRespBytes  = 1 << 20
	defaultRetryRetries = 3
)

var retryBaseDelay = 500 * time.Millisecond

type apiHTTPError struct {
	Op         string
	StatusCode int
	Code       string
	Type       string
}

func (e *apiHTTPError) Error() string {
	parts := []string{e.Op, fmt.Sprintf("HTTP %d", e.StatusCode)}
	if e.Code != "" {
		parts = append(parts, "error.code="+e.Code)
	}
	if e.Type != "" {
		parts = append(parts, "error.type="+e.Type)
	}
	return strings.Join(parts, " ")
}

type missRecord struct {
	Type   string `json:"type"`
	Digest string `json:"digest"`
	Text   string `json:"text"`
}

type ingestRecord struct {
	Type      string `json:"type"`
	Digest    string `json:"digest"`
	Embedding string `json:"embedding"`
}

type ingestPayload struct {
	Canaries []ingestRecord
	Misses   []ingestRecord
	UseGzip  bool
}

type parityReport struct {
	Checked       int     `json:"checked"`
	MinCosine     float64 `json:"min_cosine"`
	MaxL2Diff     float64 `json:"max_l2_diff"`
	Passed        bool    `json:"passed"`
	FailureReason string  `json:"failure_reason,omitempty"`
}

type ingestSummary struct {
	BatchID         string       `json:"batch_id"`
	Status          string       `json:"status"`
	Parity          parityReport `json:"parity"`
	VectorsIngested int          `json:"vectors_ingested"`
	RemainingMisses int          `json:"remaining_misses"`
	OutputFileID    string       `json:"output_file_id,omitempty"`
}

type batchStatus struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	OutputFileID string `json:"output_file_id,omitempty"`
}

type spooledMisses struct {
	Path     string
	Canaries []missRecord
	Misses   int
}

func (s *spooledMisses) close() {
	if s == nil || s.Path == "" {
		return
	}
	_ = os.Remove(s.Path)
	s.Path = ""
}

type fdClient struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	timeout    time.Duration
}

func newHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func newFDClient(baseURL, apiKey string, timeout time.Duration) *fdClient {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &fdClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		apiKey:     apiKey,
		httpClient: newHTTPClient(),
		timeout:    timeout,
	}
}

func setBearer(req *http.Request, apiKey string) {
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
}

func errorMetadata(body []byte) string {
	var parsed struct {
		Error struct {
			Type any `json:"type"`
			Code any `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	var parts []string
	for _, pair := range []struct {
		name  string
		value any
	}{
		{name: "type", value: parsed.Error.Type},
		{name: "code", value: parsed.Error.Code},
	} {
		switch v := pair.value.(type) {
		case string:
			if v != "" {
				parts = append(parts, "error."+pair.name+"="+truncateText(v, 64))
			}
		case float64:
			parts = append(parts, "error."+pair.name+"="+strconv.FormatFloat(v, 'f', -1, 64))
		}
	}
	return strings.Join(parts, " ")
}

func sanitizedHTTPError(op string, statusCode int, body []byte) *apiHTTPError {
	out := &apiHTTPError{Op: op, StatusCode: statusCode}
	for _, part := range strings.Fields(errorMetadata(body)) {
		if strings.HasPrefix(part, "error.code=") {
			out.Code = strings.TrimPrefix(part, "error.code=")
		} else if strings.HasPrefix(part, "error.type=") {
			out.Type = strings.TrimPrefix(part, "error.type=")
		}
	}
	return out
}

func readErrorBody(resp *http.Response) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	_ = resp.Body.Close()
	return body
}

func truncateText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit]
}

func retryOperation(ctx context.Context, retries int, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == retries || !isRetryable(err) {
			return err
		}
		delay := retryBaseDelay * time.Duration(1<<attempt)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}

func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var apiErr *apiHTTPError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	return true
}

func requestContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, timeout)
}

type missesDownload struct {
	client   *fdClient
	batchID  string
	file     *os.File
	canaries []missRecord
	misses   int
}

func fetchMisses(ctx context.Context, client *fdClient, batchID string) (*spooledMisses, error) {
	f, err := os.CreateTemp("", "fd-burst-misses-*.ndjson")
	if err != nil {
		return nil, fmt.Errorf("create misses spool: %w", err)
	}
	path := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()

	download := &missesDownload{client: client, batchID: batchID, file: f}
	if err := download.fetch(ctx); err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close misses spool: %w", err)
	}
	cleanup = false
	return &spooledMisses{Path: path, Canaries: download.canaries, Misses: download.misses}, nil
}

func (d *missesDownload) fetch(ctx context.Context) error {
	return retryOperation(ctx, defaultRetryRetries, func() error {
		return d.attempt(ctx)
	})
}

func (d *missesDownload) reset() error {
	if _, err := d.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := d.file.Truncate(0); err != nil {
		return err
	}
	d.canaries = nil
	d.misses = 0
	return nil
}

func (d *missesDownload) attempt(ctx context.Context) error {
	if err := d.reset(); err != nil {
		return err
	}
	spec := batchRequestSpec{
		method:       http.MethodGet,
		batchID:      d.batchID,
		suffix:       "/misses",
		accept:       "application/x-ndjson",
		requestLabel: "GET /v1/batches/" + d.batchID + "/misses",
		errorOp:      "GET /misses",
		timeout:      max(d.client.timeout, 120*time.Second),
	}
	return d.client.withBatchResponse(ctx, spec, d.scan)
}

func (d *missesDownload) scan(body io.Reader) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxMissLineBytes)
	for scanner.Scan() {
		if err := d.consumeLine(scanner.Bytes()); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("GET /misses stream: %w", err)
	}
	return nil
}

func (d *missesDownload) consumeLine(line []byte) error {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}
	var rec missRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return fmt.Errorf("GET /misses: malformed NDJSON: %w", err)
	}
	if rec.Type == recordCanary {
		d.canaries = append(d.canaries, rec)
		return nil
	}
	if _, err := d.file.Write(line); err != nil {
		return fmt.Errorf("spool misses: %w", err)
	}
	if _, err := d.file.WriteString("\n"); err != nil {
		return fmt.Errorf("spool misses: %w", err)
	}
	d.misses++
	return nil
}

var errStopMissWindow = errors.New("stop miss window")

type missWindow struct {
	size    int
	records []missRecord
	fn      func([]missRecord) (bool, error)
}

func forEachMissWindow(path string, windowSize int, fn func([]missRecord) (bool, error)) error {
	if windowSize < 1 {
		windowSize = 1
	}
	f, err := os.Open(path) //nolint:gosec // G304: path is a temp spool created by this process
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	window := &missWindow{
		size:    windowSize,
		records: make([]missRecord, 0, min(windowSize, 2000)),
		fn:      fn,
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64<<10), maxMissLineBytes)
	for scanner.Scan() {
		if err := window.read(scanner.Bytes()); err != nil {
			return window.readResult(err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read spooled misses: %w", err)
	}
	return window.finish()
}

func (w *missWindow) read(line []byte) error {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}
	var rec missRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return fmt.Errorf("read spooled misses: malformed NDJSON: %w", err)
	}
	w.records = append(w.records, rec)
	if len(w.records) < w.size {
		return nil
	}
	stop, err := w.emit()
	if err != nil {
		return err
	}
	if stop {
		return errStopMissWindow
	}
	return nil
}

func (w *missWindow) readResult(err error) error {
	if errors.Is(err, errStopMissWindow) {
		return nil
	}
	return err
}

func (w *missWindow) emit() (bool, error) {
	stop, err := w.fn(w.records)
	w.records = w.records[:0]
	return stop, err
}

func (w *missWindow) finish() error {
	if len(w.records) == 0 {
		return nil
	}
	_, err := w.emit()
	return err
}

func (c *fdClient) postIngest(ctx context.Context, batchID string, payload ingestPayload) (*ingestSummary, error) {
	body, err := encodeIngestPayload(payload)
	if err != nil {
		return nil, err
	}
	post := &ingestPost{client: c, batchID: batchID, body: body, useGzip: payload.UseGzip}
	summary, err := post.sendWithRetry(ctx)
	if err != nil {
		return post.recoverConflict(ctx, err)
	}
	return summary, nil
}

type ingestPost struct {
	client  *fdClient
	batchID string
	body    []byte
	useGzip bool
}

func (p *ingestPost) sendWithRetry(ctx context.Context) (*ingestSummary, error) {
	var summary *ingestSummary
	err := retryOperation(ctx, 1, func() error {
		parsed, err := p.attempt(ctx)
		if err != nil {
			return err
		}
		summary = parsed
		return nil
	})
	return summary, err
}

func (p *ingestPost) attempt(ctx context.Context) (*ingestSummary, error) {
	spec := batchRequestSpec{
		method:       http.MethodPost,
		batchID:      p.batchID,
		suffix:       "/ingest",
		body:         bytes.NewReader(p.body),
		contentType:  "application/x-ndjson",
		gzip:         p.useGzip,
		requestLabel: "POST /v1/batches/" + p.batchID + "/ingest",
		errorOp:      "POST /ingest",
		timeout:      max(p.client.timeout, 180*time.Second),
	}
	var summary *ingestSummary
	err := p.client.withBatchResponse(ctx, spec, func(body io.Reader) error {
		parsed, err := decodeIngestResponse(body)
		if err != nil {
			return err
		}
		summary = parsed
		return nil
	})
	return summary, err
}

func decodeIngestResponse(body io.Reader) (*ingestSummary, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxIngestRespBytes))
	if err != nil {
		return nil, fmt.Errorf("read POST /ingest response: %w", err)
	}
	var parsed ingestSummary
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode POST /ingest response: %w", err)
	}
	return &parsed, nil
}

func (p *ingestPost) recoverConflict(ctx context.Context, err error) (*ingestSummary, error) {
	var apiErr *apiHTTPError
	if !errors.As(err, &apiErr) {
		return nil, err
	}
	if apiErr.StatusCode != http.StatusConflict {
		return nil, err
	}
	status, statusErr := fetchBatchStatus(ctx, p.client, p.batchID)
	if statusErr != nil {
		return nil, err
	}
	if status.Status != statusCompleted {
		return nil, err
	}
	return &ingestSummary{
		BatchID:         p.batchID,
		Status:          statusCompleted,
		RemainingMisses: 0,
		OutputFileID:    status.OutputFileID,
	}, nil
}

func encodeIngestPayload(payload ingestPayload) ([]byte, error) {
	var buf bytes.Buffer
	writer, closeWriter, err := newIngestWriter(&buf, payload.UseGzip)
	if err != nil {
		return nil, err
	}
	if err := writeIngestRecords(writer, payload.Canaries, payload.Misses); err != nil {
		return nil, err
	}
	if err := closeWriter(); err != nil {
		return nil, fmt.Errorf("encode ingest body: %w", err)
	}
	return buf.Bytes(), nil
}

func newIngestWriter(buf *bytes.Buffer, useGzip bool) (io.Writer, func() error, error) {
	if !useGzip {
		return buf, func() error { return nil }, nil
	}
	gz, err := gzip.NewWriterLevel(buf, gzip.BestCompression)
	if err != nil {
		return nil, nil, fmt.Errorf("encode ingest body: %w", err)
	}
	return gz, gz.Close, nil
}

func writeIngestRecords(w io.Writer, groups ...[]ingestRecord) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, group := range groups {
		if err := encodeIngestGroup(enc, group); err != nil {
			return err
		}
	}
	return nil
}

func encodeIngestGroup(enc *json.Encoder, records []ingestRecord) error {
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			return fmt.Errorf("encode ingest body: %w", err)
		}
	}
	return nil
}

func fetchBatchStatus(ctx context.Context, client *fdClient, batchID string) (*batchStatus, error) {
	var status *batchStatus
	err := retryOperation(ctx, defaultRetryRetries, func() error {
		parsed, err := getBatchStatus(ctx, client, batchID)
		if err != nil {
			return err
		}
		status = parsed
		return nil
	})
	return status, err
}

type batchRequestSpec struct {
	method       string
	batchID      string
	suffix       string
	body         io.Reader
	accept       string
	contentType  string
	gzip         bool
	requestLabel string
	errorOp      string
	timeout      time.Duration
}

func (c *fdClient) withBatchResponse(ctx context.Context, spec batchRequestSpec, handle func(io.Reader) error) error {
	reqCtx, cancel := requestContext(ctx, spec.timeout)
	defer cancel()
	endpoint := c.baseURL + "/v1/batches/" + url.PathEscape(spec.batchID) + spec.suffix
	req, err := http.NewRequestWithContext(reqCtx, spec.method, endpoint, spec.body) //nolint:gosec // G704: fd-url is operator-configured CLI input
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if spec.accept != "" {
		req.Header.Set("Accept", spec.accept)
	}
	if spec.contentType != "" {
		req.Header.Set("Content-Type", spec.contentType)
	}
	if spec.gzip {
		req.Header.Set("Content-Encoding", "gzip")
	}
	setBearer(req, c.apiKey)
	resp, err := c.httpClient.Do(req) //nolint:gosec // G704: fd-url is operator-configured CLI input
	if err != nil {
		return fmt.Errorf("%s: %w", spec.requestLabel, err)
	}
	if resp.StatusCode != http.StatusOK {
		return sanitizedHTTPError(spec.errorOp, resp.StatusCode, readErrorBody(resp))
	}
	defer func() { _ = resp.Body.Close() }()
	return handle(resp.Body)
}

func getBatchStatus(ctx context.Context, client *fdClient, batchID string) (*batchStatus, error) {
	spec := batchRequestSpec{
		method:       http.MethodGet,
		batchID:      batchID,
		accept:       "application/json",
		requestLabel: "GET /v1/batches/" + batchID,
		errorOp:      "GET /batch",
		timeout:      max(client.timeout, 60*time.Second),
	}
	var status *batchStatus
	err := client.withBatchResponse(ctx, spec, func(body io.Reader) error {
		raw, err := io.ReadAll(io.LimitReader(body, maxIngestRespBytes))
		if err != nil {
			return fmt.Errorf("read GET /batch response: %w", err)
		}
		var parsed batchStatus
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return fmt.Errorf("decode GET /batch response: %w", err)
		}
		status = &parsed
		return nil
	})
	return status, err
}

func verifyCompleted(summary *ingestSummary) error {
	if summary == nil {
		return errors.New("ingest returned no summary")
	}
	if summary.Status != statusCompleted {
		return fmt.Errorf("batch did not complete (status=%s, remaining_misses=%d)", summary.Status, summary.RemainingMisses)
	}
	if summary.RemainingMisses != 0 {
		return fmt.Errorf("batch reported completed with remaining_misses=%d", summary.RemainingMisses)
	}
	return nil
}

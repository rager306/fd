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

//nolint:gocyclo // streaming retries and error classification are kept together for auditability.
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

	var canaries []missRecord
	misses := 0
	endpoint := client.baseURL + "/v1/batches/" + url.PathEscape(batchID) + "/misses"
	effectiveTimeout := max(client.timeout, 120*time.Second)

	err = retryOperation(ctx, defaultRetryRetries, func() error {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
		canaries = nil
		misses = 0

		reqCtx, cancel := requestContext(ctx, effectiveTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, http.NoBody) //nolint:gosec // G704: fd-url is operator-configured CLI input
		if err != nil {
			return fmt.Errorf("build GET misses request: %w", err)
		}
		req.Header.Set("Accept", "application/x-ndjson")
		setBearer(req, client.apiKey)

		resp, err := client.httpClient.Do(req) //nolint:gosec // G704: fd-url is operator-configured CLI input
		if err != nil {
			return fmt.Errorf("GET /v1/batches/%s/misses: %w", batchID, err)
		}
		if resp.StatusCode != http.StatusOK {
			return sanitizedHTTPError("GET /misses", resp.StatusCode, readErrorBody(resp))
		}
		defer func() { _ = resp.Body.Close() }()

		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64<<10), maxMissLineBytes)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var rec missRecord
			if err := json.Unmarshal(line, &rec); err != nil {
				return fmt.Errorf("GET /misses: malformed NDJSON: %w", err)
			}
			if rec.Type == recordCanary {
				canaries = append(canaries, rec)
				continue
			}
			if _, err := f.Write(line); err != nil {
				return fmt.Errorf("spool misses: %w", err)
			}
			if _, err := f.WriteString("\n"); err != nil {
				return fmt.Errorf("spool misses: %w", err)
			}
			misses++
		}
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("GET /misses stream: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close misses spool: %w", err)
	}
	cleanup = false
	return &spooledMisses{Path: path, Canaries: canaries, Misses: misses}, nil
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

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64<<10), maxMissLineBytes)
	window := make([]missRecord, 0, min(windowSize, 2000))
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec missRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return fmt.Errorf("read spooled misses: malformed NDJSON: %w", err)
		}
		window = append(window, rec)
		if len(window) >= windowSize {
			stop, err := fn(window)
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
			window = window[:0]
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read spooled misses: %w", err)
	}
	if len(window) > 0 {
		_, err := fn(window)
		return err
	}
	return nil
}

//nolint:gocyclo // ingest encoding, retry, and 409 recovery form one checkpoint contract.
func postIngest(ctx context.Context, client *fdClient, batchID string, canaries, misses []ingestRecord, useGzip bool) (*ingestSummary, error) {
	var buf bytes.Buffer
	var w io.Writer = &buf
	var gz *gzip.Writer
	if useGzip {
		var err error
		gz, err = gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err != nil {
			return nil, fmt.Errorf("encode ingest body: %w", err)
		}
		w = gz
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, rec := range canaries {
		if err := enc.Encode(rec); err != nil {
			return nil, fmt.Errorf("encode ingest body: %w", err)
		}
	}
	for _, rec := range misses {
		if err := enc.Encode(rec); err != nil {
			return nil, fmt.Errorf("encode ingest body: %w", err)
		}
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			return nil, fmt.Errorf("encode ingest body: %w", err)
		}
	}
	endpoint := client.baseURL + "/v1/batches/" + url.PathEscape(batchID) + "/ingest"
	effectiveTimeout := max(client.timeout, 180*time.Second)
	var summary *ingestSummary
	err := retryOperation(ctx, 1, func() error {
		reqCtx, cancel := requestContext(ctx, effectiveTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(buf.Bytes())) //nolint:gosec // G704: fd-url is operator-configured CLI input
		if err != nil {
			return fmt.Errorf("build POST ingest request: %w", err)
		}
		req.Header.Set("Content-Type", "application/x-ndjson")
		if useGzip {
			req.Header.Set("Content-Encoding", "gzip")
		}
		setBearer(req, client.apiKey)

		resp, err := client.httpClient.Do(req) //nolint:gosec // G704: fd-url is operator-configured CLI input
		if err != nil {
			return fmt.Errorf("POST /v1/batches/%s/ingest: %w", batchID, err)
		}
		if resp.StatusCode != http.StatusOK {
			return sanitizedHTTPError("POST /ingest", resp.StatusCode, readErrorBody(resp))
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxIngestRespBytes))
		_ = resp.Body.Close()
		if err != nil {
			return fmt.Errorf("read POST /ingest response: %w", err)
		}
		var parsed ingestSummary
		if err := json.Unmarshal(body, &parsed); err != nil {
			return fmt.Errorf("decode POST /ingest response: %w", err)
		}
		summary = &parsed
		return nil
	})
	if err != nil {
		var apiErr *apiHTTPError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
			status, statusErr := fetchBatchStatus(ctx, client, batchID)
			if statusErr == nil && status.Status == statusCompleted {
				return &ingestSummary{
					BatchID:         batchID,
					Status:          statusCompleted,
					RemainingMisses: 0,
					OutputFileID:    status.OutputFileID,
				}, nil
			}
		}
		return nil, err
	}
	return summary, nil
}

func fetchBatchStatus(ctx context.Context, client *fdClient, batchID string) (*batchStatus, error) {
	endpoint := client.baseURL + "/v1/batches/" + url.PathEscape(batchID)
	var status *batchStatus
	err := retryOperation(ctx, defaultRetryRetries, func() error {
		reqCtx, cancel := requestContext(ctx, max(client.timeout, 60*time.Second))
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, http.NoBody) //nolint:gosec // G704: fd-url is operator-configured CLI input
		if err != nil {
			return fmt.Errorf("build GET batch request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		setBearer(req, client.apiKey)
		resp, err := client.httpClient.Do(req) //nolint:gosec // G704: fd-url is operator-configured CLI input
		if err != nil {
			return fmt.Errorf("GET /v1/batches/%s: %w", batchID, err)
		}
		if resp.StatusCode != http.StatusOK {
			return sanitizedHTTPError("GET /batch", resp.StatusCode, readErrorBody(resp))
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxIngestRespBytes))
		_ = resp.Body.Close()
		if err != nil {
			return fmt.Errorf("read GET /batch response: %w", err)
		}
		var parsed batchStatus
		if err := json.Unmarshal(body, &parsed); err != nil {
			return fmt.Errorf("decode GET /batch response: %w", err)
		}
		status = &parsed
		return nil
	})
	if err != nil {
		return nil, err
	}
	return status, nil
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

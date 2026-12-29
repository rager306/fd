package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeFDState struct {
	mu             sync.Mutex
	canaries       []missRecord
	misses         []missRecord
	remaining      int
	status         string
	outputFileID   string
	parity         parityReport
	rejectParity   bool
	conflict       bool
	failMisses     int
	getRequests    int
	ingestRequests int
	ingestBodies   [][]ingestRecord
	ingestGzip     []bool
	authHeaders    []string
}

type fakeIngestKind int

const (
	fakeIngestOK fakeIngestKind = iota
	fakeIngestReject
	fakeIngestConflict
)

type fakeIngestOutcome struct {
	kind    fakeIngestKind
	summary ingestSummary
}

func newFakeFDServer(t *testing.T, state *fakeFDState) *httptest.Server {
	t.Helper()
	state.applyDefaults()
	srv := httptest.NewServer(http.HandlerFunc(state.serveHTTP))
	t.Cleanup(srv.Close)
	return srv
}

func (s *fakeFDState) applyDefaults() {
	s.defaultCanaries()
	s.defaultRemaining()
	s.defaultStatus()
	s.defaultParity()
}

func (s *fakeFDState) defaultCanaries() {
	if s.canaries == nil {
		s.canaries = []missRecord{{Type: "canary", Digest: "c1", Text: "canary one"}}
	}
}

func (s *fakeFDState) defaultRemaining() {
	if s.remaining != 0 {
		return
	}
	if len(s.misses) > 0 {
		s.remaining = len(s.misses)
	}
}

func (s *fakeFDState) defaultStatus() {
	if s.status == "" {
		s.status = "in_progress"
	}
}

func (s *fakeFDState) defaultParity() {
	if s.parity.Checked == 0 {
		s.parity = parityReport{Checked: 32, MinCosine: 0.9999, MaxL2Diff: 0.0001, Passed: true}
	}
}

func (s *fakeFDState) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.recordAuth(r)
	if r.Method == http.MethodGet {
		s.serveGet(w, r)
		return
	}
	if r.Method == http.MethodPost {
		s.servePost(w, r)
		return
	}
	http.NotFound(w, r)
}

func (s *fakeFDState) recordAuth(r *http.Request) {
	s.mu.Lock()
	s.authHeaders = append(s.authHeaders, r.Header.Get("Authorization"))
	s.mu.Unlock()
}

func (s *fakeFDState) serveGet(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/misses") {
		s.handleMisses(w)
		return
	}
	if strings.Contains(r.URL.Path, "/v1/batches/") {
		s.handleBatchStatus(w)
		return
	}
	http.NotFound(w, r)
}

func (s *fakeFDState) servePost(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/ingest") {
		s.handleIngest(w, r)
		return
	}
	http.NotFound(w, r)
}

func (s *fakeFDState) handleMisses(w http.ResponseWriter) {
	s.mu.Lock()
	s.getRequests++
	if s.failMisses > 0 {
		s.failMisses--
		s.mu.Unlock()
		writeUnavailableMisses(w)
		return
	}
	lines := append([]missRecord{}, s.canaries...)
	lines = append(lines, s.misses...)
	s.mu.Unlock()
	writeMissLines(w, lines)
}

func writeUnavailableMisses(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`{"error":{"type":"overloaded_error","code":"model_overloaded","message":"retry"}}`))
}

func writeMissLines(w http.ResponseWriter, lines []missRecord) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	enc := json.NewEncoder(w)
	for _, line := range lines {
		_ = enc.Encode(line)
	}
}

func (s *fakeFDState) handleIngest(w http.ResponseWriter, r *http.Request) {
	gzipEncoded := r.Header.Get("Content-Encoding") == "gzip"
	s.mu.Lock()
	s.ingestRequests++
	s.ingestGzip = append(s.ingestGzip, gzipEncoded)
	s.mu.Unlock()
	records, err := decodeFakeIngestBody(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	writeFakeIngestOutcome(w, s.recordIngest(records))
}

func decodeFakeIngestBody(r *http.Request) ([]ingestRecord, error) {
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer func() { _ = gz.Close() }()
		body = gz
	}
	return scanFakeIngest(body)
}

func scanFakeIngest(body io.Reader) ([]ingestRecord, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var records []ingestRecord
	for scanner.Scan() {
		if err := appendFakeIngestLine(&records, scanner.Bytes()); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

func appendFakeIngestLine(out *[]ingestRecord, raw []byte) error {
	line := bytes.TrimSpace(raw)
	if len(line) == 0 {
		return nil
	}
	var rec ingestRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return err
	}
	*out = append(*out, rec)
	return nil
}

func (s *fakeFDState) recordIngest(records []ingestRecord) fakeIngestOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ingestBodies = append(s.ingestBodies, records)
	if s.rejectParity {
		return fakeIngestOutcome{kind: fakeIngestReject}
	}
	if s.conflict {
		return fakeIngestOutcome{kind: fakeIngestConflict}
	}
	s.updateProgressLocked(records)
	return fakeIngestOutcome{kind: fakeIngestOK, summary: s.buildSummaryLocked(records)}
}

func (s *fakeFDState) updateProgressLocked(records []ingestRecord) {
	s.remaining -= countMissRecords(records)
	if s.remaining <= 0 {
		s.completeLocked()
		return
	}
	s.status = "in_progress"
}

func (s *fakeFDState) completeLocked() {
	s.remaining = 0
	s.status = statusCompleted
	if s.outputFileID == "" {
		s.outputFileID = "file_out"
	}
}

func (s *fakeFDState) buildSummaryLocked(records []ingestRecord) ingestSummary {
	return ingestSummary{
		BatchID:         "batch_test",
		Status:          s.status,
		Parity:          s.parity,
		VectorsIngested: countMissRecords(records),
		RemainingMisses: s.remaining,
		OutputFileID:    s.outputFileID,
	}
}

func countMissRecords(records []ingestRecord) int {
	count := 0
	for _, rec := range records {
		if rec.Type != recordCanary {
			count++
		}
	}
	return count
}

func writeFakeIngestOutcome(w http.ResponseWriter, outcome fakeIngestOutcome) {
	w.Header().Set("Content-Type", "application/json")
	switch outcome.kind {
	case fakeIngestReject:
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"parity_mismatch","message":"RAW SENSITIVE CUSTOMER TEXT 422"}}`))
	case fakeIngestConflict:
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"type":"conflict","code":"batch_already_completed","message":"RAWNESS"}}`))
	default:
		_ = json.NewEncoder(w).Encode(outcome.summary)
	}
}

func (s *fakeFDState) handleBatchStatus(w http.ResponseWriter) {
	s.mu.Lock()
	status := batchStatus{ID: "batch_test", Status: s.status, OutputFileID: s.outputFileID}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	retryBaseDelay = 10 * time.Millisecond
	os.Exit(m.Run())
}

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

//nolint:gocyclo // fake FD server intentionally covers misses, status, gzip ingest, and conflict paths.
func newFakeFDServer(t *testing.T, state *fakeFDState) *httptest.Server {
	t.Helper()
	if state.canaries == nil {
		state.canaries = []missRecord{{Type: "canary", Digest: "c1", Text: "canary one"}}
	}
	if state.remaining == 0 && len(state.misses) > 0 {
		state.remaining = len(state.misses)
	}
	if state.status == "" {
		state.status = "in_progress"
	}
	if state.parity.Checked == 0 {
		state.parity = parityReport{Checked: 32, MinCosine: 0.9999, MaxL2Diff: 0.0001, Passed: true}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		state.authHeaders = append(state.authHeaders, r.Header.Get("Authorization"))
		state.mu.Unlock()

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/misses"):
			state.mu.Lock()
			state.getRequests++
			if state.failMisses > 0 {
				state.failMisses--
				state.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"type":"overloaded_error","code":"model_overloaded","message":"retry"}}`))
				return
			}
			lines := append([]missRecord{}, state.canaries...)
			lines = append(lines, state.misses...)
			state.mu.Unlock()
			w.Header().Set("Content-Type", "application/x-ndjson")
			enc := json.NewEncoder(w)
			for _, line := range lines {
				_ = enc.Encode(line)
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ingest"):
			state.mu.Lock()
			state.ingestRequests++
			state.ingestGzip = append(state.ingestGzip, r.Header.Get("Content-Encoding") == "gzip")
			state.mu.Unlock()

			body := r.Body
			if r.Header.Get("Content-Encoding") == "gzip" {
				gz, err := gzip.NewReader(r.Body)
				if err != nil {
					http.Error(w, "bad gzip", http.StatusBadRequest)
					return
				}
				body = gz
			}
			var records []ingestRecord
			scanner := bufio.NewScanner(body)
			scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
			for scanner.Scan() {
				line := bytes.TrimSpace(scanner.Bytes())
				if len(line) == 0 {
					continue
				}
				var rec ingestRecord
				if err := json.Unmarshal(line, &rec); err != nil {
					http.Error(w, "bad json", http.StatusBadRequest)
					return
				}
				records = append(records, rec)
			}
			if gzCloser, ok := body.(interface{ Close() error }); ok {
				_ = gzCloser.Close()
			}

			state.mu.Lock()
			state.ingestBodies = append(state.ingestBodies, records)
			reject := state.rejectParity
			conflict := state.conflict
			if !reject && !conflict {
				missCount := 0
				for _, rec := range records {
					if rec.Type != "canary" {
						missCount++
					}
				}
				state.remaining -= missCount
				if state.remaining <= 0 {
					state.remaining = 0
					state.status = "completed"
					if state.outputFileID == "" {
						state.outputFileID = "file_out"
					}
				} else {
					state.status = "in_progress"
				}
			}
			summary := ingestSummary{
				BatchID:         "batch_test",
				Status:          state.status,
				Parity:          state.parity,
				VectorsIngested: 0,
				RemainingMisses: state.remaining,
				OutputFileID:    state.outputFileID,
			}
			if !reject && !conflict {
				for _, rec := range records {
					if rec.Type != "canary" {
						summary.VectorsIngested++
					}
				}
			}
			state.mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			if reject {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"parity_mismatch","message":"RAW SENSITIVE CUSTOMER TEXT 422"}}`))
				return
			}
			if conflict {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"type":"conflict","code":"batch_already_completed","message":"RAWNESS"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(summary)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v1/batches/"):
			state.mu.Lock()
			status := batchStatus{ID: "batch_test", Status: state.status, OutputFileID: state.outputFileID}
			state.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(status)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newFakeTEIServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embed" {
			http.NotFound(w, r)
			return
		}
		var payload struct {
			Inputs []string `json:"inputs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		vecs := make([][]float64, len(payload.Inputs))
		for i := range vecs {
			vec := make([]float64, 1024)
			for j := range vec {
				vec[j] = 0.03125
			}
			vecs[i] = vec
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(vecs)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type fakeColabRunner struct {
	mu    sync.Mutex
	calls [][]string
	runFn func(ctx context.Context, args []string) (string, string, error)
}

func (f *fakeColabRunner) Run(ctx context.Context, args ...string) (stdoutText, stderrText string, err error) {
	copied := append([]string(nil), args...)
	f.mu.Lock()
	f.calls = append(f.calls, copied)
	f.mu.Unlock()
	if f.runFn != nil {
		return f.runFn(ctx, copied)
	}
	return "", "", nil
}

func (f *fakeColabRunner) Calls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

func (f *fakeColabRunner) count(name string) int {
	n := 0
	for _, call := range f.Calls() {
		if len(call) > 0 && call[0] == name {
			n++
		}
	}
	return n
}

func formatColabUsage(balance float64, active int) string {
	return fmt.Sprintf("Current balance: %.2f compute units\nUsage rate: 0.00/hr\nActive assignments: %d\n", balance, active)
}

func colabTestPaths(t *testing.T) (binary, adc, lock string) {
	t.Helper()
	dir := t.TempDir()
	binary = filepath.Join(dir, "colab")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // G306: executable Colab test shim
		t.Fatal(err)
	}
	adc = filepath.Join(dir, "adc.json")
	if err := os.WriteFile(adc, []byte(`{"dummy":"not-read"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lock = filepath.Join(dir, "colab-gpu.lock")
	return binary, adc, lock
}

func colabArgs(fdURL, binary, adc, lock string, extra ...string) []string {
	args := make([]string, 0, 18+len(extra))
	args = append(args,
		"--provider", "colab",
		"--fd-url", fdURL,
		"--batch-id", "batch_test",
		"--classification", "public_normative_only",
		"--gpu", "L4",
		"--max-cu", "2.0",
		"--colab-binary", binary,
		"--colab-adc-path", adc,
		"--colab-lock", lock,
	)
	return append(args, extra...)
}

func testGetenv(key string) string {
	switch key {
	case "FD_API_KEY":
		return "test-secret"
	case "TEI_API_KEY":
		return ""
	default:
		return ""
	}
}

func newFakeColabSuccessRunner(before, after colabUsage, stopCount *int) *fakeColabRunner {
	var mu sync.Mutex
	uploads := map[string]string{}
	usageOutputs := []string{formatColabUsage(before.Balance, before.ActiveAssignments), formatColabUsage(after.Balance, after.ActiveAssignments)}
	usageIndex := 0
	runner := &fakeColabRunner{}
	runner.runFn = func(ctx context.Context, args []string) (string, string, error) {
		if len(args) == 0 {
			return "", "", fmt.Errorf("empty colab args")
		}
		switch args[0] {
		case "usage":
			mu.Lock()
			idx := usageIndex
			usageIndex++
			mu.Unlock()
			if idx >= len(usageOutputs) {
				idx = len(usageOutputs) - 1
			}
			return usageOutputs[idx], "", nil
		case "new":
			return "", "", nil
		case "stop":
			mu.Lock()
			*stopCount++
			mu.Unlock()
			return "", "", nil
		case "upload":
			if len(args) < 5 {
				return "", "", fmt.Errorf("bad upload args")
			}
			mu.Lock()
			uploads[args[4]] = args[3]
			mu.Unlock()
			return "", "", nil
		case "exec":
			return "", "", nil
		case "download":
			if len(args) < 5 {
				return "", "", fmt.Errorf("bad download args")
			}
			mu.Lock()
			input := ""
			for remoteInput, localInput := range uploads {
				if strings.Replace(remoteInput, "-in.jsonl.gz", "-out.jsonl.gz", 1) == args[3] {
					input = localInput
					break
				}
			}
			mu.Unlock()
			if input == "" {
				return "", "", fmt.Errorf("unknown remote output %s", args[3])
			}
			if err := fakeColabWriteVectors(input, args[4]); err != nil {
				return "", "", err
			}
			return "", "", nil
		default:
			return "", "", fmt.Errorf("unexpected colab subcommand %q", args[0])
		}
	}
	return runner
}

func fakeColabWriteVectors(inputPath, outputPath string) error {
	in, err := os.Open(inputPath) //nolint:gosec // G304: test-owned temp input path
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	gzIn, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	defer func() { _ = gzIn.Close() }()
	out, err := os.Create(outputPath) //nolint:gosec // G304: test-owned temp output path
	if err != nil {
		return err
	}
	gzOut, err := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err != nil {
		_ = out.Close()
		return err
	}
	embedding := base64.StdEncoding.EncodeToString(make([]byte, 1024*4))
	scanner := bufio.NewScanner(gzIn)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec missRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return err
		}
		outRec := ingestRecord{Type: rec.Type, Digest: rec.Digest, Embedding: embedding}
		if outRec.Type == "" {
			outRec.Type = "miss"
		}
		if err := json.NewEncoder(gzOut).Encode(outRec); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if err := gzOut.Close(); err != nil {
		return err
	}
	return out.Close()
}

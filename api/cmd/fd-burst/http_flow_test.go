package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

type httpFlow struct {
	fdURL  string
	teiURL string
}

func newHTTPFlow(t *testing.T, state *fakeFDState) httpFlow {
	t.Helper()
	fdSrv := newFakeFDServer(t, state)
	teiSrv := newFakeTEIServer(t)
	return httpFlow{fdURL: fdSrv.URL, teiURL: teiSrv.URL}
}

func (f httpFlow) args(extra []string) []string {
	args := make([]string, 0, 10+len(extra))
	args = append(args,
		"--provider", "http",
		"--fd-url", f.fdURL,
		"--batch-id", "batch_test",
		"--tei-url", f.teiURL,
		"--tei-api", "tei",
	)
	return append(args, extra...)
}

func TestHTTPProviderChunkingAndGzip(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{
			{Type: "miss", Digest: "m1", Text: "miss one"},
			{Type: "miss", Digest: "m2", Text: "miss two"},
			{Type: "miss", Digest: "m3", Text: "miss three"},
		},
	}
	flow := newHTTPFlow(t, state)
	var out bytes.Buffer
	extra := []string{"--chunk-size", "2", "--ingest-every", "2", "--concurrency", "2"}
	if err := execute(context.Background(), flow.args(extra), testDeps(&out, nil)); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	assertIngestBodies(t, state, ingestExpectation{requests: 2})
	if got := countStateRecordType(state, recordMiss); got != 3 {
		t.Fatalf("total ingested misses = %d, want 3", got)
	}
	if !strings.Contains(out.String(), "completed batch=batch_test") {
		t.Fatalf("output = %q", out.String())
	}
	assertBearerAuth(t, state)
}

func countStateRecordType(state *fakeFDState, kind recordKind) int {
	total := 0
	for _, body := range state.ingestBodies {
		total += countRecordType(body, kind)
	}
	return total
}

func assertBearerAuth(t *testing.T, state *fakeFDState) {
	t.Helper()
	for _, auth := range state.authHeaders {
		if auth != "Bearer test-secret" {
			t.Fatalf("Authorization = %q, want test bearer", auth)
		}
	}
}

func TestHTTPProviderRetriesTransientMisses(t *testing.T) {
	state := &fakeFDState{
		misses:     []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
		failMisses: 1,
	}
	flow := newHTTPFlow(t, state)
	if err := execute(context.Background(), flow.args(nil), testDeps(io.Discard, nil)); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if state.getRequests != 2 {
		t.Fatalf("GET misses requests = %d, want 2 after retry", state.getRequests)
	}
}

func TestPostIngestParityMismatchNotRetriedAndSanitized(t *testing.T) {
	state := &fakeFDState{
		misses:       []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
		rejectParity: true,
	}
	flow := newHTTPFlow(t, state)
	err := execute(context.Background(), flow.args(nil), testDeps(io.Discard, nil))
	if err == nil {
		t.Fatal("expected parity mismatch error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "HTTP 422") {
		t.Fatalf("error = %q, want HTTP 422", msg)
	}
	if !strings.Contains(msg, "error.code=parity_mismatch") {
		t.Fatalf("error = %q, want sanitized parity_mismatch", msg)
	}
	if strings.Contains(msg, "RAW SENSITIVE") {
		t.Fatalf("error leaked raw response body: %q", msg)
	}
	if state.ingestRequests != 1 {
		t.Fatalf("ingest requests = %d, want 1 (422 must not retry)", state.ingestRequests)
	}
}

package main

import "testing"

type recordKind string

type ingestCheck struct {
	index   int
	gzip    bool
	records []ingestRecord
}

type ingestExpectation struct {
	requests int
}

func assertIngestBodies(t *testing.T, state *fakeFDState, want ingestExpectation) {
	t.Helper()
	if state.ingestRequests != want.requests {
		t.Fatalf("ingest requests = %d, want %d", state.ingestRequests, want.requests)
	}
	for i, body := range state.ingestBodies {
		assertOneIngest(t, ingestCheck{index: i, gzip: state.ingestGzip[i], records: body})
	}
}

func assertOneIngest(t *testing.T, check ingestCheck) {
	t.Helper()
	if !check.gzip {
		t.Fatalf("ingest body %d was not gzip", check.index)
	}
	if !containsRecordType(check.records, recordCanary) {
		t.Fatalf("ingest body %d missing canary records", check.index)
	}
}

func containsRecordType(records []ingestRecord, kind recordKind) bool {
	for _, rec := range records {
		if rec.Type == string(kind) {
			return true
		}
	}
	return false
}

func countRecordType(records []ingestRecord, kind recordKind) int {
	count := 0
	for _, rec := range records {
		if rec.Type == string(kind) {
			count++
		}
	}
	return count
}

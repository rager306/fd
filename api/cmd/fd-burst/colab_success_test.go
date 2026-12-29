package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestColabSuccessGzipFlow(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{
			{Type: "miss", Digest: "m1", Text: "miss one"},
			{Type: "miss", Digest: "m2", Text: "miss two"},
			{Type: "miss", Digest: "m3", Text: "miss three"},
		},
	}
	srv := newFakeFDServer(t, state)
	paths := colabTestPaths(t)
	runner := newFakeColabSuccessRunner(
		colabUsage{Balance: 100, ActiveAssignments: 0},
		colabUsage{Balance: 99.5, ActiveAssignments: 0},
	)
	var out bytes.Buffer
	cmd := colabTestCommand{fdURL: srv.URL, extra: []string{"--ingest-every", "2"}}
	if err := execute(context.Background(), paths.command(cmd), testDeps(&out, runner)); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	assertIngestBodies(t, state, ingestExpectation{requests: 2})
	assertColabSuccessOutput(t, runner, out.String())
}

func assertColabSuccessOutput(t *testing.T, runner *fakeColabRunner, output string) {
	t.Helper()
	if runner.count(subcommandStop) != 1 {
		t.Fatalf("stop calls = %d, want 1", runner.count(subcommandStop))
	}
	if runner.count(subcommandUpload) < 4 {
		t.Fatalf("upload calls = %d, want script + canary and miss inputs", runner.count(subcommandUpload))
	}
	if !strings.Contains(output, "completed batch=batch_test") {
		t.Fatalf("output = %q, want completed line", output)
	}
	if !strings.Contains(output, "cu_spent=0.50 active_assignments=0") {
		t.Fatalf("output = %q, want CU summary", output)
	}
}

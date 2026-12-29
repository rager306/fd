package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestColabMinMissesSkipsWithoutVM(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	paths := colabTestPaths(t)
	runner := &fakeColabRunner{}
	var out bytes.Buffer
	cmd := colabTestCommand{fdURL: srv.URL, extra: []string{"--min-misses", "5"}}
	if err := execute(context.Background(), paths.command(cmd), testDeps(&out, runner)); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("below-min-misses invoked runner: %v", runner.Calls())
	}
	if !strings.Contains(out.String(), "skip colab") {
		t.Fatalf("output = %q, want skip message", out.String())
	}
}

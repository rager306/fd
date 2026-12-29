package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestColabAutoFallbackL4ToT4(t *testing.T) {
	runner := &fakeColabRunner{}
	attempt := 0
	runner.runFn = func(_ context.Context, args []string) (string, string, error) {
		attempt++
		if attempt == 1 {
			return "", "", errors.New("L4 unavailable")
		}
		if gpuOfCall(args) != "T4" {
			return "", "", fmt.Errorf("unexpected gpu %q", gpuOfCall(args))
		}
		return "", "", nil
	}
	run := &colabRun{
		cfg:     config{gpu: gpuAuto},
		workCtx: context.Background(),
		session: "session",
		runner:  runner,
	}
	if err := run.startSession(); err != nil {
		t.Fatalf("startSession error: %v", err)
	}
	if attempt != 2 {
		t.Fatalf("allocation attempts = %d, want 2", attempt)
	}
	if run.cfg.gpu != "T4" {
		t.Fatalf("selected gpu = %q, want T4", run.cfg.gpu)
	}
	assertAutoFallbackCalls(t, runner)
}

func gpuOfCall(args []string) string {
	return args[len(args)-1]
}

func assertAutoFallbackCalls(t *testing.T, runner *fakeColabRunner) {
	t.Helper()
	calls := runner.Calls()
	if len(calls) != 2 {
		t.Fatalf("colab new calls = %d, want 2", len(calls))
	}
	if calls[0][0] != string(subcommandNew) {
		t.Fatalf("first call = %v, want colab new", calls[0])
	}
	if gpuOfCall(calls[0]) != "L4" {
		t.Fatalf("first gpu = %q, want L4", gpuOfCall(calls[0]))
	}
	if gpuOfCall(calls[1]) != "T4" {
		t.Fatalf("second gpu = %q, want T4", gpuOfCall(calls[1]))
	}
}

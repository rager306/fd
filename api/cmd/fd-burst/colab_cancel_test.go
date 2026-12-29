package main

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"
)

func TestColabDeferredStopOnCancel(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	paths := colabTestPaths(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	execStarted := make(chan struct{})
	stopSawCanceled := false
	runner := newHangingColabRunner(execStarted, &stopSawCanceled)
	done := make(chan error, 1)
	args := paths.command(colabTestCommand{fdURL: srv.URL})
	go func() {
		done <- execute(ctx, args, testDeps(io.Discard, runner))
	}()
	waitForSignal(t, execStarted)
	cancel()
	if err := waitForRunError(t, done); err == nil {
		t.Fatal("canceled run returned nil error")
	}
	if runner.count(subcommandStop) != 1 {
		t.Fatalf("stop calls = %d, want 1", runner.count(subcommandStop))
	}
	if stopSawCanceled {
		t.Fatal("stop used canceled context; must use fresh background context")
	}
}

func TestColabContextTimeoutCancelsAndStops(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	paths := colabTestPaths(t)
	execStarted := make(chan struct{})
	stopSawCanceled := false
	runner := newHangingColabRunner(execStarted, &stopSawCanceled)
	cmd := colabTestCommand{
		fdURL: srv.URL,
		extra: []string{"--colab-timeout", "0.1"},
	}
	started := time.Now()
	err := execute(context.Background(), paths.command(cmd), testDeps(io.Discard, runner))
	if err == nil {
		t.Fatal("expected context-timeout error")
	}
	if elapsed := time.Since(started); elapsed < 90*time.Millisecond {
		t.Fatalf("timeout fired too early: %s", elapsed)
	}
	if runner.count(subcommandStop) != 1 {
		t.Fatalf("stop calls = %d, want 1", runner.count(subcommandStop))
	}
	if stopSawCanceled {
		t.Fatal("stop used canceled context; must use fresh background context")
	}
}

func newHangingColabRunner(execStarted chan struct{}, stopSawCanceled *bool) *fakeColabRunner {
	runner := &fakeColabRunner{}
	runner.runFn = func(ctx context.Context, args []string) (string, string, error) {
		command := colabSubcommand(args[0])
		if command == subcommandUsage {
			return formatColabUsage(colabUsage{Balance: 100, ActiveAssignments: 0}), "", nil
		}
		if command == subcommandStop {
			*stopSawCanceled = ctx.Err() != nil
			return "", "", nil
		}
		if command == subcommandExec {
			close(execStarted)
			<-ctx.Done()
			return "", "", ctx.Err()
		}
		if command == subcommandNew {
			return "", "", nil
		}
		if command == subcommandUpload {
			return "", "", nil
		}
		return "", "", fmt.Errorf("unexpected colab subcommand %q", args[0])
	}
	return runner
}

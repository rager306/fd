package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
)

type colabGate struct {
	fdURL string
	paths colabPaths
}

func newColabGate(t *testing.T) colabGate {
	t.Helper()
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	return colabGate{fdURL: srv.URL, paths: colabTestPaths(t)}
}

func (g colabGate) args(extra []string) []string {
	return g.paths.command(colabTestCommand{fdURL: g.fdURL, extra: extra})
}

func usageOnlyRunner(usage colabUsage) *fakeColabRunner {
	runner := &fakeColabRunner{}
	runner.runFn = func(_ context.Context, args []string) (string, string, error) {
		if colabSubcommand(args[0]) == subcommandUsage {
			return formatColabUsage(usage), "", nil
		}
		return "", "", fmt.Errorf("unexpected colab subcommand %q", args[0])
	}
	return runner
}

func TestColabRefusesActiveAssignments(t *testing.T) {
	gate := newColabGate(t)
	runner := usageOnlyRunner(colabUsage{Balance: 100, ActiveAssignments: 1})
	err := execute(context.Background(), gate.args(nil), testDeps(io.Discard, runner))
	if err == nil {
		t.Fatal("active assignment accepted")
	}
	if !strings.Contains(err.Error(), "active assignments") {
		t.Fatalf("error = %v, want active assignments refusal", err)
	}
	if runner.count(subcommandNew) != 0 {
		t.Fatal("active assignments must not allocate a new VM")
	}
}

func TestColabRefusesLowBalance(t *testing.T) {
	gate := newColabGate(t)
	runner := usageOnlyRunner(colabUsage{Balance: 0.50, ActiveAssignments: 0})
	args := gate.args([]string{"--max-cu", "1.0"})
	err := execute(context.Background(), args, testDeps(io.Discard, runner))
	if err == nil {
		t.Fatal("low balance accepted")
	}
	if !strings.Contains(err.Error(), "below --max-cu") {
		t.Fatalf("error = %v, want balance refusal", err)
	}
	if runner.count(subcommandNew) != 0 {
		t.Fatal("insufficient balance must not allocate a new VM")
	}
}

func TestColabRejectsOverspend(t *testing.T) {
	gate := newColabGate(t)
	runner := newFakeColabSuccessRunner(
		colabUsage{Balance: 100, ActiveAssignments: 0},
		colabUsage{Balance: 90, ActiveAssignments: 0},
	)
	args := gate.args([]string{"--max-cu", "1.0"})
	err := execute(context.Background(), args, testDeps(io.Discard, runner))
	if err == nil {
		t.Fatal("overspend accepted")
	}
	if !strings.Contains(err.Error(), "CU spent") {
		t.Fatalf("error = %v, want CU budget error", err)
	}
	if runner.count(subcommandStop) != 1 {
		t.Fatalf("stop calls = %d, want 1", runner.count(subcommandStop))
	}
}

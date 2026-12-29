package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type colabFailureCase struct {
	command colabSubcommand
	want    string
}

func TestColabDeferredStopOnCommandError(t *testing.T) {
	cases := []colabFailureCase{
		{command: subcommandUpload, want: "colab script upload failed"},
		{command: subcommandExec, want: "colab exec failed"},
	}
	for _, testCase := range cases {
		assertColabCommandFailure(t, testCase)
	}
}

func assertColabCommandFailure(t *testing.T, testCase colabFailureCase) {
	t.Helper()
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	paths := colabTestPaths(t)
	runner := &fakeColabRunner{}
	runner.runFn = func(_ context.Context, args []string) (string, string, error) {
		command := colabSubcommand(args[0])
		if command == subcommandUsage {
			return formatColabUsage(colabUsage{Balance: 100, ActiveAssignments: 0}), "", nil
		}
		if command == testCase.command {
			return "", "", errors.New("boom")
		}
		return "", "", nil
	}
	err := execute(context.Background(), paths.command(colabTestCommand{fdURL: srv.URL}), testDeps(io.Discard, runner))
	if err == nil {
		t.Fatalf("command %s accepted, want failure", testCase.command)
	}
	if !strings.Contains(err.Error(), testCase.want) {
		t.Fatalf("error = %v, want %q", err, testCase.want)
	}
	if runner.count(subcommandStop) != 1 {
		t.Fatalf("stop calls = %d, want 1", runner.count(subcommandStop))
	}
}

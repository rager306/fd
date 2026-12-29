package main

import (
	"context"
	"sync"
)

type colabSubcommand string

const (
	subcommandUsage    colabSubcommand = "usage"
	subcommandNew      colabSubcommand = "new"
	subcommandStop     colabSubcommand = "stop"
	subcommandUpload   colabSubcommand = "upload"
	subcommandExec     colabSubcommand = "exec"
	subcommandDownload colabSubcommand = "download"
)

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
	for i, call := range f.calls {
		out[i] = append([]string(nil), call...)
	}
	return out
}

func callMatchesSubcommand(call []string, name colabSubcommand) bool {
	if len(call) == 0 {
		return false
	}
	return call[0] == string(name)
}

func (f *fakeColabRunner) count(name colabSubcommand) int {
	count := 0
	for _, call := range f.Calls() {
		if callMatchesSubcommand(call, name) {
			count++
		}
	}
	return count
}

package main

import (
	"strings"
	"testing"
)

type usageErrorCase struct {
	output string
}

func TestParseColabUsage(t *testing.T) {
	usage, err := parseColabUsage("Current balance: 4499.81 compute units\nUsage rate: 0.00/hr\nActive assignments: 0\n")
	if err != nil {
		t.Fatalf("parseColabUsage error: %v", err)
	}
	if usage.Balance != 4499.81 {
		t.Fatalf("balance = %v, want 4499.81", usage.Balance)
	}
	if usage.ActiveAssignments != 0 {
		t.Fatalf("active assignments = %d, want 0", usage.ActiveAssignments)
	}
	assertColabUsageRejected(t, usageErrorCase{output: "Usage rate: 0.00/hr\nActive assignments: 0\n"})
	assertColabUsageRejected(t, usageErrorCase{output: "Current balance: 1.00 compute units\n"})
}

func assertColabUsageRejected(t *testing.T, testCase usageErrorCase) {
	t.Helper()
	if _, err := parseColabUsage(testCase.output); err == nil {
		t.Fatalf("malformed usage output accepted: %q", testCase.output)
	}
}

func TestAcquireGPULock(t *testing.T) {
	paths := colabTestPaths(t)
	unlock, err := acquireGPULock(paths.lock)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	assertGPULockContention(t, paths)
	unlock()
	unlock2, err := acquireGPULock(paths.lock)
	if err != nil {
		t.Fatalf("acquire after unlock: %v", err)
	}
	unlock2()
}

func assertGPULockContention(t *testing.T, paths colabPaths) {
	t.Helper()
	_, err := acquireGPULock(paths.lock)
	if err == nil {
		t.Fatal("second acquire succeeded, want busy lock")
	}
	if !strings.Contains(err.Error(), "busy") {
		t.Fatalf("second acquire error = %v, want busy", err)
	}
}

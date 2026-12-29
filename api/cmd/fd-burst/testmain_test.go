package main

import (
	"io"
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	retryBaseDelay = 10 * time.Millisecond
	os.Exit(m.Run())
}

func testGetenv(key string) string {
	switch key {
	case "FD_API_KEY":
		return "test-secret"
	case "TEI_API_KEY":
		return ""
	default:
		return ""
	}
}

func testDeps(out io.Writer, runner colabRunner) cliDeps {
	return cliDeps{getenv: testGetenv, out: out, runner: runner}
}

package main

import (
	"os"
	"path/filepath"
	"testing"
)

type colabPaths struct {
	binary string
	adc    string
	lock   string
}

type colabTestCommand struct {
	fdURL string
	extra []string
}

func colabTestPaths(t *testing.T) colabPaths {
	t.Helper()
	dir := t.TempDir()
	binary := filepath.Join(dir, "colab")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // G306: executable Colab test shim
		t.Fatal(err)
	}
	adc := filepath.Join(dir, "adc.json")
	if err := os.WriteFile(adc, []byte(`{"dummy":"not-read"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return colabPaths{
		binary: binary,
		adc:    adc,
		lock:   filepath.Join(dir, "colab-gpu.lock"),
	}
}

func (p colabPaths) command(cmd colabTestCommand) []string {
	args := make([]string, 0, 18+len(cmd.extra))
	args = append(args,
		"--provider", "colab",
		"--fd-url", cmd.fdURL,
		"--batch-id", "batch_test",
		"--classification", "public_normative_only",
		"--gpu", "L4",
		"--max-cu", "2.0",
		"--colab-binary", p.binary,
		"--colab-adc-path", p.adc,
		"--colab-lock", p.lock,
	)
	return append(args, cmd.extra...)
}

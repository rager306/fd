package main

import (
	"context"
	"io"
	"strings"
	"testing"
)

type colabClass string

type colabGPU string

func TestColabClassificationFailClosed(t *testing.T) {
	paths := colabTestPaths(t)
	for _, class := range []colabClass{"", "internal_eval", "public normative only"} {
		assertClassificationRejected(t, paths, class)
	}
}

func assertClassificationRejected(t *testing.T, paths colabPaths, class colabClass) {
	t.Helper()
	cmd := colabTestCommand{
		fdURL: "http://127.0.0.1:8000",
		extra: []string{"--classification", string(class)},
	}
	runner := &fakeColabRunner{}
	err := execute(context.Background(), paths.command(cmd), testDeps(io.Discard, runner))
	if err == nil {
		t.Fatalf("classification=%q accepted, want fail-closed", class)
	}
	if !strings.Contains(err.Error(), "classification") {
		t.Fatalf("classification=%q error = %v, want classification rejection", class, err)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("classification=%q invoked colab runner: %v", class, runner.Calls())
	}
}

func TestColabGPUValidation(t *testing.T) {
	paths := colabTestPaths(t)
	for _, gpu := range []colabGPU{"G4", "H100", "L40"} {
		assertGPURejected(t, paths, gpu)
	}
	for _, gpu := range []colabGPU{"L4", "T4", "A100", colabGPU(gpuAuto)} {
		assertGPUAccepted(t, paths, gpu)
	}
}

func parseColabConfig(t *testing.T, paths colabPaths, extra []string) (config, error) {
	t.Helper()
	cmd := colabTestCommand{fdURL: "http://127.0.0.1:8000", extra: extra}
	return parseConfig(paths.command(cmd), testGetenv)
}

func assertGPURejected(t *testing.T, paths colabPaths, gpu colabGPU) {
	t.Helper()
	_, err := parseColabConfig(t, paths, []string{"--gpu", string(gpu)})
	if err == nil {
		t.Fatalf("gpu=%q accepted, want rejection", gpu)
	}
	if !strings.Contains(err.Error(), "--gpu") {
		t.Fatalf("gpu=%q error = %v, want --gpu rejection", gpu, err)
	}
}

func assertGPUAccepted(t *testing.T, paths colabPaths, gpu colabGPU) {
	t.Helper()
	cfg, err := parseColabConfig(t, paths, []string{"--gpu", string(gpu)})
	if err != nil {
		t.Fatalf("gpu=%q parseConfig error: %v", gpu, err)
	}
	if cfg.gpu != string(gpu) {
		t.Fatalf("gpu = %q, want %q", cfg.gpu, gpu)
	}
}

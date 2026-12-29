package main

import (
	"context"
	"io"
	"strings"
	"testing"
)

type adcRejection struct {
	paths   colabPaths
	adcPath string
	want    string
}

func TestColabADCEmptyFailsClosed(t *testing.T) {
	assertADCFailsClosed(t, adcRejection{
		paths:   colabTestPaths(t),
		adcPath: "",
		want:    "--colab-adc-path",
	})
}

func TestColabADCMissingFailsClosed(t *testing.T) {
	paths := colabTestPaths(t)
	assertADCFailsClosed(t, adcRejection{
		paths:   paths,
		adcPath: paths.adc + ".missing",
		want:    "colab ADC path",
	})
}

func assertADCFailsClosed(t *testing.T, testCase adcRejection) {
	t.Helper()
	cmd := colabTestCommand{
		fdURL: "http://127.0.0.1:8000",
		extra: []string{"--colab-adc-path", testCase.adcPath},
	}
	runner := &fakeColabRunner{}
	err := execute(context.Background(), testCase.paths.command(cmd), testDeps(io.Discard, runner))
	if err == nil {
		t.Fatal("expected missing or empty ADC to fail closed")
	}
	if !strings.Contains(err.Error(), testCase.want) {
		t.Fatalf("error = %v, want substring %q", err, testCase.want)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("ADC rejection invoked colab runner: %v", runner.Calls())
	}
}

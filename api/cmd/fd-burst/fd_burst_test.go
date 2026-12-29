package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestColabClassificationFailClosed(t *testing.T) {
	binary, adc, lock := colabTestPaths(t)
	for _, class := range []string{"", "internal_eval", "public normative only"} {
		args := []string{
			"--provider", "colab",
			"--batch-id", "batch_test",
			"--classification", class,
			"--gpu", "L4",
			"--colab-binary", binary,
			"--colab-adc-path", adc,
			"--colab-lock", lock,
		}
		runner := &fakeColabRunner{}
		err := execute(context.Background(), args, testGetenv, io.Discard, runner)
		if err == nil || !strings.Contains(err.Error(), "classification") {
			t.Fatalf("classification=%q error = %v, want classification fail-closed", class, err)
		}
		if len(runner.Calls()) != 0 {
			t.Fatalf("classification=%q invoked colab runner: %v", class, runner.Calls())
		}
	}
}

func TestColabGPUValidation(t *testing.T) {
	binary, adc, lock := colabTestPaths(t)
	for _, gpu := range []string{"G4", "H100", "l40"} {
		args := []string{
			"--provider", "colab",
			"--batch-id", "batch_test",
			"--classification", "public_normative_only",
			"--gpu", gpu,
			"--colab-binary", binary,
			"--colab-adc-path", adc,
			"--colab-lock", lock,
		}
		if _, err := parseConfig(args, testGetenv); err == nil || !strings.Contains(err.Error(), "--gpu") {
			t.Fatalf("gpu=%q error = %v, want --gpu rejection", gpu, err)
		}
	}
	for _, gpu := range []string{"L4", "T4", "A100"} {
		args := []string{
			"--provider", "colab",
			"--batch-id", "batch_test",
			"--classification", "public_normative_only",
			"--gpu", gpu,
			"--colab-binary", binary,
			"--colab-adc-path", adc,
			"--colab-lock", lock,
		}
		cfg, err := parseConfig(args, testGetenv)
		if err != nil {
			t.Fatalf("gpu=%q parseConfig error: %v", gpu, err)
		}
		if cfg.gpu != gpu {
			t.Fatalf("gpu = %q, want %q", cfg.gpu, gpu)
		}
	}
}

func TestParseColabUsage(t *testing.T) {
	usage, err := parseColabUsage("Current balance: 4499.81 compute units\nUsage rate: 0.00/hr\nActive assignments: 0\n")
	if err != nil {
		t.Fatal(err)
	}
	if usage.Balance != 4499.81 || usage.ActiveAssignments != 0 {
		t.Fatalf("usage = %+v, want balance 4499.81 active 0", usage)
	}
	if _, err := parseColabUsage("Usage rate: 0.00/hr\nActive assignments: 0\n"); err == nil {
		t.Fatal("missing balance must fail")
	}
	if _, err := parseColabUsage("Current balance: 1.00 compute units\n"); err == nil {
		t.Fatal("missing active assignments must fail")
	}
}

func TestAcquireGPULock(t *testing.T) {
	_, _, path := colabTestPaths(t)
	unlock, err := acquireGPULock(path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, err := acquireGPULock(path); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("second acquire error = %v, want busy", err)
	}
	unlock()
	unlock2, err := acquireGPULock(path)
	if err != nil {
		t.Fatalf("acquire after unlock: %v", err)
	}
	unlock2()
}

func TestExecColabRunnerADCOnlyOnSubprocess(t *testing.T) {
	dir := t.TempDir()
	scriptPath := dir + "/colab-fake.sh"
	script := "#!/bin/sh\nprintf '%s|%s|%s' \"$GOOGLE_APPLICATION_CREDENTIALS\" \"$1\" \"$2\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil { //nolint:gosec // G306: executable fake colab script
		t.Fatal(err)
	}
	adcPath := dir + "/adc.json"
	if err := os.WriteFile(adcPath, []byte(`{"secret":"do-not-read"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/wrong-parent-path")
	runner := &execColabRunner{binary: scriptPath, adcPath: adcPath}
	stdout, stderr, err := runner.Run(context.Background(), "usage")
	if err != nil {
		t.Fatalf("Run error: %v stderr=%q", err, stderr)
	}
	want := adcPath + "|--auth=adc|usage"
	if stdout != want {
		t.Fatalf("stdout = %q, want %q", stdout, want)
	}
	if strings.Contains(stdout, "do-not-read") {
		t.Fatal("ADC contents leaked into subprocess output")
	}
}

func TestColabDeferredStopOnUploadError(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	binary, adc, lock := colabTestPaths(t)
	stopCalls := 0
	runner := &fakeColabRunner{}
	runner.runFn = func(_ context.Context, args []string) (string, string, error) {
		switch args[0] {
		case "usage":
			return formatColabUsage(100, 0), "", nil
		case "new":
			return "", "", nil
		case "stop":
			stopCalls++
			return "", "", nil
		case "upload":
			return "", "", errors.New("upload failed")
		}
		return "", "", fmt.Errorf("unexpected %v", args)
	}
	args := colabArgs(srv.URL, binary, adc, lock)
	err := execute(context.Background(), args, testGetenv, io.Discard, runner)
	if err == nil || !strings.Contains(err.Error(), "colab script upload failed") {
		t.Fatalf("error = %v, want upload failure", err)
	}
	if stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", stopCalls)
	}
}

func TestColabDeferredStopOnExecError(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	binary, adc, lock := colabTestPaths(t)
	stopCalls := 0
	runner := &fakeColabRunner{}
	runner.runFn = func(_ context.Context, args []string) (string, string, error) {
		switch args[0] {
		case "usage":
			return formatColabUsage(100, 0), "", nil
		case "new", "upload":
			return "", "", nil
		case "exec":
			return "", "", errors.New("exec failed")
		case "stop":
			stopCalls++
			return "", "", nil
		}
		return "", "", fmt.Errorf("unexpected %v", args)
	}
	args := colabArgs(srv.URL, binary, adc, lock)
	err := execute(context.Background(), args, testGetenv, io.Discard, runner)
	if err == nil || !strings.Contains(err.Error(), "colab exec failed") {
		t.Fatalf("error = %v, want exec failure", err)
	}
	if stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", stopCalls)
	}
}

func TestColabDeferredStopOnCancel(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	binary, adc, lock := colabTestPaths(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	execStarted := make(chan struct{})
	stopSawCanceled := false
	stopCalls := 0
	runner := &fakeColabRunner{}
	runner.runFn = func(runCtx context.Context, args []string) (string, string, error) {
		switch args[0] {
		case "usage":
			return formatColabUsage(100, 0), "", nil
		case "new", "upload":
			return "", "", nil
		case "exec":
			close(execStarted)
			<-runCtx.Done()
			return "", "", runCtx.Err()
		case "stop":
			stopCalls++
			stopSawCanceled = runCtx.Err() != nil
			return "", "", nil
		}
		return "", "", fmt.Errorf("unexpected %v", args)
	}
	args := colabArgs(srv.URL, binary, adc, lock)
	done := make(chan error, 1)
	go func() {
		done <- execute(ctx, args, testGetenv, io.Discard, runner)
	}()
	select {
	case <-execStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("exec was not reached")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled run returned nil error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return after cancel")
	}
	if stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", stopCalls)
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
	binary, adc, lock := colabTestPaths(t)
	execStarted := make(chan struct{})
	stopCalls := 0
	stopSawCanceled := false
	runner := &fakeColabRunner{}
	runner.runFn = func(runCtx context.Context, args []string) (string, string, error) {
		switch args[0] {
		case "usage":
			return formatColabUsage(100, 0), "", nil
		case "new", "upload":
			return "", "", nil
		case "exec":
			close(execStarted)
			<-runCtx.Done()
			return "", "", runCtx.Err()
		case "stop":
			stopCalls++
			stopSawCanceled = runCtx.Err() != nil
			return "", "", nil
		}
		return "", "", fmt.Errorf("unexpected %v", args)
	}
	args := colabArgs(srv.URL, binary, adc, lock, "--colab-timeout", "0.1")
	started := time.Now()
	err := execute(context.Background(), args, testGetenv, io.Discard, runner)
	if err == nil {
		t.Fatal("expected context-timeout error")
	}
	if elapsed := time.Since(started); elapsed < 90*time.Millisecond {
		t.Fatalf("timeout fired too early: %s", elapsed)
	}
	if stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", stopCalls)
	}
	if stopSawCanceled {
		t.Fatal("stop used canceled context; must use fresh background context")
	}
}

func TestColabMinMissesSkipsWithoutVM(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	binary, adc, lock := colabTestPaths(t)
	runner := &fakeColabRunner{}
	var out bytes.Buffer
	args := colabArgs(srv.URL, binary, adc, lock, "--min-misses", "5")
	if err := execute(context.Background(), args, testGetenv, &out, runner); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("below-min-misses invoked runner: %v", runner.Calls())
	}
	if !strings.Contains(out.String(), "skip colab") {
		t.Fatalf("output = %q, want skip message", out.String())
	}
}

func TestColabUsageGates(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
	}
	srv := newFakeFDServer(t, state)
	binary, adc, lock := colabTestPaths(t)

	t.Run("active assignments", func(t *testing.T) {
		runner := &fakeColabRunner{}
		runner.runFn = func(_ context.Context, args []string) (string, string, error) {
			if args[0] == "usage" {
				return formatColabUsage(100, 1), "", nil
			}
			return "", "", fmt.Errorf("unexpected %v", args)
		}
		err := execute(context.Background(), colabArgs(srv.URL, binary, adc, lock), testGetenv, io.Discard, runner)
		if err == nil || !strings.Contains(err.Error(), "active assignments") {
			t.Fatalf("error = %v, want active assignments refusal", err)
		}
		if runner.count("new") != 0 {
			t.Fatal("active assignments must not allocate a new VM")
		}
	})

	t.Run("balance below max cu", func(t *testing.T) {
		runner := &fakeColabRunner{}
		runner.runFn = func(_ context.Context, args []string) (string, string, error) {
			if args[0] == "usage" {
				return formatColabUsage(0.50, 0), "", nil
			}
			return "", "", fmt.Errorf("unexpected %v", args)
		}
		args := colabArgs(srv.URL, binary, adc, lock, "--max-cu", "1.0")
		err := execute(context.Background(), args, testGetenv, io.Discard, runner)
		if err == nil || !strings.Contains(err.Error(), "below --max-cu") {
			t.Fatalf("error = %v, want balance refusal", err)
		}
		if runner.count("new") != 0 {
			t.Fatal("insufficient balance must not allocate a new VM")
		}
	})

	t.Run("spent exceeds max cu after stop", func(t *testing.T) {
		stopCalls := 0
		runner := newFakeColabSuccessRunner(colabUsage{Balance: 100, ActiveAssignments: 0}, colabUsage{Balance: 90, ActiveAssignments: 0}, &stopCalls)
		args := colabArgs(srv.URL, binary, adc, lock, "--max-cu", "1.0")
		err := execute(context.Background(), args, testGetenv, io.Discard, runner)
		if err == nil || !strings.Contains(err.Error(), "CU spent") {
			t.Fatalf("error = %v, want CU budget error", err)
		}
		if stopCalls != 1 {
			t.Fatalf("stop calls = %d, want 1", stopCalls)
		}
	})
}

func TestColabSuccessGzipFlow(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{
			{Type: "miss", Digest: "m1", Text: "miss one"},
			{Type: "miss", Digest: "m2", Text: "miss two"},
			{Type: "miss", Digest: "m3", Text: "miss three"},
		},
	}
	srv := newFakeFDServer(t, state)
	binary, adc, lock := colabTestPaths(t)
	stopCalls := 0
	runner := newFakeColabSuccessRunner(colabUsage{Balance: 100, ActiveAssignments: 0}, colabUsage{Balance: 99.5, ActiveAssignments: 0}, &stopCalls)
	var out bytes.Buffer
	args := colabArgs(srv.URL, binary, adc, lock, "--ingest-every", "2")
	if err := execute(context.Background(), args, testGetenv, &out, runner); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", stopCalls)
	}
	if runner.count("upload") < 4 {
		t.Fatalf("upload calls = %d, want script + canary and miss inputs", runner.count("upload"))
	}
	if state.ingestRequests != 2 {
		t.Fatalf("ingest requests = %d, want 2", state.ingestRequests)
	}
	for i, body := range state.ingestBodies {
		hasCanary := false
		for _, rec := range body {
			if rec.Type == "canary" {
				hasCanary = true
			}
		}
		if !hasCanary {
			t.Fatalf("ingest body %d missing canary records", i)
		}
		if !state.ingestGzip[i] {
			t.Fatalf("ingest body %d was not gzip", i)
		}
	}
	if !strings.Contains(out.String(), "completed batch=batch_test") || !strings.Contains(out.String(), "cu_spent=0.50 active_assignments=0") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestHTTPProviderChunkingAndGzip(t *testing.T) {
	state := &fakeFDState{
		misses: []missRecord{
			{Type: "miss", Digest: "m1", Text: "miss one"},
			{Type: "miss", Digest: "m2", Text: "miss two"},
			{Type: "miss", Digest: "m3", Text: "miss three"},
		},
	}
	fdSrv := newFakeFDServer(t, state)
	teiSrv := newFakeTEIServer(t)
	args := []string{
		"--provider", "http",
		"--fd-url", fdSrv.URL,
		"--batch-id", "batch_test",
		"--tei-url", teiSrv.URL,
		"--tei-api", "tei",
		"--chunk-size", "2",
		"--ingest-every", "2",
		"--concurrency", "2",
	}
	var out bytes.Buffer
	if err := execute(context.Background(), args, testGetenv, &out, nil); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if state.ingestRequests != 2 {
		t.Fatalf("ingest requests = %d, want 2", state.ingestRequests)
	}
	totalMisses := 0
	for i, body := range state.ingestBodies {
		hasCanary := false
		for _, rec := range body {
			switch rec.Type {
			case "canary":
				hasCanary = true
			case "miss":
				totalMisses++
			}
		}
		if !hasCanary {
			t.Fatalf("ingest body %d missing canary", i)
		}
		if !state.ingestGzip[i] {
			t.Fatalf("ingest body %d not gzipped", i)
		}
	}
	if totalMisses != 3 {
		t.Fatalf("total ingested misses = %d, want 3", totalMisses)
	}
	if !strings.Contains(out.String(), "completed batch=batch_test") {
		t.Fatalf("output = %q", out.String())
	}
	for _, auth := range state.authHeaders {
		if auth != "Bearer test-secret" {
			t.Fatalf("Authorization = %q, want test bearer", auth)
		}
	}
}

func TestHTTPProviderRetriesTransientMisses(t *testing.T) {
	state := &fakeFDState{
		misses:     []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
		failMisses: 1,
	}
	fdSrv := newFakeFDServer(t, state)
	teiSrv := newFakeTEIServer(t)
	args := []string{
		"--provider", "http",
		"--fd-url", fdSrv.URL,
		"--batch-id", "batch_test",
		"--tei-url", teiSrv.URL,
	}
	if err := execute(context.Background(), args, testGetenv, io.Discard, nil); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if state.getRequests != 2 {
		t.Fatalf("GET misses requests = %d, want 2 after retry", state.getRequests)
	}
}

func TestPostIngestParityMismatchNotRetriedAndSanitized(t *testing.T) {
	state := &fakeFDState{
		misses:       []missRecord{{Type: "miss", Digest: "m1", Text: "miss one"}},
		rejectParity: true,
	}
	fdSrv := newFakeFDServer(t, state)
	teiSrv := newFakeTEIServer(t)
	args := []string{
		"--provider", "http",
		"--fd-url", fdSrv.URL,
		"--batch-id", "batch_test",
		"--tei-url", teiSrv.URL,
	}
	err := execute(context.Background(), args, testGetenv, io.Discard, nil)
	if err == nil {
		t.Fatal("expected parity mismatch error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "HTTP 422") || !strings.Contains(msg, "error.code=parity_mismatch") {
		t.Fatalf("error = %q, want sanitized 422 parity_mismatch", msg)
	}
	if strings.Contains(msg, "RAW SENSITIVE") {
		t.Fatalf("error leaked raw response body: %q", msg)
	}
	if state.ingestRequests != 1 {
		t.Fatalf("ingest requests = %d, want 1 (422 must not retry)", state.ingestRequests)
	}
}

func TestDecodeOpenAIEmbeddingsIndexValidation(t *testing.T) {
	vecA, err := encodeFloat32Base64([]float64{0.03125, 0.03125})
	if err != nil {
		t.Fatal(err)
	}
	vecB, err := encodeFloat32Base64([]float64{0.0625, 0.0625})
	if err != nil {
		t.Fatal(err)
	}
	item := func(index int, vec string) string {
		return fmt.Sprintf(`{"index":%d,"embedding":%q}`, index, vec)
	}
	validReversed := []byte(`{"data":[` + item(1, vecB) + `,` + item(0, vecA) + `]}`)
	got, err := decodeOpenAIEmbeddings(validReversed, 2)
	if err != nil {
		t.Fatalf("valid reversed error: %v", err)
	}
	if len(got) != 2 || got[0] != vecA || got[1] != vecB {
		t.Fatalf("decoded order mismatch")
	}

	cases := []struct {
		name string
		body string
	}{
		{name: "missing index", body: `{"data":[{"embedding":"` + vecA + `"},` + item(1, vecB) + `]}`},
		{name: "duplicate index", body: `{"data":[` + item(0, vecA) + `,` + item(0, vecB) + `]}`},
		{name: "bool index", body: `{"data":[{"index":true,"embedding":"` + vecA + `"},` + item(1, vecB) + `]}`},
		{name: "out of range", body: `{"data":[` + item(2, vecA) + `,` + item(1, vecB) + `]}`},
		{name: "negative index", body: `{"data":[` + item(-1, vecA) + `,` + item(1, vecB) + `]}`},
		{name: "missing second item", body: `{"data":[` + item(0, vecA) + `]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeOpenAIEmbeddings([]byte(tc.body), 2); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

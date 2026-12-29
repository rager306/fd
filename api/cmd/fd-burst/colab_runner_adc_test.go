package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecColabRunnerADCOnlyOnSubprocess(t *testing.T) {
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "colab-fake.sh")
	script := "#!/bin/sh\nprintf '%s|%s|%s' \"$GOOGLE_APPLICATION_CREDENTIALS\" \"$1\" \"$2\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil { //nolint:gosec // G306: executable fake colab script
		t.Fatal(err)
	}
	adcPath := filepath.Join(dir, "adc.json")
	if err := os.WriteFile(adcPath, []byte(`{"secret":"do-not-read"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/wrong-parent-path")
	runner := &execColabRunner{binary: scriptPath, adcPath: adcPath}
	stdout, stderr, err := runner.Run(context.Background(), "usage")
	if err != nil {
		t.Fatalf("Run error: %v stderr=%q", err, stderr)
	}
	if stdout != adcPath+"|--auth=adc|usage" {
		t.Fatalf("stdout = %q, want ADC path plus auth flag", stdout)
	}
	if strings.Contains(stdout, "do-not-read") {
		t.Fatal("ADC contents leaked into subprocess output")
	}
}

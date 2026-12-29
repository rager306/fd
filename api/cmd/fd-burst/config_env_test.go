package main

import "testing"

func TestColabConfigEnvOverridesAndAutoGPU(t *testing.T) {
	paths := colabTestPaths(t)
	args := []string{
		"--provider", "colab",
		"--batch-id", "batch_test",
		"--classification", "public_normative_only",
		"--gpu", "auto",
	}
	cfg, err := parseConfig(args, colabTestEnv(paths))
	if err != nil {
		t.Fatalf("parseConfig error: %v", err)
	}
	if cfg.colabBinary != paths.binary {
		t.Fatalf("colab binary = %q, want %q", cfg.colabBinary, paths.binary)
	}
	if cfg.colabADCPath != paths.adc {
		t.Fatalf("colab ADC path = %q, want %q", cfg.colabADCPath, paths.adc)
	}
	if cfg.gpu != gpuAuto {
		t.Fatalf("gpu = %q, want %q", cfg.gpu, gpuAuto)
	}
}

func colabTestEnv(paths colabPaths) func(string) string {
	return func(key string) string {
		switch key {
		case "FD_COLAB_BINARY":
			return paths.binary
		case "FD_COLAB_ADC_PATH":
			return paths.adc
		case "FD_API_KEY":
			return "test-secret"
		default:
			return ""
		}
	}
}

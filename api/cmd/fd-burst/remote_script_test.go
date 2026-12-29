package main

import (
	"strings"
	"testing"
)

func TestColabRemoteScriptParityGuardrails(t *testing.T) {
	required := []string{
		"torch.backends.cuda.matmul.allow_tf32 = False",
		"torch.backends.cudnn.allow_tf32 = False",
		`torch.set_float32_matmul_precision("highest")`,
		"use_fast=True",
		"not line.isspace()",
	}
	for _, snippet := range required {
		if !strings.Contains(colabRemoteScript, snippet) {
			t.Errorf("colab remote script missing %q", snippet)
		}
	}
}

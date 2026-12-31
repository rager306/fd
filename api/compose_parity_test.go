package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

const (
	composeEnvExamplePath   = "../.env.example"
	composeOverridePath     = "../docker-compose.override.yaml"
	envFileOnlyVariableName = "FD_API_" + "KEY"
)

var (
	envExampleKeyPattern  = regexp.MustCompile(`(?m)^([A-Z0-9_]+)=`)
	overrideAPIKeyPattern = regexp.MustCompile(`(?m)^ {6}([A-Z0-9_]+):`)
)

func uniquePatternKeys(t *testing.T, path string, pattern *regexp.Regexp) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.FromSlash(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var keys []string
	seen := make(map[string]bool)
	for _, match := range pattern.FindAllStringSubmatch(string(data), -1) {
		key := match[1]
		if seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	return keys
}

func keySet(keys []string) map[string]bool {
	set := make(map[string]bool, len(keys))
	for _, key := range keys {
		set[key] = true
	}
	return set
}

func assertEnvKeyOverridden(t *testing.T, overrideSet map[string]bool, key string) {
	t.Helper()
	if key == envFileOnlyVariableName {
		return
	}
	if !overrideSet[key] {
		t.Errorf("%s key %s is not explicitly declared under %s api.environment", composeEnvExamplePath, key, composeOverridePath)
	}
}

func TestComposeOverrideEnvironmentParity(t *testing.T) {
	envKeys := uniquePatternKeys(t, composeEnvExamplePath, envExampleKeyPattern)
	overrideKeys := uniquePatternKeys(t, composeOverridePath, overrideAPIKeyPattern)
	if len(envKeys) == 0 {
		t.Fatalf("%s has no environment keys", composeEnvExamplePath)
	}
	if len(overrideKeys) == 0 {
		t.Fatalf("%s api.environment has no keys", composeOverridePath)
	}
	overrideSet := keySet(overrideKeys)
	for _, key := range envKeys {
		assertEnvKeyOverridden(t, overrideSet, key)
	}
	if overrideSet[envFileOnlyVariableName] {
		t.Errorf("%s must stay env_file-only and not be declared under %s api.environment", envFileOnlyVariableName, composeOverridePath)
	}
}

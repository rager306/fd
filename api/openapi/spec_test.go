package openapi

import (
	"encoding/json"
	"testing"
)

func TestSpecIsOpenAPI31JSONWithAllRoutesAndSchemas(t *testing.T) {
	raw := RawJSON()
	if len(raw) == 0 || !json.Valid(raw) {
		t.Fatal("RawJSON must return non-empty valid JSON")
	}

	spec := Spec()
	if got := spec["openapi"]; got != "3.1.0" {
		t.Fatalf("openapi = %v, want 3.1.0", got)
	}
	if _, err := json.Marshal(spec); err != nil {
		t.Fatalf("spec is not JSON-marshalable: %v", err)
	}

	// Mutating a returned Spec() map must not affect subsequent calls.
	spec["openapi"] = "mutated"
	fresh := Spec()
	if got := fresh["openapi"]; got != "3.1.0" {
		t.Fatalf("subsequent Spec() was mutated: openapi = %v", got)
	}

	paths := mustMap(t, fresh, "paths")
	for _, path := range []string{
		"/health", "/live", "/ready", "/warmup", "/version", "/info", "/metrics",
		"/v1/embeddings", "/v1/batch", "/embeddings/batch",
		"/v1/cache/flush", "/v1/cache/delete",
		"/v1/queue", "/v1/queue/{id}",
		"/v1/healthcheck", "/v1/traces", "/openapi.json", "/docs",
	} {
		if _, ok := paths[path]; !ok {
			t.Fatalf("path %s missing from OpenAPI spec", path)
		}
	}

	schemas := mustMap(t, mustMap(t, fresh, "components"), "schemas")
	for _, name := range []string{
		"EmbeddingsRequest", "EmbeddingsResponse",
		"V1BatchRequest", "V1BatchResponse",
		"LegacyBatchRequest", "LegacyBatchResponse",
		"CacheDeleteRequest", "CacheDeleteResponse", "CacheFlushResponse",
		"QueueSubmitResponse", "QueueStatusResponse",
		"WarmupResponse", "HealthResponse", "ErrorResponse", "TraceEntry",
	} {
		if _, ok := schemas[name]; !ok {
			t.Fatalf("schema %s missing", name)
		}
	}
}

func TestSpecCoversWarmupDocsAndQueueContracts(t *testing.T) {
	paths := mustMap(t, Spec(), "paths")

	warmupResponses := mustMap(t, mustOperation(t, paths, "/warmup", "post"), "responses")
	for _, code := range []string{"200", "202"} {
		if _, ok := warmupResponses[code]; !ok {
			t.Fatalf("POST /warmup missing %s response", code)
		}
	}

	docs200 := mustMap(t, mustMap(t, mustOperation(t, paths, "/docs", "get"), "responses"), "200")
	if _, ok := mustMap(t, docs200, "content")["text/html"]; !ok {
		t.Fatalf("GET /docs missing text/html content type")
	}

	if _, ok := mustMap(t, mustOperation(t, paths, "/v1/queue", "post"), "responses")["202"]; !ok {
		t.Fatal("POST /v1/queue missing 202 response")
	}

	queueGetResp := mustMap(t, mustOperation(t, paths, "/v1/queue/{id}", "get"), "responses")
	for _, code := range []string{"200", "202", "404", "500"} {
		if _, ok := queueGetResp[code]; !ok {
			t.Fatalf("GET /v1/queue/{id} missing %s response", code)
		}
	}
}

func mustOperation(t *testing.T, paths map[string]any, path, method string) map[string]any {
	t.Helper()
	return mustMap(t, mustMap(t, paths, path), method)
}

func mustMap(t *testing.T, parent map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := parent[key].(map[string]any)
	if !ok {
		t.Fatalf("%s missing or not an object", key)
	}
	return v
}

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func baseURL() string {
	return strings.TrimRight(getEnv("FD_BASE_URL", "http://localhost:8000"), "/")
}

func requireAPIKey(t *testing.T) string {
	t.Helper()
	key := os.Getenv("FD_INTEGRATION_API_KEY")
	if key == "" {
		t.Skip("FD_INTEGRATION_API_KEY is required for protected endpoint integration tests")
	}
	return key
}

func newClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}

func getIntegration(t *testing.T, path string) *http.Response {
	t.Helper()
	resp, err := newClient().Get(baseURL() + path)
	if err != nil {
		t.Skipf("API not running at %s: %v", baseURL(), err)
	}
	return resp
}

func getIntegrationAuth(t *testing.T, path string, apiKey string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL()+path, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := newClient().Do(req)
	if err != nil {
		t.Skipf("API not running at %s: %v", baseURL(), err)
	}
	return resp
}

func postIntegrationJSON(t *testing.T, path string, body any, apiKey string) *http.Response {
	t.Helper()
	jsonBody, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, baseURL()+path, bytes.NewBuffer(jsonBody))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := newClient().Do(req)
	if err != nil {
		t.Skipf("API not running at %s: %v", baseURL(), err)
	}
	return resp
}

func postIntegrationRaw(t *testing.T, path string, body []byte, apiKey string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL()+path, bytes.NewBuffer(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := newClient().Do(req)
	if err != nil {
		t.Skipf("API not running at %s: %v", baseURL(), err)
	}
	return resp
}

func decodeJSON(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode JSON response: %v", err)
	}
	return body
}

func requireStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode == want {
		return
	}
	payload, _ := io.ReadAll(resp.Body)
	t.Fatalf("expected status %d, got %d body=%s", want, resp.StatusCode, string(payload))
}

func uniqueInput(label string) string {
	return fmt.Sprintf("m050 %s %d", label, time.Now().UnixNano())
}

func intFromJSONNumber(t *testing.T, value any) int {
	t.Helper()
	number, ok := value.(float64)
	if !ok {
		t.Fatalf("expected JSON number, got %T", value)
	}
	return int(number)
}

func embeddingData(t *testing.T, body map[string]any, index int) map[string]any {
	t.Helper()
	items, ok := body["data"].([]any)
	if !ok || len(items) <= index {
		t.Fatalf("expected data[%d] in embeddings response, got %T len=%d", index, body["data"], len(items))
	}
	item, ok := items[index].(map[string]any)
	if !ok {
		t.Fatalf("expected data[%d] object, got %T", index, items[index])
	}
	return item
}

func assertEmbeddingDimensions(t *testing.T, item map[string]any, want int) {
	t.Helper()
	if got := intFromJSONNumber(t, item["dimensions"]); got != want {
		t.Fatalf("expected dimensions=%d, got %d", want, got)
	}
	embedding, ok := item["embedding"].([]any)
	if !ok {
		t.Fatalf("expected float embedding array, got %T", item["embedding"])
	}
	if len(embedding) != want {
		t.Fatalf("expected embedding length %d, got %d", want, len(embedding))
	}
}

func assertCacheHeader(t *testing.T, resp *http.Response, want string) {
	t.Helper()
	if got := resp.Header.Get("X-Cache"); !strings.EqualFold(got, want) {
		t.Fatalf("expected X-Cache=%s, got %q", want, got)
	}
}

func TestPublicRuntimeDiagnostics(t *testing.T) {
	for _, path := range []string{"/live", "/ready"} {
		resp := getIntegration(t, path)
		requireStatus(t, resp, http.StatusOK)
		resp.Body.Close()
	}

	resp := getIntegration(t, "/health")
	defer resp.Body.Close()
	requireStatus(t, resp, http.StatusOK)
	health := decodeJSON(t, resp)
	if health["status"] != "ok" {
		t.Fatalf("expected health status=ok, got %v", health["status"])
	}
	runtime, ok := health["runtime"].(map[string]any)
	if !ok {
		t.Fatalf("expected health.runtime object, got %T", health["runtime"])
	}
	for _, field := range []string{"max_client_batch_size", "recommended_batch_size", "upstream_timeout_seconds"} {
		if v := intFromJSONNumber(t, runtime[field]); v <= 0 {
			t.Fatalf("expected positive health.runtime.%s, got %d", field, v)
		}
	}
	if raw, exists := runtime["max_batch_requests"]; exists {
		if v := intFromJSONNumber(t, raw); v <= 0 {
			t.Fatalf("expected positive health.runtime.max_batch_requests when present, got %d", v)
		}
	}
	deps, ok := health["dependencies"].(map[string]any)
	if !ok {
		t.Fatalf("expected health.dependencies object, got %T", health["dependencies"])
	}
	for _, depName := range []string{"tei", "valkey"} {
		dep, ok := deps[depName].(map[string]any)
		if !ok {
			t.Fatalf("expected health.dependencies.%s object, got %T", depName, deps[depName])
		}
		if reachable, _ := dep["reachable"].(bool); !reachable {
			t.Fatalf("expected health.dependencies.%s.reachable=true, got %+v", depName, dep)
		}
	}
	if _, ok := health["in_flight_capacity"].(float64); !ok {
		t.Fatalf("expected health.in_flight_capacity number, got %T", health["in_flight_capacity"])
	}

	helpResp := getIntegration(t, "/help")
	defer helpResp.Body.Close()
	requireStatus(t, helpResp, http.StatusOK)
	help := decodeJSON(t, helpResp)
	if help["service"] != "fd-api" {
		t.Fatalf("expected help.service=fd-api, got %v", help["service"])
	}
	if endpoints, ok := help["endpoints"].([]any); !ok || len(endpoints) < 18 {
		t.Fatalf("expected >=18 help endpoints, got %T len=%d", help["endpoints"], len(endpoints))
	}

	helpTextResp := getIntegration(t, "/help?format=text")
	defer helpTextResp.Body.Close()
	requireStatus(t, helpTextResp, http.StatusOK)
	if ct := helpTextResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("expected text/plain on /help?format=text, got %q", ct)
	}
	helpTextBytes, err := io.ReadAll(helpTextResp.Body)
	if err != nil {
		t.Fatalf("read /help?format=text: %v", err)
	}
	if !strings.Contains(string(helpTextBytes), "/v1/embeddings") || !strings.Contains(string(helpTextBytes), "QUICK START") {
		t.Fatalf("unexpected /help?format=text body")
	}
}

func TestPublicCORSPreflightIncludesStandardHeaders(t *testing.T) {
	req, err := http.NewRequest(http.MethodOptions, baseURL()+"/v1/embeddings", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Origin", "https://example.test")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	resp, err := newClient().Do(req)
	if err != nil {
		t.Skipf("API not running at %s: %v", baseURL(), err)
	}
	defer resp.Body.Close()
	requireStatus(t, resp, http.StatusNoContent)
	if !strings.HasPrefix(resp.Header.Get("Server"), "fd/") {
		t.Fatalf("Server = %q, want fd/ prefix", resp.Header.Get("Server"))
	}
	if resp.Header.Get("X-Request-Id") == "" {
		t.Fatal("OPTIONS preflight missing X-Request-Id")
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if resp.Header.Get("Access-Control-Allow-Methods") == "" {
		t.Fatal("OPTIONS preflight missing Access-Control-Allow-Methods")
	}
}

func TestAuthenticatedMetricsDiagnostics(t *testing.T) {
	apiKey := requireAPIKey(t)
	metricsResp := getIntegrationAuth(t, "/metrics", apiKey)
	defer metricsResp.Body.Close()
	requireStatus(t, metricsResp, http.StatusOK)
	metricsBody, err := io.ReadAll(metricsResp.Body)
	if err != nil {
		t.Fatalf("read metrics body: %v", err)
	}
	metrics := string(metricsBody)
	for _, needle := range []string{"fd_in_flight_requests", "fd_in_flight_capacity", `fd_cache_entries{tier="l1"}`} {
		if !strings.Contains(metrics, needle) {
			t.Fatalf("expected metrics to contain %s", needle)
		}
	}
}

func TestProtectedEndpointsRequireAuth(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		body any
	}{
		{name: "embeddings", path: "/v1/embeddings", body: map[string]any{"model": "deepvk/USER-bge-m3", "input": "hello world"}},
		{name: "cache flush", path: "/v1/cache/flush", body: map[string]any{}},
		{name: "cache delete", path: "/v1/cache/delete", body: map[string]any{"input": "hello world"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := postIntegrationJSON(t, tc.path, tc.body, "")
			defer resp.Body.Close()
			requireStatus(t, resp, http.StatusUnauthorized)
		})
	}
}

func TestAuthenticatedEmbeddingDimensionsAndBatch(t *testing.T) {
	apiKey := requireAPIKey(t)
	dimensions := 512
	resp := postIntegrationJSON(t, "/v1/embeddings", map[string]any{
		"model":      "deepvk/USER-bge-m3",
		"input":      []string{uniqueInput("dimensions-a"), uniqueInput("dimensions-b")},
		"dimensions": dimensions,
	}, apiKey)
	defer resp.Body.Close()
	requireStatus(t, resp, http.StatusOK)
	assertCacheHeader(t, resp, "MISS")

	body := decodeJSON(t, resp)
	if body["object"] != "list" {
		t.Fatalf("expected object=list, got %v", body["object"])
	}
	assertEmbeddingDimensions(t, embeddingData(t, body, 0), dimensions)
	assertEmbeddingDimensions(t, embeddingData(t, body, 1), dimensions)
}

func TestAuthenticatedInvalidRequestsUseCurrentValidation(t *testing.T) {
	apiKey := requireAPIKey(t)

	invalidJSON := postIntegrationRaw(t, "/v1/embeddings", []byte(`{invalid}`), apiKey)
	defer invalidJSON.Body.Close()
	requireStatus(t, invalidJSON, http.StatusBadRequest)

	emptyInput := postIntegrationJSON(t, "/v1/embeddings", map[string]any{
		"model": "deepvk/USER-bge-m3",
		"input": []string{},
	}, apiKey)
	defer emptyInput.Body.Close()
	requireStatus(t, emptyInput, http.StatusBadRequest)

	missingModel := postIntegrationJSON(t, "/v1/embeddings", map[string]any{
		"input": uniqueInput("missing-model"),
	}, apiKey)
	defer missingModel.Body.Close()
	requireStatus(t, missingModel, http.StatusOK)
}

func TestAuthenticatedEmbeddingCacheInvalidation(t *testing.T) {
	apiKey := requireAPIKey(t)
	inputForFlush := uniqueInput("flush")
	inputForDelete := uniqueInput("delete")

	flush := postIntegrationJSON(t, "/v1/cache/flush", map[string]any{}, apiKey)
	defer flush.Body.Close()
	requireStatus(t, flush, http.StatusOK)

	first := postIntegrationJSON(t, "/v1/embeddings", map[string]any{"input": inputForFlush}, apiKey)
	requireStatus(t, first, http.StatusOK)
	assertCacheHeader(t, first, "MISS")
	first.Body.Close()

	second := postIntegrationJSON(t, "/v1/embeddings", map[string]any{"input": inputForFlush}, apiKey)
	requireStatus(t, second, http.StatusOK)
	assertCacheHeader(t, second, "HIT")
	second.Body.Close()

	flush = postIntegrationJSON(t, "/v1/cache/flush", map[string]any{}, apiKey)
	requireStatus(t, flush, http.StatusOK)
	flushBody := decodeJSON(t, flush)
	flush.Body.Close()
	if flushBody["flushed"] != true {
		t.Fatalf("expected flushed=true, got %v", flushBody["flushed"])
	}

	afterFlush := postIntegrationJSON(t, "/v1/embeddings", map[string]any{"input": inputForFlush}, apiKey)
	requireStatus(t, afterFlush, http.StatusOK)
	assertCacheHeader(t, afterFlush, "MISS")
	afterFlush.Body.Close()

	deleteFirst := postIntegrationJSON(t, "/v1/embeddings", map[string]any{"input": inputForDelete}, apiKey)
	requireStatus(t, deleteFirst, http.StatusOK)
	assertCacheHeader(t, deleteFirst, "MISS")
	deleteFirst.Body.Close()

	deleteSecond := postIntegrationJSON(t, "/v1/embeddings", map[string]any{"input": inputForDelete}, apiKey)
	requireStatus(t, deleteSecond, http.StatusOK)
	assertCacheHeader(t, deleteSecond, "HIT")
	deleteSecond.Body.Close()

	deleteResp := postIntegrationJSON(t, "/v1/cache/delete", map[string]any{"input": inputForDelete, "dimensions": 1024}, apiKey)
	requireStatus(t, deleteResp, http.StatusOK)
	deleteBody := decodeJSON(t, deleteResp)
	deleteResp.Body.Close()
	if got := intFromJSONNumber(t, deleteBody["deleted"]); got != 1 {
		t.Fatalf("expected deleted=1, got %d", got)
	}

	afterDelete := postIntegrationJSON(t, "/v1/embeddings", map[string]any{"input": inputForDelete}, apiKey)
	requireStatus(t, afterDelete, http.StatusOK)
	assertCacheHeader(t, afterDelete, "MISS")
	afterDelete.Body.Close()
}

func TestAuthenticatedETagBatchValidationAndTraceFiltering(t *testing.T) {
	apiKey := requireAPIKey(t)

	infoResp := getIntegrationAuth(t, "/info", apiKey)
	requireStatus(t, infoResp, http.StatusOK)
	infoETag := infoResp.Header.Get("ETag")
	infoResp.Body.Close()
	if infoETag == "" {
		t.Fatal("GET /info missing ETag")
	}

	infoReq, err := http.NewRequest(http.MethodGet, baseURL()+"/info", nil)
	if err != nil {
		t.Fatalf("build /info request: %v", err)
	}
	infoReq.Header.Set("Authorization", "Bearer "+apiKey)
	infoReq.Header.Set("If-None-Match", infoETag)
	info304, err := newClient().Do(infoReq)
	if err != nil {
		t.Fatalf("GET /info If-None-Match: %v", err)
	}
	requireStatus(t, info304, http.StatusNotModified)
	info304.Body.Close()

	embBody := map[string]any{"input": uniqueInput("etag")}
	first := postIntegrationJSON(t, "/v1/embeddings", embBody, apiKey)
	requireStatus(t, first, http.StatusOK)
	embETag := first.Header.Get("ETag")
	first.Body.Close()
	if embETag == "" {
		t.Fatal("POST /v1/embeddings missing ETag")
	}
	rawBody, _ := json.Marshal(embBody)
	condReq, err := http.NewRequest(http.MethodPost, baseURL()+"/v1/embeddings", bytes.NewReader(rawBody))
	if err != nil {
		t.Fatalf("build conditional embeddings request: %v", err)
	}
	condReq.Header.Set("Content-Type", "application/json")
	condReq.Header.Set("Authorization", "Bearer "+apiKey)
	condReq.Header.Set("If-None-Match", embETag)
	emb304, err := newClient().Do(condReq)
	if err != nil {
		t.Fatalf("POST /v1/embeddings If-None-Match: %v", err)
	}
	requireStatus(t, emb304, http.StatusNotModified)
	emb304.Body.Close()

	oversizedUser := postIntegrationJSON(t, "/v1/embeddings", map[string]any{
		"input": "hello",
		"user":  strings.Repeat("u", 257),
	}, apiKey)
	requireStatus(t, oversizedUser, http.StatusRequestEntityTooLarge)
	oversizedUserBody := decodeJSON(t, oversizedUser)
	oversizedUser.Body.Close()
	if errObj, _ := oversizedUserBody["error"].(map[string]any); errObj["code"] != "input_too_long" || errObj["param"] != "user" {
		t.Fatalf("unexpected oversized user envelope: %+v", oversizedUserBody)
	}

	badDimType := postIntegrationRaw(t, "/v1/embeddings", []byte(`{"input":"hello","dimensions":"1024"}`), apiKey)
	requireStatus(t, badDimType, http.StatusBadRequest)
	badDimBody := decodeJSON(t, badDimType)
	badDimType.Body.Close()
	if errObj, _ := badDimBody["error"].(map[string]any); errObj["code"] != "dimensions_invalid" || errObj["param"] != "dimensions" {
		t.Fatalf("unexpected dimensions type error envelope: %+v", badDimBody)
	}

	v1Batch := postIntegrationJSON(t, "/v1/batch", map[string]any{
		"batches": [][]string{{uniqueInput("b1"), uniqueInput("b2")}, {uniqueInput("b3")}},
	}, apiKey)
	requireStatus(t, v1Batch, http.StatusOK)
	v1BatchBody := decodeJSON(t, v1Batch)
	v1Batch.Body.Close()
	if groups, ok := v1BatchBody["batches"].([]any); !ok || len(groups) != 2 {
		t.Fatalf("unexpected /v1/batch response: %+v", v1BatchBody)
	}

	legacyBatch := postIntegrationJSON(t, "/embeddings/batch", map[string]any{
		"inputs": []string{uniqueInput("legacy")},
	}, apiKey)
	requireStatus(t, legacyBatch, http.StatusOK)
	legacyBody := decodeJSON(t, legacyBatch)
	legacyBatch.Body.Close()
	if embs, ok := legacyBody["embeddings"].([]any); !ok || len(embs) != 1 {
		t.Fatalf("unexpected /embeddings/batch response: %+v", legacyBody)
	}

	tracesResp := getIntegrationAuth(t, "/v1/traces", apiKey)
	requireStatus(t, tracesResp, http.StatusOK)
	var traces []map[string]any
	if err := json.NewDecoder(tracesResp.Body).Decode(&traces); err != nil {
		tracesResp.Body.Close()
		t.Fatalf("decode /v1/traces: %v", err)
	}
	tracesResp.Body.Close()
	for _, entry := range traces {
		path, _ := entry["path"].(string)
		switch path {
		case "/live", "/ready", "/health", "/v1/healthcheck", "/metrics", "/v1/traces":
			t.Fatalf("probe/metrics path %q leaked into /v1/traces", path)
		}
	}
}

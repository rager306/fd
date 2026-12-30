package main

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"fd-api/batch"
	"fd-api/buildinfo"
	"fd-api/cache"
	"fd-api/handlers"
	"fd-api/lifecycle"
	"fd-api/middleware"
	"fd-api/observability"
	"fd-api/openapi"

	"github.com/gin-gonic/gin"
)

var ginParamPattern = regexp.MustCompile(`:([A-Za-z0-9_]+)`)

func normalizeGinPathToOpenAPI(path string) string {
	return ginParamPattern.ReplaceAllString(path, `{$1}`)
}

func TestOpenAPIRouteAndSecurityParity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r, stopServices := newParityRouter(t, true, true)
	defer stopServices()

	liveRoutes := make(map[string]string)
	for _, rt := range r.Routes() {
		key := strings.ToUpper(rt.Method) + " " + normalizeGinPathToOpenAPI(rt.Path)
		liveRoutes[key] = rt.Path
	}

	specOps := collectOpenAPIOps(t, openapi.Spec())
	for key := range liveRoutes {
		if _, ok := specOps[key]; !ok {
			t.Errorf("live Gin route %q is missing from openapi.json", key)
		}
	}
	for key := range specOps {
		if _, ok := liveRoutes[key]; !ok {
			t.Errorf("documented OpenAPI operation %q is not registered on Gin router", key)
		}
	}

	assertOpenAPIAuthParity(t, r.Routes(), liveRoutes, specOps)
}

func newParityRouter(t *testing.T, queueEnabled, batchEnabled bool) (r *gin.Engine, stop func()) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	state := lifecycle.NewState()
	info := buildinfo.New(buildinfo.Info{Version: "2.0.0", Model: lifecycleTestModel})
	metrics := observability.NewMetrics()
	traces := observability.NewTraceStore(16, true)
	tiered := cache.NewTieredCache(nil, nil, time.Second)
	emb := staticLifecycleEmbedder()

	var batchCfg batchRoutesConfig
	if batchEnabled {
		store, err := batch.NewStore(t.TempDir(), time.Hour)
		if err != nil {
			t.Fatalf("batch.NewStore: %v", err)
		}
		mgr := batch.NewManager(
			batch.Config{ModelID: lifecycleTestModel, LocalWorkerEnabled: false},
			store,
			emb,
			tiered,
			state.InFlightCount,
			func() int { return 4 },
			logger,
			batch.MetricsHooks{},
		)
		batchCfg = batchRoutesConfig{
			manager:   mgr,
			ioTimeout: time.Minute,
			metrics:   metrics,
			logger:    logger,
		}
	}

	r = gin.New()
	stop = mountServiceRoutes(r, serviceRoutesConfig{
		buildInfo:           info,
		runtimeHealth:       &handlers.RuntimeHealth{Backend: "tei", Model: lifecycleTestModel, Dimensions: 1024},
		lifecycleState:      state,
		metrics:             metrics,
		traces:              traces,
		healthHandler:       handlers.NewHealthHandlerWithState(&handlers.RuntimeHealth{Backend: "tei"}, state),
		warmupHandler:       handlers.NewWarmupHandler(state, emb, time.Second),
		cacheHandler:        handlers.NewCacheHandler(tiered),
		embedHandler:        handlers.NewEmbeddingsHandler(emb, tiered, lifecycleTestModel, logger),
		v1BatchHandler:      handlers.NewV1BatchHandler(emb, tiered, logger),
		batchHandler:        handlers.NewBatchHandler(emb, tiered, lifecycleTestModel, logger),
		userRateLimit:       middleware.UserRateLimitFromEnv(),
		maxInFlightCapacity: 0,
		queueEnabled:        queueEnabled,
		batchEnabled:        batchEnabled,
		queueConfig: queueRoutesConfig{
			queueLimits: queueLimits{
				queueCap:         8,
				resultMaxBytes:   1 << 20,
				resultMaxEntries: 16,
				batchMaxSize:     32,
				batchWindow:      time.Millisecond,
			},
			modelID:         lifecycleTestModel,
			embeddingClient: emb,
			cache:           tiered,
			lifecycleState:  state,
			userRateLimit:   middleware.UserRateLimitFromEnv(),
			metrics:         metrics,
			logger:          logger,
		},
		batchConfig: batchCfg,
	})
	return r, stop
}

func collectOpenAPIOps(t *testing.T, spec map[string]any) map[string]map[string]any {
	t.Helper()
	pathsMap, ok := spec["paths"].(map[string]any)
	if !ok {
		t.Fatal("openapi paths missing or invalid")
	}
	ops := make(map[string]map[string]any)
	for path, rawItem := range pathsMap {
		item, ok := rawItem.(map[string]any)
		if !ok {
			t.Fatalf("path %s is not an object", path)
		}
		for method, rawOp := range item {
			upper := strings.ToUpper(method)
			switch upper {
			case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
				op, ok := rawOp.(map[string]any)
				if !ok {
					t.Fatalf("operation %s %s is not an object", upper, path)
				}
				ops[upper+" "+path] = op
			}
		}
	}
	return ops
}

func assertOpenAPIAuthParity(t *testing.T, routes gin.RoutesInfo, liveRoutes map[string]string, specOps map[string]map[string]any) {
	t.Helper()
	authProbe := gin.New()
	authProbe.Use(middleware.APIKeyAuth("parity-test-secret"))
	for _, rt := range routes {
		authProbe.Handle(rt.Method, rt.Path, func(c *gin.Context) {
			c.Status(http.StatusOK)
		})
	}
	for key, ginPath := range liveRoutes {
		op, ok := specOps[key]
		if !ok {
			continue
		}
		parts := strings.SplitN(key, " ", 2)
		samplePath := strings.ReplaceAll(ginPath, ":id", "sample-id")
		w := httptest.NewRecorder()
		authProbe.ServeHTTP(w, httptest.NewRequest(parts[0], samplePath, http.NoBody))

		sec, hasSec := op["security"]
		list, isSlice := sec.([]any)
		hasEmptySec := hasSec && isSlice && len(list) == 0
		if w.Code == http.StatusOK && !hasEmptySec {
			t.Errorf("public route %q must declare security: [] in openapi.json, got %#v", key, sec)
		}
		if w.Code != http.StatusOK && hasEmptySec {
			t.Errorf("protected route %q must not declare empty security: [] in openapi.json", key)
		}
	}
}

func TestHelpEndpointCoversAllLiveRoutesAndAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r, stopServices := newParityRouter(t, true, true)
	defer stopServices()

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/help", http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /help status = %d, want 200", w.Code)
	}
	var help handlers.HelpResponse
	if err := json.Unmarshal(w.Body.Bytes(), &help); err != nil {
		t.Fatalf("unmarshal /help: %v", err)
	}

	helpOps := make(map[string]handlers.HelpEndpoint, len(help.Endpoints))
	for _, ep := range help.Endpoints {
		key := strings.ToUpper(ep.Method) + " " + ep.Path
		helpOps[key] = ep
	}

	authProbe := gin.New()
	authProbe.Use(middleware.APIKeyAuth("help-parity-secret"))
	for _, rt := range r.Routes() {
		authProbe.Handle(rt.Method, rt.Path, func(c *gin.Context) { c.Status(http.StatusOK) })
	}

	liveOps := make(map[string]bool)
	for _, rt := range r.Routes() {
		key := strings.ToUpper(rt.Method) + " " + rt.Path
		liveOps[key] = true
		ep, ok := helpOps[key]
		if !ok {
			t.Errorf("live route %q is missing from GET /help", key)
			continue
		}
		if !ep.Enabled {
			t.Errorf("live route %q should report enabled=true in GET /help", key)
		}

		samplePath := strings.ReplaceAll(rt.Path, ":id", "sample-id")
		pw := httptest.NewRecorder()
		authProbe.ServeHTTP(pw, httptest.NewRequest(rt.Method, samplePath, http.NoBody))
		wantAuth := "bearer"
		if pw.Code == http.StatusOK {
			wantAuth = "public"
		}
		if ep.Auth != wantAuth {
			t.Errorf("route %q auth in GET /help = %q, want %q", key, ep.Auth, wantAuth)
		}
	}
	for key := range helpOps {
		if !liveOps[key] {
			t.Errorf("GET /help documents unregistered route %q", key)
		}
	}
}

func TestOpenAPIBatchRoutesDocumentServerAndConflictErrors(t *testing.T) {
	specOps := collectOpenAPIOps(t, openapi.Spec())
	conflictOps := map[string]bool{
		"DELETE /v1/files/{id}":        true,
		"POST /v1/batches":             true,
		"POST /v1/batches/{id}/cancel": true,
		"GET /v1/batches/{id}/misses":  true,
		"POST /v1/batches/{id}/ingest": true,
	}

	batchOpCount := 0
	for key, op := range specOps {
		if !strings.Contains(key, " /v1/files") && !strings.Contains(key, " /v1/batches") {
			continue
		}
		batchOpCount++
		responses, ok := op["responses"].(map[string]any)
		if !ok {
			t.Fatalf("operation %q missing responses object", key)
		}
		for _, code := range []string{"401", "429", "500"} {
			if _, has := responses[code]; !has {
				t.Errorf("operation %q must document %s error response in openapi.json", key, code)
			}
		}
		if conflictOps[key] {
			if _, has := responses["409"]; !has {
				t.Errorf("operation %q must document 409 conflict response in openapi.json", key)
			}
		}
		if key == "POST /v1/batches/{id}/ingest" {
			if _, has := responses["422"]; !has {
				t.Errorf("operation %q must document 422 parity_mismatch response in openapi.json", key)
			}
		}
	}
	if batchOpCount < 10 {
		t.Fatalf("expected at least 10 batch/file operations in openapi.json, got %d", batchOpCount)
	}
}

func openAPIMap(t *testing.T, parent map[string]any, key, message string) map[string]any {
	t.Helper()
	value, ok := parent[key].(map[string]any)
	if !ok {
		t.Fatal(message)
	}
	return value
}

func batchObjectProperties(t *testing.T, spec map[string]any) map[string]any {
	t.Helper()
	components := openAPIMap(t, spec, "components", "openapi components missing or invalid")
	schemas := openAPIMap(t, components, "schemas", "openapi components.schemas missing or invalid")
	batchObj := openAPIMap(t, schemas, "BatchObject", "BatchObject schema missing or invalid")
	return openAPIMap(t, batchObj, "properties", "BatchObject.properties missing or invalid")
}

func batchObjectStatusEnum(t *testing.T, props map[string]any) []any {
	t.Helper()
	status := openAPIMap(t, props, "status", "BatchObject.properties.status missing or invalid")
	rawEnum, ok := status["enum"].([]any)
	if !ok {
		t.Fatalf("BatchObject.properties.status.enum missing or not an array: %T", status["enum"])
	}
	return rawEnum
}

func enumString(t *testing.T, v any) string {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("BatchObject.properties.status.enum entry is not a string: %T", v)
	}
	return s
}

func stringEnum(t *testing.T, rawEnum []any) []string {
	t.Helper()
	got := make([]string, 0, len(rawEnum))
	for _, v := range rawEnum {
		got = append(got, enumString(t, v))
	}
	return got
}

func assertNoFinalizingAt(t *testing.T, props map[string]any) {
	t.Helper()
	if _, has := props["finalizing_at"]; has {
		t.Error("BatchObject must not document finalizing_at; the batch lifecycle has no finalizing state")
	}
}

func TestOpenAPIBatchObjectStatusLifecycleParity(t *testing.T) {
	props := batchObjectProperties(t, openapi.Spec())
	assertNoFinalizingAt(t, props)
	got := stringEnum(t, batchObjectStatusEnum(t, props))
	want := []string{
		string(batch.StatusValidating),
		string(batch.StatusInProgress),
		string(batch.StatusCompleted),
		string(batch.StatusFailed),
		string(batch.StatusExpired),
		string(batch.StatusCancelling),
		string(batch.StatusCancelled),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("BatchObject.status enum = %v, want exactly 7 statuses %v", got, want)
	}
}

const (
	contractDocsDir   = "../docs"
	contractDocPath   = "../docs/same-host-embedding-service-contract.md"
	leadingPathChars  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-/"
	trailingPathChars = leadingPathChars + "{}"
)

func readContractSectionOne(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat(contractDocsDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// api/Dockerfile.tests copies only api/, so ../docs is absent in container test images; CI runs from the repo tree.
			t.Skipf("docs dir not present at %s (skipping in isolated api/ test context)", contractDocsDir)
		}
		t.Fatalf("stat docs dir %s: %v", contractDocsDir, err)
	}
	data, err := os.ReadFile(contractDocPath)
	if err != nil {
		t.Fatalf("read contract doc %s: %v", contractDocPath, err)
	}
	content := string(data)
	start := strings.Index(content, "## 1. Endpoints")
	if start == -1 {
		t.Fatalf("contract doc %s missing %q heading", contractDocPath, "## 1. Endpoints")
	}
	rest := content[start:]
	end := strings.Index(rest, "\n## 2.")
	if end == -1 {
		t.Fatalf("contract doc %s missing %q heading after section 1", contractDocPath, "## 2.")
	}
	return rest[:end]
}

func containsExactPath(text, path string) bool {
	offset := 0
	for {
		idx := strings.Index(text[offset:], path)
		if idx == -1 {
			return false
		}
		start := offset + idx
		end := start + len(path)
		prevOK := start == 0 || strings.IndexByte(leadingPathChars, text[start-1]) == -1
		nextOK := end == len(text) || strings.IndexByte(trailingPathChars, text[end]) == -1
		if prevOK && nextOK {
			return true
		}
		offset = start + 1
	}
}

func TestContractDocSectionOneCoversAllOpenAPIPaths(t *testing.T) {
	sectionOne := readContractSectionOne(t)
	pathsMap, ok := openapi.Spec()["paths"].(map[string]any)
	if !ok {
		t.Fatal("openapi paths missing or invalid")
	}
	if len(pathsMap) == 0 {
		t.Fatal("openapi paths map is empty")
	}
	for path := range pathsMap {
		if !containsExactPath(sectionOne, path) {
			t.Errorf("OpenAPI path %q is missing verbatim from %s §1", path, contractDocPath)
		}
	}
}

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type optInClient struct {
	t      *testing.T
	apiKey string
}

type optInFeature struct {
	name string
}

type optInInput struct {
	text string
}

type optInListQuery struct {
	path string
	id   string
}

type optInFile struct {
	id string
}

type optInBatch struct {
	id string
}

type optInMetric struct {
	name string
}

type optInQueueReceipt struct {
	requestID string
	headerID  string
	body      map[string]any
}

var (
	queueFeature      = optInFeature{name: "queue_enabled"}
	batchFeature      = optInFeature{name: "batch_enabled"}
	coalescingFeature = optInFeature{name: "coalescing_enabled"}
)

func newOptInClient(t *testing.T) *optInClient {
	t.Helper()
	return &optInClient{t: t}
}

func (c *optInClient) authorize() {
	c.t.Helper()
	c.apiKey = requireAPIKey(c.t)
}

func (c *optInClient) helpFeatures() map[string]any {
	c.t.Helper()
	resp := getIntegration(c.t, "/help")
	defer resp.Body.Close()
	requireStatus(c.t, resp, http.StatusOK)
	body := decodeJSON(c.t, resp)
	features, ok := body["features"].(map[string]any)
	if !ok {
		c.t.Fatalf("GET /help missing features object: %+v", body)
	}
	return features
}

func (c *optInClient) featureEnabled(feature optInFeature) bool {
	c.t.Helper()
	enabled, ok := c.helpFeatures()[feature.name].(bool)
	if !ok {
		c.t.Fatalf("GET /help features.%s is not boolean", feature.name)
	}
	return enabled
}

func (c *optInClient) assertEmbeddingData(body map[string]any) {
	c.t.Helper()
	data, ok := body["data"].([]any)
	if !ok {
		c.t.Fatalf("expected embedding data array, got %T", body["data"])
	}
	if len(data) == 0 {
		c.t.Fatalf("expected non-empty embedding data, got %T len=%d", body["data"], len(data))
	}
	_ = embeddingData(c.t, body, 0)
}

func (c *optInClient) submitQueue(input optInInput) optInQueueReceipt {
	c.t.Helper()
	resp := postIntegrationJSON(c.t, "/v1/queue", map[string]any{"input": input.text}, c.apiKey)
	defer resp.Body.Close()
	requireStatus(c.t, resp, http.StatusAccepted)
	body := decodeJSON(c.t, resp)
	requestID, _ := body["request_id"].(string)
	return optInQueueReceipt{
		requestID: requestID,
		headerID:  resp.Header.Get("X-Request-Id"),
		body:      body,
	}
}

func (c *optInClient) pollQueueCompleted(receipt optInQueueReceipt) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	path := "/v1/queue/" + url.PathEscape(receipt.requestID)
	for time.Now().Before(deadline) {
		resp := getIntegrationAuth(c.t, path, c.apiKey)
		if resp.StatusCode == http.StatusAccepted {
			resp.Body.Close()
			time.Sleep(200 * time.Millisecond)
			continue
		}
		defer resp.Body.Close()
		requireStatus(c.t, resp, http.StatusOK)
		return decodeJSON(c.t, resp)
	}
	c.t.Fatalf("queue request %s did not complete within 30s", receipt.requestID)
	return nil
}

func TestOptInQueueSmoke(t *testing.T) {
	client := newOptInClient(t)
	if !client.featureEnabled(queueFeature) {
		t.Skip("queue_enabled=false in GET /help; enable FD_QUEUE_ENABLED to run this smoke test")
	}
	client.authorize()
	input := optInInput{text: uniqueInput("optin-queue")}
	receipt := client.submitQueue(input)
	if receipt.requestID == "" {
		t.Fatalf("POST /v1/queue missing request_id: %+v", receipt.body)
	}
	if receipt.headerID != receipt.requestID {
		t.Fatalf("POST /v1/queue X-Request-Id=%q, want %q", receipt.headerID, receipt.requestID)
	}
	completed := client.pollQueueCompleted(receipt)
	client.assertEmbeddingData(completed)
}

func (c *optInClient) batchJSONLUploadBody(input optInInput) []byte {
	c.t.Helper()
	line := map[string]any{
		"custom_id": fmt.Sprintf("optin-%d", time.Now().UnixNano()),
		"method":    http.MethodPost,
		"url":       "/v1/embeddings",
		"body":      map[string]any{"input": []string{input.text}},
	}
	raw, err := json.Marshal(line)
	if err != nil {
		c.t.Fatalf("marshal batch JSONL line: %v", err)
	}
	return append(raw, '\n')
}

func (c *optInClient) uploadBatchFile(input optInInput) optInFile {
	c.t.Helper()
	upload := postIntegrationRaw(c.t, "/v1/files?filename=optin.jsonl&purpose=batch", c.batchJSONLUploadBody(input), c.apiKey)
	defer upload.Body.Close()
	requireStatus(c.t, upload, http.StatusOK)
	uploadBody := decodeJSON(c.t, upload)
	fileID, _ := uploadBody["id"].(string)
	if fileID == "" {
		c.t.Fatalf("POST /v1/files missing id: %+v", uploadBody)
	}
	return optInFile{id: fileID}
}

func (c *optInClient) assertListed(query optInListQuery) {
	c.t.Helper()
	resp := getIntegrationAuth(c.t, query.path, c.apiKey)
	defer resp.Body.Close()
	requireStatus(c.t, resp, http.StatusOK)
	body := decodeJSON(c.t, resp)
	items, ok := body["data"].([]any)
	if !ok {
		c.t.Fatalf("%s missing data array: %+v", query.path, body)
	}
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := obj["id"].(string); id == query.id {
			return
		}
	}
	c.t.Fatalf("%s did not include %s", query.path, query.id)
}

func (c *optInClient) createExternalBatch(file optInFile) optInBatch {
	c.t.Helper()
	resp := postIntegrationJSON(c.t, "/v1/batches", map[string]any{
		"input_file_id":     file.id,
		"endpoint":          "/v1/embeddings",
		"completion_window": "24h",
		"fd_options":        map[string]any{"execution_mode": "external"},
	}, c.apiKey)
	defer resp.Body.Close()
	requireStatus(c.t, resp, http.StatusOK)
	body := decodeJSON(c.t, resp)
	id, _ := body["id"].(string)
	if id == "" {
		c.t.Fatalf("POST /v1/batches missing id: %+v", body)
	}
	return optInBatch{id: id}
}

func (c *optInClient) cancelBatch(batch optInBatch) string {
	c.t.Helper()
	path := "/v1/batches/" + url.PathEscape(batch.id) + "/cancel"
	resp := postIntegrationJSON(c.t, path, map[string]any{}, c.apiKey)
	defer resp.Body.Close()
	requireStatus(c.t, resp, http.StatusOK)
	body := decodeJSON(c.t, resp)
	status, _ := body["status"].(string)
	return status
}

func (c *optInClient) deleteFile(file optInFile) (*http.Response, error) {
	c.t.Helper()
	req, err := http.NewRequest(http.MethodDelete, baseURL()+"/v1/files/"+url.PathEscape(file.id), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	return newClient().Do(req)
}

func (c *optInClient) cleanupFile(file optInFile) {
	c.t.Helper()
	resp, err := c.deleteFile(file)
	if err == nil {
		resp.Body.Close()
	}
}

func TestOptInBatchSmoke(t *testing.T) {
	client := newOptInClient(t)
	if !client.featureEnabled(batchFeature) {
		t.Skip("batch_enabled=false in GET /help; enable FD_BATCH_ENABLED to run this smoke test")
	}
	client.authorize()
	file := client.uploadBatchFile(optInInput{text: uniqueInput("optin-batch")})
	t.Cleanup(func() { client.cleanupFile(file) })
	client.assertListed(optInListQuery{path: "/v1/files?limit=100", id: file.id})

	batch := client.createExternalBatch(file)
	client.assertListed(optInListQuery{path: "/v1/batches?limit=100", id: batch.id})
	if status := client.cancelBatch(batch); status != "cancelled" {
		t.Fatalf("POST /v1/batches/%s/cancel status=%q, want cancelled", batch.id, status)
	}
	deleteResp, err := client.deleteFile(file)
	if err != nil {
		t.Fatalf("DELETE /v1/files/%s: %v", file.id, err)
	}
	requireStatus(t, deleteResp, http.StatusOK)
	deleteResp.Body.Close()
}

func (c *optInClient) assertMetricsContains(metric optInMetric) {
	c.t.Helper()
	resp := getIntegrationAuth(c.t, "/metrics", c.apiKey)
	defer resp.Body.Close()
	requireStatus(c.t, resp, http.StatusOK)
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("read /metrics: %v", err)
	}
	if !strings.Contains(string(payload), metric.name) {
		c.t.Fatalf("/metrics missing %s", metric.name)
	}
}

func (c *optInClient) postEmbedding(input optInInput) (*http.Response, error) {
	payload, err := json.Marshal(map[string]any{"input": input.text})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, baseURL()+"/v1/embeddings", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	client := &http.Client{Timeout: 120 * time.Second}
	return client.Do(req)
}

func (c *optInClient) runConcurrentEmbeddings() {
	c.t.Helper()
	const concurrency = 4
	input := optInInput{text: uniqueInput("optin-coalesce")}
	type result struct {
		resp *http.Response
		err  error
	}
	results := make(chan result, concurrency)
	for range concurrency {
		go func() {
			resp, err := c.postEmbedding(input)
			results <- result{resp: resp, err: err}
		}()
	}
	for range concurrency {
		res := <-results
		if res.err != nil {
			c.t.Fatalf("concurrent embedding %s: %v", input.text, res.err)
		}
		requireStatus(c.t, res.resp, http.StatusOK)
		body := decodeJSON(c.t, res.resp)
		res.resp.Body.Close()
		c.assertEmbeddingData(body)
	}
}

func TestOptInCoalescingSmoke(t *testing.T) {
	client := newOptInClient(t)
	if !client.featureEnabled(coalescingFeature) {
		t.Skip("coalescing_enabled=false in GET /help; enable FD_COALESCE_ENABLED to run this smoke test")
	}
	client.authorize()
	client.assertMetricsContains(optInMetric{name: "fd_coalesce_batches_total"})
	client.runConcurrentEmbeddings()
}

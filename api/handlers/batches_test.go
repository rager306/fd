package handlers

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fd-api/batch"
	"fd-api/cache"
	"fd-api/embed"

	"github.com/gin-gonic/gin"
)

type httpBatchMockEmbedder struct{}

func (httpBatchMockEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = httpBatchDetVec(text)
	}
	return out, nil
}

func httpBatchDetVec(text string) []float32 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(text))
	seed := h.Sum64()
	vec := make([]float32, batch.CanonicalDim)
	var sumSq float64
	for i := range vec {
		seed = seed*6364136223846793005 + 1442695040888963407
		val := float32(int32(seed>>33)%2000-1000) / 1000.0 //nolint:gosec // G115: bounded deterministic test vector
		vec[i] = val
		sumSq += float64(val) * float64(val)
	}
	norm := float32(math.Sqrt(sumSq))
	for i := range vec {
		vec[i] /= norm
	}
	return vec
}

func newTestBatchRouter(t *testing.T, localWorker bool, maxFileBytes int64) *gin.Engine {
	t.Helper()
	r, _ := newTestBatchRouterWithConfig(t, batch.Config{
		ModelID:            "deepvk/USER-bge-m3",
		MaxFileBytes:       maxFileBytes,
		LocalWorkerEnabled: localWorker,
		LocalAutoMaxTexts:  100,
		Retention:          time.Hour,
	})
	return r
}

func newTestBatchRouterWithConfig(t *testing.T, cfg batch.Config) (*gin.Engine, *batch.Manager) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store, err := batch.NewStore(t.TempDir(), time.Hour)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	localCache := cache.NewLocalCacheWithBudget(1000, 16<<20, time.Minute)
	t.Cleanup(func() { _ = localCache.Close() })
	tiered := cache.NewTieredCache(localCache, nil, time.Minute)
	mgr := batch.NewManager(
		cfg,
		store,
		httpBatchMockEmbedder{},
		tiered,
		func() int64 { return 0 },
		func() int { return 4 },
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		batch.MetricsHooks{},
	)
	if cfg.LocalWorkerEnabled {
		mgr.Start()
		t.Cleanup(func() { _ = mgr.Close() })
	}
	h := NewBatchFilesHandler(mgr, time.Minute, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := gin.New()
	r.POST("/v1/files", h.UploadFile)
	r.GET("/v1/files", h.ListFiles)
	r.GET("/v1/files/:id", h.GetFile)
	r.GET("/v1/files/:id/content", h.DownloadFileContent)
	r.DELETE("/v1/files/:id", h.DeleteFile)
	r.POST("/v1/batches", h.CreateBatch)
	r.GET("/v1/batches", h.ListBatches)
	r.GET("/v1/batches/:id", h.GetBatch)
	r.POST("/v1/batches/:id/cancel", h.CancelBatch)
	r.GET("/v1/batches/:id/misses", h.ExportMisses)
	r.POST("/v1/batches/:id/ingest", h.IngestVectors)
	return r, mgr
}

func waitForBatchHTTPComplete(t *testing.T, r *gin.Engine, batchID string) batch.Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var job batch.Job
	for time.Now().Before(deadline) {
		gw := httptest.NewRecorder()
		r.ServeHTTP(gw, httptest.NewRequest(http.MethodGet, "/v1/batches/"+batchID, http.NoBody))
		_ = json.Unmarshal(gw.Body.Bytes(), &job)
		if job.Status == batch.StatusCompleted {
			return job
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("batch %s did not complete: %+v", batchID, job)
	return job
}

func uploadMultipartJSONL(t *testing.T, r *gin.Engine, filename, purpose, content string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if purpose != "" {
		_ = mw.WriteField("purpose", purpose)
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = fw.Write([]byte(content))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/files", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestBatchHTTPMultipartUploadLocalCompleteAndDownload(t *testing.T) {
	r := newTestBatchRouter(t, true, 1<<20)
	jsonl := `{"custom_id":"r1","method":"POST","url":"/v1/embeddings","body":{"input":"Статья 1"}}` + "\n" +
		`{"custom_id":"r2","method":"POST","url":"/v1/embeddings","body":{"input":["Статья 2","Статья 1"],"dimensions":512,"encoding_format":"base64"}}` + "\n"

	upW := uploadMultipartJSONL(t, r, "legal.jsonl", "batch", jsonl)
	if upW.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body = %s", upW.Code, upW.Body.String())
	}
	var fileObj batch.FileObject
	if err := json.Unmarshal(upW.Body.Bytes(), &fileObj); err != nil {
		t.Fatalf("unmarshal file: %v", err)
	}
	if fileObj.Filename != "legal.jsonl" || fileObj.Purpose != batch.FilePurposeBatch {
		t.Fatalf("unexpected fileObj: %+v", fileObj)
	}

	createBody := `{"input_file_id":"` + fileObj.ID + `","endpoint":"/v1/embeddings","completion_window":"24h"}`
	crW := httptest.NewRecorder()
	r.ServeHTTP(crW, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(createBody)))
	if crW.Code != http.StatusOK {
		t.Fatalf("create batch status = %d, body = %s", crW.Code, crW.Body.String())
	}
	var job batch.Job
	if err := json.Unmarshal(crW.Body.Bytes(), &job); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}

	job = waitForBatchHTTPComplete(t, r, job.ID)
	if job.OutputFileID == "" {
		t.Fatalf("missing output_file_id: %+v", job)
	}
	assertBatchDownloadListAndDelete(t, r, fileObj.ID, job)
}

func assertBatchDownloadListAndDelete(t *testing.T, r *gin.Engine, inputFileID string, job batch.Job) {
	t.Helper()
	dlW := httptest.NewRecorder()
	r.ServeHTTP(dlW, httptest.NewRequest(http.MethodGet, "/v1/files/"+job.OutputFileID+"/content", http.NoBody))
	if dlW.Code != http.StatusOK || len(strings.Split(strings.TrimSpace(dlW.Body.String()), "\n")) != 2 {
		t.Fatalf("download = %d, body = %s", dlW.Code, dlW.Body.String())
	}
	lfW := httptest.NewRecorder()
	r.ServeHTTP(lfW, httptest.NewRequest(http.MethodGet, "/v1/files?purpose=batch_output", http.NoBody))
	if lfW.Code != http.StatusOK || !strings.Contains(lfW.Body.String(), job.OutputFileID) {
		t.Fatalf("list files = %d %s", lfW.Code, lfW.Body.String())
	}
	lbW := httptest.NewRecorder()
	r.ServeHTTP(lbW, httptest.NewRequest(http.MethodGet, "/v1/batches?limit=1", http.NoBody))
	if lbW.Code != http.StatusOK || !strings.Contains(lbW.Body.String(), job.ID) {
		t.Fatalf("list batches = %d %s", lbW.Code, lbW.Body.String())
	}
	delW := httptest.NewRecorder()
	r.ServeHTTP(delW, httptest.NewRequest(http.MethodDelete, "/v1/files/"+inputFileID, http.NoBody))
	if delW.Code != http.StatusOK || !strings.Contains(delW.Body.String(), `"deleted":true`) {
		t.Fatalf("delete file = %d %s", delW.Code, delW.Body.String())
	}
}

func TestBatchHTTPExternalMissesParityGateAndGzipIngest(t *testing.T) {
	r := newTestBatchRouter(t, false, 1<<20)
	jsonl := `{"custom_id":"ext1","method":"POST","url":"/v1/embeddings","body":{"input":"ГК РФ статья 309"}}` + "\n"

	// Upload via raw gzipped stream.
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write([]byte(jsonl))
	_ = gzw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/v1/files?filename=raw.jsonl&purpose=batch", &gzBuf)
	upReq.Header.Set("Content-Encoding", "gzip")
	upW := httptest.NewRecorder()
	r.ServeHTTP(upW, upReq)
	if upW.Code != http.StatusOK {
		t.Fatalf("raw gzip upload status = %d, body = %s", upW.Code, upW.Body.String())
	}
	var fileObj batch.FileObject
	_ = json.Unmarshal(upW.Body.Bytes(), &fileObj)

	createBody := `{"input_file_id":"` + fileObj.ID + `","endpoint":"/v1/embeddings","fd_options":{"execution_mode":"external"}}`
	crW := httptest.NewRecorder()
	r.ServeHTTP(crW, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(createBody)))
	if crW.Code != http.StatusOK {
		t.Fatalf("create external batch status = %d, body = %s", crW.Code, crW.Body.String())
	}
	var job batch.Job
	_ = json.Unmarshal(crW.Body.Bytes(), &job)

	// Deleting file while batch is active must fail with 409 conflict.
	conflictW := httptest.NewRecorder()
	r.ServeHTTP(conflictW, httptest.NewRequest(http.MethodDelete, "/v1/files/"+fileObj.ID, http.NoBody))
	if conflictW.Code != http.StatusConflict || !strings.Contains(conflictW.Body.String(), CodeConflict) {
		t.Fatalf("active file delete = %d %s, want 409 conflict", conflictW.Code, conflictW.Body.String())
	}

	// Export misses.
	missW := httptest.NewRecorder()
	r.ServeHTTP(missW, httptest.NewRequest(http.MethodGet, "/v1/batches/"+job.ID+"/misses", http.NoBody))
	if missW.Code != http.StatusOK {
		t.Fatalf("export misses status = %d, body = %s", missW.Code, missW.Body.String())
	}

	// Build drifted ingest payload -> must fail with 422 parity_mismatch.
	var badBuf, goodBuf bytes.Buffer
	scanner := bufio.NewScanner(bytes.NewReader(missW.Body.Bytes()))
	for scanner.Scan() {
		var line batch.MissLine
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("unmarshal miss: %v", err)
		}
		goodVec := httpBatchDetVec(line.Text)
		goodLine, _ := json.Marshal(batch.IngestLine{
			Type:      line.Type,
			Digest:    line.Digest,
			Embedding: embed.EncodeEmbedding(goodVec, embed.EncodingFormatBase64),
		})
		goodBuf.Write(goodLine)
		goodBuf.WriteByte('\n')

		badVec := make([]float32, len(goodVec))
		for i, v := range goodVec {
			badVec[i] = -v
		}
		badLine, _ := json.Marshal(batch.IngestLine{
			Type:      line.Type,
			Digest:    line.Digest,
			Embedding: embed.EncodeEmbedding(badVec, embed.EncodingFormatBase64),
		})
		badBuf.Write(badLine)
		badBuf.WriteByte('\n')
	}

	badW := httptest.NewRecorder()
	r.ServeHTTP(badW, httptest.NewRequest(http.MethodPost, "/v1/batches/"+job.ID+"/ingest", &badBuf))
	if badW.Code != http.StatusUnprocessableEntity || !strings.Contains(badW.Body.String(), CodeParityMismatch) {
		t.Fatalf("drifted ingest = %d %s, want 422 parity_mismatch", badW.Code, badW.Body.String())
	}

	// Valid gzipped ingest -> 200 OK & completed.
	var gzIngest bytes.Buffer
	gzw2 := gzip.NewWriter(&gzIngest)
	_, _ = gzw2.Write(goodBuf.Bytes())
	_ = gzw2.Close()
	goodReq := httptest.NewRequest(http.MethodPost, "/v1/batches/"+job.ID+"/ingest", &gzIngest)
	goodReq.Header.Set("Content-Encoding", "gzip")
	goodW := httptest.NewRecorder()
	r.ServeHTTP(goodW, goodReq)
	if goodW.Code != http.StatusOK {
		t.Fatalf("valid ingest = %d %s, want 200", goodW.Code, goodW.Body.String())
	}
	var summary batch.IngestSummary
	_ = json.Unmarshal(goodW.Body.Bytes(), &summary)
	if summary.Status != batch.StatusCompleted || !summary.Parity.Passed || summary.OutputFileID == "" {
		t.Fatalf("unexpected ingest summary: %+v", summary)
	}
}

func TestBatchHTTPErrorEnvelopesAndCancel(t *testing.T) {
	r := newTestBatchRouter(t, false, 64)

	// File too large -> 413 payload_too_large.
	bigW := uploadMultipartJSONL(t, r, "big.jsonl", "batch", strings.Repeat("a", 128))
	if bigW.Code != http.StatusRequestEntityTooLarge || !strings.Contains(bigW.Body.String(), CodePayloadTooLarge) {
		t.Fatalf("oversize upload = %d %s, want 413", bigW.Code, bigW.Body.String())
	}

	// Invalid multipart purpose -> 400.
	badPurposeW := uploadMultipartJSONL(t, r, "ok.jsonl", "assistants", `{"a":1}`+"\n")
	if badPurposeW.Code != http.StatusBadRequest {
		t.Fatalf("bad purpose = %d %s, want 400", badPurposeW.Code, badPurposeW.Body.String())
	}

	// Unknown IDs -> 404 not_found.
	for _, target := range []string{"/v1/files/nonexistent", "/v1/batches/nonexistent", "/v1/batches/nonexistent/misses"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, http.NoBody))
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), CodeNotFound) {
			t.Fatalf("GET %s = %d %s, want 404", target, w.Code, w.Body.String())
		}
	}

	// Malformed JSON on POST /v1/batches -> 400 invalid_json.
	badJSON := httptest.NewRecorder()
	r.ServeHTTP(badJSON, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(`{"input_file_id":123}`)))
	if badJSON.Code != http.StatusBadRequest || !strings.Contains(badJSON.Body.String(), CodeInvalidJSON) {
		t.Fatalf("type error = %d %s, want 400 invalid_json", badJSON.Code, badJSON.Body.String())
	}

	// Cancel external batch -> 200 cancelled, then second cancel -> 409 conflict.
	r2 := newTestBatchRouter(t, false, 1<<20)
	upW := uploadMultipartJSONL(t, r2, "c.jsonl", "batch", `{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":"cancel me"}}`+"\n")
	var f batch.FileObject
	_ = json.Unmarshal(upW.Body.Bytes(), &f)
	crW := httptest.NewRecorder()
	r2.ServeHTTP(crW, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(`{"input_file_id":"`+f.ID+`","endpoint":"/v1/embeddings","fd_options":{"execution_mode":"external"}}`)))
	var job batch.Job
	_ = json.Unmarshal(crW.Body.Bytes(), &job)

	cancelW := httptest.NewRecorder()
	r2.ServeHTTP(cancelW, httptest.NewRequest(http.MethodPost, "/v1/batches/"+job.ID+"/cancel", http.NoBody))
	if cancelW.Code != http.StatusOK || !strings.Contains(cancelW.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("cancel = %d %s, want 200 cancelled", cancelW.Code, cancelW.Body.String())
	}
	cancelAgain := httptest.NewRecorder()
	r2.ServeHTTP(cancelAgain, httptest.NewRequest(http.MethodPost, "/v1/batches/"+job.ID+"/cancel", http.NoBody))
	if cancelAgain.Code != http.StatusConflict {
		t.Fatalf("second cancel = %d %s, want 409", cancelAgain.Code, cancelAgain.Body.String())
	}
}

func TestBatchHTTPMultipartPurposeAfterFileOversizeIngestAndCacheControl(t *testing.T) {
	r := newTestBatchRouter(t, false, 1024)

	// Multipart with 'file' before invalid 'purpose' must return 400 and delete the uploaded file.
	var badBody bytes.Buffer
	mw := multipart.NewWriter(&badBody)
	fw, _ := mw.CreateFormFile("file", "order.jsonl")
	_, _ = fw.Write([]byte(`{"custom_id":"o1","method":"POST","url":"/v1/embeddings","body":{"input":"hi"}}` + "\n"))
	_ = mw.WriteField("purpose", "assistants")
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/files", &badBody)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("purpose-after-file invalid status = %d, want 400", w.Code)
	}
	lfW := httptest.NewRecorder()
	r.ServeHTTP(lfW, httptest.NewRequest(http.MethodGet, "/v1/files", http.NoBody))
	if lfW.Header().Get("Cache-Control") != cacheControlPrivateNoStore {
		t.Fatalf("GET /v1/files Cache-Control = %q, want %q", lfW.Header().Get("Cache-Control"), cacheControlPrivateNoStore)
	}
	if strings.Contains(lfW.Body.String(), "order.jsonl") {
		t.Fatalf("rejected upload was not cleaned up: %s", lfW.Body.String())
	}

	// Oversized /ingest must return 413 payload_too_large instead of silently truncating.
	upW := uploadMultipartJSONL(t, r, "ok.jsonl", "batch", `{"custom_id":"i1","method":"POST","url":"/v1/embeddings","body":{"input":"oversize ingest"}}`+"\n")
	var f batch.FileObject
	_ = json.Unmarshal(upW.Body.Bytes(), &f)
	crW := httptest.NewRecorder()
	r.ServeHTTP(crW, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(`{"input_file_id":"`+f.ID+`","endpoint":"/v1/embeddings","fd_options":{"execution_mode":"external"}}`)))
	var job batch.Job
	_ = json.Unmarshal(crW.Body.Bytes(), &job)

	oversizedIngest := httptest.NewRecorder()
	r.ServeHTTP(oversizedIngest, httptest.NewRequest(http.MethodPost, "/v1/batches/"+job.ID+"/ingest", strings.NewReader(strings.Repeat("x", 80<<10))))
	if oversizedIngest.Code != http.StatusRequestEntityTooLarge || !strings.Contains(oversizedIngest.Body.String(), CodePayloadTooLarge) {
		t.Fatalf("oversize ingest = %d %s, want 413 payload_too_large", oversizedIngest.Code, oversizedIngest.Body.String())
	}
}

func TestBatchHandlerWriteBatchErrorCorruptDeflate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	writeBatchError(c, "body", flate.CorruptInputError(1))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), CodeInvalidJSON) {
		t.Fatalf("corrupt deflate error = %d %s, want 400 invalid_json", w.Code, w.Body.String())
	}
}

func TestBatchHTTPIngestRespectsConfiguredMaxIngestBytes(t *testing.T) {
	cfg := batch.Config{
		ModelID:            "m",
		MaxFileBytes:       1 << 20,
		MaxIngestBytes:     128,
		LocalWorkerEnabled: false,
	}
	r, mgr := newTestBatchRouterWithConfig(t, cfg)
	if mgr.Config().MaxIngestBytes != 128 {
		t.Fatalf("MaxIngestBytes = %d, want 128", mgr.Config().MaxIngestBytes)
	}
	line := `{"custom_id":"b1","method":"POST","url":"/v1/embeddings","body":{"input":"hi"}}` + "\n"
	upW := uploadMultipartJSONL(t, r, "tiny.jsonl", "batch", line)
	if upW.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body = %s", upW.Code, upW.Body.String())
	}
	var fileObj batch.FileObject
	if err := json.Unmarshal(upW.Body.Bytes(), &fileObj); err != nil {
		t.Fatalf("unmarshal file: %v", err)
	}
	crW := httptest.NewRecorder()
	createBody := `{"input_file_id":"` + fileObj.ID + `","endpoint":"/v1/embeddings","fd_options":{"execution_mode":"external"}}`
	r.ServeHTTP(crW, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(createBody)))
	if crW.Code != http.StatusOK {
		t.Fatalf("create batch status = %d, body = %s", crW.Code, crW.Body.String())
	}
	var job batch.Job
	if err := json.Unmarshal(crW.Body.Bytes(), &job); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}
	oversized := httptest.NewRecorder()
	body := strings.NewReader(strings.Repeat("x", 200))
	r.ServeHTTP(oversized, httptest.NewRequest(http.MethodPost, "/v1/batches/"+job.ID+"/ingest", body))
	if oversized.Code != http.StatusRequestEntityTooLarge || !strings.Contains(oversized.Body.String(), CodePayloadTooLarge) {
		t.Fatalf("oversize ingest = %d %s, want 413 payload_too_large", oversized.Code, oversized.Body.String())
	}
}

func TestStrictLimitReaderMaxInt64RemainingDoesNotOverflow(t *testing.T) {
	lr := &strictLimitReader{r: strings.NewReader("abc"), remaining: math.MaxInt64}
	p := make([]byte, 4)
	n, err := lr.Read(p)
	if err != nil {
		t.Fatalf("Read error = %v, want nil", err)
	}
	if n != 3 {
		t.Fatalf("Read n = %d, want 3", n)
	}
	if string(p[:n]) != "abc" {
		t.Fatalf("Read bytes = %q, want %q", p[:n], "abc")
	}
	if lr.exceeded {
		t.Fatal("exceeded = true, want false")
	}
	if lr.remaining != math.MaxInt64-3 {
		t.Fatalf("remaining = %d, want %d", lr.remaining, math.MaxInt64-3)
	}
}

func TestBatchHTTPIngestCorruptDeflateReturnsInvalidJSON(t *testing.T) {
	r := newTestBatchRouter(t, false, 1<<20)
	input := `{"custom_id":"cg1","method":"POST","url":"/v1/embeddings","body":{"input":"corrupt-deflate"}}` + "\n"
	upW := uploadMultipartJSONL(t, r, "corrupt.jsonl", "batch", input)
	if upW.Code != http.StatusOK {
		t.Fatalf("upload status = %d %s", upW.Code, upW.Body.String())
	}
	var fileObj batch.FileObject
	if err := json.Unmarshal(upW.Body.Bytes(), &fileObj); err != nil {
		t.Fatalf("unmarshal file: %v", err)
	}
	createBody := `{"input_file_id":"` + fileObj.ID + `","endpoint":"/v1/embeddings","fd_options":{"execution_mode":"external"}}`
	crW := httptest.NewRecorder()
	r.ServeHTTP(crW, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(createBody)))
	if crW.Code != http.StatusOK {
		t.Fatalf("create batch status = %d %s", crW.Code, crW.Body.String())
	}
	var job batch.Job
	if err := json.Unmarshal(crW.Body.Bytes(), &job); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}

	corruptGzip := []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff}
	req := httptest.NewRequest(http.MethodPost, "/v1/batches/"+job.ID+"/ingest", bytes.NewReader(corruptGzip))
	req.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), CodeInvalidJSON) {
		t.Fatalf("corrupt gzip ingest = %d %s, want 400 invalid_json", w.Code, w.Body.String())
	}
}

func TestBatchHTTPStorageQuotaReturns413(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, err := batch.NewStoreWithQuota(t.TempDir(), time.Hour, 128)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	mgr := batch.NewManager(
		batch.Config{ModelID: "m", MaxFileBytes: 256, MaxStorageBytes: 128, LocalWorkerEnabled: false},
		store,
		httpBatchMockEmbedder{},
		nil,
		nil,
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		batch.MetricsHooks{},
	)
	h := NewBatchFilesHandler(mgr, time.Minute, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := gin.New()
	r.POST("/v1/files", h.UploadFile)
	r.DELETE("/v1/files/:id", h.DeleteFile)

	w1 := uploadMultipartJSONL(t, r, "a.jsonl", "batch", strings.Repeat("x", 80))
	if w1.Code != http.StatusOK {
		t.Fatalf("first upload = %d %s, want 200", w1.Code, w1.Body.String())
	}
	var f1 batch.FileObject
	_ = json.Unmarshal(w1.Body.Bytes(), &f1)

	w2 := uploadMultipartJSONL(t, r, "b.jsonl", "batch", strings.Repeat("y", 80))
	if w2.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w2.Body.String(), CodePayloadTooLarge) {
		t.Fatalf("quota overflow upload = %d %s, want 413 payload_too_large", w2.Code, w2.Body.String())
	}

	delW := httptest.NewRecorder()
	r.ServeHTTP(delW, httptest.NewRequest(http.MethodDelete, "/v1/files/"+f1.ID, http.NoBody))
	if delW.Code != http.StatusOK {
		t.Fatalf("delete f1 = %d %s, want 200", delW.Code, delW.Body.String())
	}

	w3 := uploadMultipartJSONL(t, r, "c.jsonl", "batch", strings.Repeat("z", 80))
	if w3.Code != http.StatusOK {
		t.Fatalf("upload after delete = %d %s, want 200", w3.Code, w3.Body.String())
	}
}

func postRawFile(r *gin.Engine, body []byte, contentEncoding string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/files?filename=raw.jsonl&purpose=batch", bytes.NewReader(body))
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func gzipCompressBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	if _, err := gzw.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func makeGzipWithExtraField(extraLen uint16) []byte {
	// RFC 1952 header with FLG_EXTRA (0x04) and XLEN bytes of extra header data.
	header := []byte{0x1f, 0x8b, 0x08, 0x04, 0, 0, 0, 0, 0, 0xff, byte(extraLen & 0xff), byte(extraLen >> 8)}
	payload := make([]byte, len(header)+int(extraLen))
	copy(payload, header)
	return payload
}

func TestBatchHTTPRawUploadSizeAndGzipLimits(t *testing.T) {
	const maxBytes = int64(1024)
	r := newTestBatchRouter(t, false, maxBytes)

	// Exact MaxFileBytes non-gzip raw file is accepted.
	exactW := postRawFile(r, bytes.Repeat([]byte("a"), int(maxBytes)), "")
	if exactW.Code != http.StatusOK {
		t.Fatalf("exact raw upload = %d %s, want 200", exactW.Code, exactW.Body.String())
	}

	// Non-gzip raw file over MaxFileBytes returns 413.
	overW := postRawFile(r, bytes.Repeat([]byte("a"), int(maxBytes)+1), "")
	if overW.Code != http.StatusRequestEntityTooLarge || !strings.Contains(overW.Body.String(), CodePayloadTooLarge) {
		t.Fatalf("oversize raw upload = %d %s, want 413 payload_too_large", overW.Code, overW.Body.String())
	}

	// Small valid gzip is accepted.
	smallGz := gzipCompressBytes(t, []byte(`{"custom_id":"s1","method":"POST","url":"/v1/embeddings","body":{"input":"ok"}}`+"\n"))
	smallW := postRawFile(r, smallGz, "gzip")
	if smallW.Code != http.StatusOK {
		t.Fatalf("small gzip upload = %d %s, want 200", smallW.Code, smallW.Body.String())
	}

	// Corrupt gzip still returns 400 invalid_json.
	corruptW := postRawFile(r, []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00}, "gzip")
	if corruptW.Code != http.StatusBadRequest || !strings.Contains(corruptW.Body.String(), CodeInvalidJSON) {
		t.Fatalf("corrupt gzip upload = %d %s, want 400 invalid_json", corruptW.Code, corruptW.Body.String())
	}
}

func TestBatchHTTPRawGzipIncompressibleAndPreGzipCap(t *testing.T) {
	const maxBytes = int64(1024)
	r := newTestBatchRouter(t, false, maxBytes)

	// Incompressible payload of exact MaxFileBytes expands beyond MaxFileBytes once gzip-framed.
	raw := make([]byte, maxBytes)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	incompGz := gzipCompressBytes(t, raw)
	if int64(len(incompGz)) <= maxBytes {
		t.Fatalf("expected compressed incompressible payload > %d bytes, got %d", maxBytes, len(incompGz))
	}
	incompW := postRawFile(r, incompGz, "gzip")
	if incompW.Code != http.StatusOK {
		t.Fatalf("incompressible gzip upload = %d %s, want 200", incompW.Code, incompW.Body.String())
	}

	// Multi-member gzip stream that decompresses to 1 byte (<= MaxFileBytes)
	// but exceeds the pre-gzip cap must return 413 payload_too_large.
	oneByteGz := gzipCompressBytes(t, []byte("x"))
	emptyGz := gzipCompressBytes(t, nil)
	rawCap := maxBytes + multipartOverheadBytes
	repeats := int(rawCap)/len(emptyGz) + 2
	padded := make([]byte, 0, len(oneByteGz)+repeats*len(emptyGz))
	padded = append(padded, oneByteGz...)
	for range repeats {
		padded = append(padded, emptyGz...)
	}
	capW := postRawFile(r, padded, "gzip")
	if capW.Code != http.StatusRequestEntityTooLarge || !strings.Contains(capW.Body.String(), CodePayloadTooLarge) {
		t.Fatalf("pre-gzip cap exceeded = %d %s, want 413 payload_too_large", capW.Code, capW.Body.String())
	}
}

func TestBatchHTTPIngestGzipHeaderExceedsCapReturns413(t *testing.T) {
	const maxBytes = int64(1024)
	r := newTestBatchRouter(t, false, maxBytes)

	upW := uploadMultipartJSONL(t, r, "ok.jsonl", "batch", `{"custom_id":"g1","method":"POST","url":"/v1/embeddings","body":{"input":"cap"}}`+"\n")
	if upW.Code != http.StatusOK {
		t.Fatalf("upload status = %d %s", upW.Code, upW.Body.String())
	}
	var f batch.FileObject
	if err := json.Unmarshal(upW.Body.Bytes(), &f); err != nil {
		t.Fatalf("unmarshal file: %v", err)
	}
	crW := httptest.NewRecorder()
	r.ServeHTTP(crW, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(`{"input_file_id":"`+f.ID+`","endpoint":"/v1/embeddings","fd_options":{"execution_mode":"external"}}`)))
	if crW.Code != http.StatusOK {
		t.Fatalf("create batch status = %d %s", crW.Code, crW.Body.String())
	}
	var job batch.Job
	if err := json.Unmarshal(crW.Body.Bytes(), &job); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}

	// 12-byte header + 65535-byte FEXTRA exceeds the 64 KiB (65536-byte) ingest cap.
	oversizedHeader := makeGzipWithExtraField(65535)
	req := httptest.NewRequest(http.MethodPost, "/v1/batches/"+job.ID+"/ingest", bytes.NewReader(oversizedHeader))
	req.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), CodePayloadTooLarge) {
		t.Fatalf("oversized gzip ingest header = %d %s, want 413 payload_too_large", w.Code, w.Body.String())
	}
}

func TestWriteGunzipErrorClassification(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w413 := httptest.NewRecorder()
	c413, _ := gin.CreateTestContext(w413)
	writeGunzipError(c413, "file", &http.MaxBytesError{Limit: 123})
	if w413.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w413.Body.String(), CodePayloadTooLarge) {
		t.Fatalf("MaxBytesError = %d %s, want 413 payload_too_large", w413.Code, w413.Body.String())
	}

	w400 := httptest.NewRecorder()
	c400, _ := gin.CreateTestContext(w400)
	writeGunzipError(c400, "file", gzip.ErrHeader)
	if w400.Code != http.StatusBadRequest || !strings.Contains(w400.Body.String(), CodeInvalidJSON) {
		t.Fatalf("ErrHeader = %d %s, want 400 invalid_json", w400.Code, w400.Body.String())
	}
}

func assertListBatchesValid(t *testing.T, r *gin.Engine, target string, wantLimit, wantCount int, wantHasMore bool) {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s, want 200", target, w.Code, w.Body.String())
	}
	var resp struct {
		Object  string      `json:"object"`
		Data    []batch.Job `json:"data"`
		Limit   int         `json:"limit"`
		HasMore bool        `json:"has_more"`
		FirstID string      `json:"first_id"`
		LastID  string      `json:"last_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("GET %s invalid JSON: %v", target, err)
	}
	if resp.Limit != wantLimit || len(resp.Data) != wantCount || resp.HasMore != wantHasMore {
		t.Fatalf("GET %s got limit=%d len=%d has_more=%v, want limit=%d len=%d has_more=%v",
			target, resp.Limit, len(resp.Data), resp.HasMore, wantLimit, wantCount, wantHasMore)
	}
	if wantCount > 0 && (resp.FirstID != resp.Data[0].ID || resp.LastID != resp.Data[len(resp.Data)-1].ID) {
		t.Fatalf("GET %s bad cursors first=%q last=%q", target, resp.FirstID, resp.LastID)
	}
}

type listFilesPageWant struct {
	Target  string
	Limit   int
	Count   int
	HasMore bool
}

type listFilesPage struct {
	Object  string             `json:"object"`
	Data    []batch.FileObject `json:"data"`
	Limit   int                `json:"limit"`
	HasMore bool               `json:"has_more"`
	FirstID string             `json:"first_id"`
	LastID  string             `json:"last_id"`
}

func getListFilesPage(t *testing.T, r *gin.Engine, target string) listFilesPage {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, http.NoBody))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s, want 200", target, w.Code, w.Body.String())
	}
	var resp listFilesPage
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("GET %s invalid JSON: %v", target, err)
	}
	return resp
}

func assertListFilesValid(t *testing.T, r *gin.Engine, want listFilesPageWant) []batch.FileObject {
	t.Helper()
	resp := getListFilesPage(t, r, want.Target)
	assertListFilesEnvelope(t, want, resp)
	assertListFilesCursors(t, want, resp)
	return resp.Data
}

func assertListFilesEnvelope(t *testing.T, want listFilesPageWant, resp listFilesPage) {
	t.Helper()
	if resp.Object != batch.ObjectList {
		t.Fatalf("GET %s object=%q, want %q", want.Target, resp.Object, batch.ObjectList)
	}
	if resp.Limit != want.Limit {
		t.Fatalf("GET %s limit=%d, want %d", want.Target, resp.Limit, want.Limit)
	}
	if len(resp.Data) != want.Count {
		t.Fatalf("GET %s len=%d, want %d", want.Target, len(resp.Data), want.Count)
	}
	if resp.HasMore != want.HasMore {
		t.Fatalf("GET %s has_more=%v, want %v", want.Target, resp.HasMore, want.HasMore)
	}
}

func assertListFilesCursors(t *testing.T, want listFilesPageWant, resp listFilesPage) {
	t.Helper()
	if want.Count > 0 {
		assertPresentListFileCursors(t, want.Target, resp)
		return
	}
	assertAbsentListFileCursors(t, want.Target, resp)
}

func assertPresentListFileCursors(t *testing.T, target string, resp listFilesPage) {
	t.Helper()
	if resp.FirstID != resp.Data[0].ID || resp.LastID != resp.Data[len(resp.Data)-1].ID {
		t.Fatalf("GET %s bad cursors first=%q last=%q", target, resp.FirstID, resp.LastID)
	}
}

func assertAbsentListFileCursors(t *testing.T, target string, resp listFilesPage) {
	t.Helper()
	if resp.FirstID != "" || resp.LastID != "" {
		t.Fatalf("GET %s expected empty cursors, got first=%q last=%q", target, resp.FirstID, resp.LastID)
	}
}

func TestBatchHTTPListFilesLimitValidation(t *testing.T) {
	r := newTestBatchRouter(t, false, 1<<20)

	targets := make([]string, 0, 14)
	targets = append(targets, "/v1/files?limit=0", "/v1/files?purpose=batch&limit=0")
	for _, bad := range []string{"", "0", "-1", "abc", "101", "1.5"} {
		targets = append(targets, "/v1/files?limit="+bad, "/v1/files?purpose=batch&limit="+bad)
	}
	for _, target := range targets {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, http.NoBody))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d %s, want 400", target, w.Code, w.Body.String())
		}
		var env struct {
			Error struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("GET %s invalid error JSON: %v", target, err)
		}
		if env.Error.Code != CodeInvalidJSON || env.Error.Param != "limit" {
			t.Fatalf("GET %s error=%+v, want code=%s param=limit", target, env.Error, CodeInvalidJSON)
		}
	}
}

type listFilesFixture struct {
	router   *gin.Engine
	batchJob batch.Job
}

type listFilesPurposeCounts struct {
	Batch  int
	Output int
}

func newListFilesFixture(t *testing.T) listFilesFixture {
	t.Helper()
	const batchInputs = 21
	router := newTestBatchRouter(t, true, 1<<20)
	inputs := make([]batch.FileObject, 0, batchInputs)
	for i := range batchInputs {
		name := fmt.Sprintf("in-%02d.jsonl", i)
		upW := uploadMultipartJSONL(t, router, name, "batch", `{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":"`+name+`"}}`+"\n")
		inputs = append(inputs, decodeUploadedFile(t, upW, name))
	}
	return listFilesFixture{router: router, batchJob: createCompletedBatch(t, router, inputs[0].ID)}
}

func decodeUploadedFile(t *testing.T, w *httptest.ResponseRecorder, name string) batch.FileObject {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("upload %s = %d %s", name, w.Code, w.Body.String())
	}
	var f batch.FileObject
	if err := json.Unmarshal(w.Body.Bytes(), &f); err != nil {
		t.Fatalf("unmarshal file %s: %v", name, err)
	}
	return f
}

func createCompletedBatch(t *testing.T, r *gin.Engine, inputFileID string) batch.Job {
	t.Helper()
	crW := httptest.NewRecorder()
	body := `{"input_file_id":"` + inputFileID + `","endpoint":"/v1/embeddings"}`
	r.ServeHTTP(crW, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(body)))
	if crW.Code != http.StatusOK {
		t.Fatalf("create batch = %d %s", crW.Code, crW.Body.String())
	}
	var job batch.Job
	if err := json.Unmarshal(crW.Body.Bytes(), &job); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}
	job = waitForBatchHTTPComplete(t, r, job.ID)
	if job.OutputFileID == "" {
		t.Fatalf("missing output_file_id: %+v", job)
	}
	return job
}

func assertFullListPurposes(t *testing.T, files []batch.FileObject, want listFilesPurposeCounts) {
	t.Helper()
	counts := make(map[string]int, 2)
	for _, f := range files {
		counts[f.Purpose]++
	}
	if len(counts) != 2 {
		t.Fatalf("full list purposes=%v, want only batch and batch_output", counts)
	}
	if got := counts[batch.FilePurposeBatch]; got != want.Batch {
		t.Fatalf("full list batch purpose count=%d, want %d", got, want.Batch)
	}
	if got := counts[batch.FilePurposeBatchOutput]; got != want.Output {
		t.Fatalf("full list batch_output purpose count=%d, want %d", got, want.Output)
	}
}

func assertAllFilesPurpose(t *testing.T, files []batch.FileObject, purpose string) {
	t.Helper()
	for i, f := range files {
		if f.Purpose != purpose {
			t.Fatalf("file %d id=%q has purpose %q, want %q", i, f.ID, f.Purpose, purpose)
		}
	}
}

func assertFilePrefix(t *testing.T, got, want []batch.FileObject) {
	t.Helper()
	for i, f := range got {
		if f.ID != want[i].ID || f.Purpose != want[i].Purpose {
			t.Fatalf("page index %d got id=%q purpose=%q, want id=%q purpose=%q",
				i, f.ID, f.Purpose, want[i].ID, want[i].Purpose)
		}
	}
}

func TestBatchHTTPListFilesFullAndNewestFirst(t *testing.T) {
	const batchInputs = 21
	fx := newListFilesFixture(t)
	full := assertListFilesValid(t, fx.router, listFilesPageWant{
		Target: "/v1/files?limit=100",
		Limit:  maxListLimit,
		Count:  batchInputs + 1,
	})
	assertFullListPurposes(t, full, listFilesPurposeCounts{Batch: batchInputs, Output: 1})

	defaultPage := assertListFilesValid(t, fx.router, listFilesPageWant{
		Target:  "/v1/files",
		Limit:   defaultListLimit,
		Count:   defaultListLimit,
		HasMore: true,
	})
	assertFilePrefix(t, defaultPage, full)

	one := assertListFilesValid(t, fx.router, listFilesPageWant{
		Target:  "/v1/files?limit=1",
		Limit:   1,
		Count:   1,
		HasMore: true,
	})
	assertFilePrefix(t, one, full)
}

func TestBatchHTTPListFilesPurposeFilterPagination(t *testing.T) {
	const batchInputs = 21
	fx := newListFilesFixture(t)
	allBatch := assertListFilesValid(t, fx.router, listFilesPageWant{
		Target: "/v1/files?purpose=batch&limit=100",
		Limit:  maxListLimit,
		Count:  batchInputs,
	})
	assertAllFilesPurpose(t, allBatch, batch.FilePurposeBatch)

	batchPage := assertListFilesValid(t, fx.router, listFilesPageWant{
		Target:  "/v1/files?purpose=batch&limit=2",
		Limit:   2,
		Count:   2,
		HasMore: true,
	})
	assertAllFilesPurpose(t, batchPage, batch.FilePurposeBatch)
	assertFilePrefix(t, batchPage, allBatch)

	outputPage := assertListFilesValid(t, fx.router, listFilesPageWant{
		Target: "/v1/files?purpose=batch_output&limit=1",
		Limit:  1,
		Count:  1,
	})
	if outputPage[0].ID != fx.batchJob.OutputFileID {
		t.Fatalf("purpose=batch_output id=%q, want %q", outputPage[0].ID, fx.batchJob.OutputFileID)
	}

	assertListFilesValid(t, fx.router, listFilesPageWant{
		Target: "/v1/files?purpose=batch_error&limit=5",
		Limit:  5,
		Count:  0,
	})
}

func TestBatchHTTPListBatchesLimitValidation(t *testing.T) {
	r := newTestBatchRouter(t, false, 1<<20)
	for _, name := range []string{"b1.jsonl", "b2.jsonl"} {
		upW := uploadMultipartJSONL(t, r, name, "batch", `{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":"`+name+`"}}`+"\n")
		var f batch.FileObject
		if err := json.Unmarshal(upW.Body.Bytes(), &f); err != nil {
			t.Fatalf("unmarshal file: %v", err)
		}
		crW := httptest.NewRecorder()
		r.ServeHTTP(crW, httptest.NewRequest(http.MethodPost, "/v1/batches", strings.NewReader(`{"input_file_id":"`+f.ID+`","endpoint":"/v1/embeddings","fd_options":{"execution_mode":"external"}}`)))
		if crW.Code != http.StatusOK {
			t.Fatalf("create batch %s = %d %s", name, crW.Code, crW.Body.String())
		}
	}

	assertListBatchesValid(t, r, "/v1/batches", defaultListLimit, 2, false)
	assertListBatchesValid(t, r, "/v1/batches?limit=1", 1, 1, true)
	assertListBatchesValid(t, r, "/v1/batches?limit=100", maxListLimit, 2, false)

	for _, bad := range []string{"", "0", "-1", "abc", "101", "1.5"} {
		target := "/v1/batches?limit=" + bad
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, http.NoBody))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d %s, want 400", target, w.Code, w.Body.String())
		}
		var env struct {
			Error struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("GET %s invalid error JSON: %v", target, err)
		}
		if env.Error.Code != CodeInvalidJSON || env.Error.Param != "limit" {
			t.Fatalf("GET %s error=%+v, want code=%s param=limit", target, env.Error, CodeInvalidJSON)
		}
	}
}

func TestBatchHTTPInvalidOutputTTLReturns400(t *testing.T) {
	r := newTestBatchRouter(t, false, 1<<20)
	upW := uploadMultipartJSONL(t, r, "ttl.jsonl", "batch", `{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":"hello"}}`+"\n")
	if upW.Code != http.StatusOK {
		t.Fatalf("upload status = %d %s", upW.Code, upW.Body.String())
	}
	var f batch.FileObject
	if err := json.Unmarshal(upW.Body.Bytes(), &f); err != nil {
		t.Fatalf("unmarshal file: %v", err)
	}

	for _, tc := range []struct {
		name string
		ttl  int64
	}{
		{"negative", -1},
		{"above_30d", 2592001},
		{"max_int64", math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(batch.CreateBatchRequest{
				InputFileID: f.ID,
				Endpoint:    batch.EndpointEmbeddings,
				FDOptions: &batch.FDCreateOptions{
					ExecutionMode: batch.ExecutionExternal,
					OutputTTLSec:  tc.ttl,
				},
			})
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/batches", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("POST /v1/batches ttl=%d = %d %s, want 400", tc.ttl, w.Code, w.Body.String())
			}
			var env ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
				t.Fatalf("unmarshal error response: %v", err)
			}
			if env.Error.Code != CodeInvalidJSON {
				t.Fatalf("POST /v1/batches ttl=%d error=%+v, want code=%s", tc.ttl, env.Error, CodeInvalidJSON)
			}
		})
	}

	assertListBatchesValid(t, r, "/v1/batches", defaultListLimit, 0, false)
}

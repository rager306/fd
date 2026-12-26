package batch

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fd-api/cache"
	"fd-api/embed"
)

type deterministicEmbedder struct {
	mu          sync.Mutex
	calls       int
	seenTexts   []string
	callSizes   []int
	blockAfterN int
	failFirstN  int
	onBlock     func()
	scale       float32
}

func newDeterministicEmbedder() *deterministicEmbedder {
	return &deterministicEmbedder{scale: 1.0}
}

func (e *deterministicEmbedder) vectorFor(text string) []float32 {
	d := cache.TextDigest(text)
	vec := make([]float32, CanonicalDim)
	var normSq float64
	for i := range vec {
		b := d[i%len(d)]
		v := (float32(b)/127.5 - 1.0) * e.scale
		if i == 0 {
			v += 0.5
		}
		vec[i] = v
		normSq += float64(v) * float64(v)
	}
	inv := float32(1.0 / math.Sqrt(normSq))
	for i := range vec {
		vec[i] *= inv
	}
	return vec
}

func (e *deterministicEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.calls++
	callNo := e.calls
	e.seenTexts = append(e.seenTexts, texts...)
	e.callSizes = append(e.callSizes, len(texts))
	block := e.blockAfterN > 0 && callNo > e.blockAfterN
	fail := e.failFirstN > 0 && callNo <= e.failFirstN
	onBlock := e.onBlock
	e.mu.Unlock()

	if fail {
		return nil, errors.New("transient tei 503")
	}
	if block {
		if onBlock != nil {
			onBlock()
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}

	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = e.vectorFor(text)
	}
	return out, nil
}

func (e *deterministicEmbedder) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func (e *deterministicEmbedder) sizes() []int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.callSizes)
}

func TestDecodeBase64VectorRejectsNonFiniteAndWrongDim(t *testing.T) {
	if _, err := DecodeBase64Vector("not-base64!!!"); err == nil {
		t.Fatal("expected error for invalid base64")
	}
	if _, err := DecodeBase64Vector(embed.EncodeEmbedding(make([]float32, 512), embed.EncodingFormatBase64)); err == nil {
		t.Fatal("expected error for 512-d vector")
	}
	bad := make([]float32, CanonicalDim)
	bad[17] = float32(math.NaN())
	if _, err := DecodeBase64Vector(embed.EncodeEmbedding(bad, embed.EncodingFormatBase64)); err == nil {
		t.Fatal("expected error for NaN value")
	}
}

func mustUploadAndCreate(t *testing.T, mgr *Manager, name, content string, opts *FDCreateOptions) *Job {
	t.Helper()
	up, err := mgr.UploadFile(name, FilePurposeBatch, strings.NewReader(content))
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	b, err := mgr.CreateBatch(context.Background(), CreateBatchRequest{
		InputFileID: up.ID,
		Endpoint:    EndpointEmbeddings,
		FDOptions:   opts,
	})
	if err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}
	return b
}

func readOutputRecords(t *testing.T, store *Store, fileID string) []outputRecord {
	t.Helper()
	outFile, _, err := store.OpenFile(fileID)
	if err != nil {
		t.Fatalf("OpenFile output: %v", err)
	}
	defer func() { _ = outFile.Close() }()
	var lines []outputRecord
	scanner := bufio.NewScanner(outFile)
	for scanner.Scan() {
		var rec outputRecord
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			t.Fatalf("unmarshal output line: %v", err)
		}
		lines = append(lines, rec)
	}
	return lines
}

func readExportedMisses(t *testing.T, mgr *Manager, batchID string) (canaries, misses []MissLine) {
	t.Helper()
	var buf bytes.Buffer
	if err := mgr.ExportMisses(context.Background(), batchID, &buf); err != nil {
		t.Fatalf("ExportMisses: %v", err)
	}
	scanner := bufio.NewScanner(&buf)
	for scanner.Scan() {
		var line MissLine
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("unmarshal miss: %v", err)
		}
		if line.Type == MissRecordCanary {
			canaries = append(canaries, line)
		} else {
			misses = append(misses, line)
		}
	}
	return canaries, misses
}

func buildIngestPayload(emb *deterministicEmbedder, canaries, misses []MissLine, corruptFirstCanary bool) *bytes.Buffer {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for i, c := range canaries {
		vec := emb.vectorFor(c.Text)
		if corruptFirstCanary && i == 0 {
			for j := range vec {
				vec[j] = -vec[j]
			}
		}
		_ = enc.Encode(IngestLine{Type: MissRecordCanary, Digest: c.Digest, Embedding: embed.EncodeEmbedding(vec, embed.EncodingFormatBase64)})
	}
	for _, m := range misses {
		_ = enc.Encode(IngestLine{Type: MissRecordMiss, Digest: m.Digest, Embedding: embed.EncodeEmbedding(emb.vectorFor(m.Text), embed.EncodingFormatBase64)})
	}
	return &buf
}

func waitForBatchComplete(t *testing.T, store *Store, batchID string) *Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := store.GetBatch(batchID)
		if err != nil {
			t.Fatalf("GetBatch: %v", err)
		}
		if got.Status == StatusCompleted {
			return got
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("batch did not resume and complete after restart")
	return nil
}

func TestManagerCacheHitCompletesImmediately(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	local := cache.NewLocalCacheWithBudget(1000, 16<<20, time.Minute)
	defer func() { _ = local.Close() }()
	tiered := cache.NewTieredCache(local, nil, time.Minute)
	tiered.SetMany(context.Background(), []string{"alpha", "beta"}, CanonicalDim, [][]float32{
		emb.vectorFor("alpha"),
		emb.vectorFor("beta"),
	})

	mgr := NewManager(Config{StorageDir: dir, ModelID: "deepvk/USER-bge-m3", LocalWorkerEnabled: true}, store, emb, tiered, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	input := `{"custom_id":"r1","method":"POST","url":"/v1/embeddings","body":{"input":"alpha","dimensions":512,"encoding_format":"float"}}` + "\n" +
		`{"custom_id":"r2","method":"POST","url":"/v1/embeddings","body":{"input":["alpha","beta"],"dimensions":1024,"encoding_format":"base64"}}` + "\n"
	b := mustUploadAndCreate(t, mgr, "cached.jsonl", input, nil)
	if b.Status != StatusCompleted || emb.callCount() != 0 || b.OutputFileID == "" {
		t.Fatalf("status=%q calls=%d out=%q", b.Status, emb.callCount(), b.OutputFileID)
	}
	if b.FDEstimate == nil || b.FDEstimate.CacheHits != 2 || b.FDEstimate.ActiveRunner != RunnerCache {
		t.Fatalf("unexpected estimate: %+v", b.FDEstimate)
	}

	lines := readOutputRecords(t, store, b.OutputFileID)
	if len(lines) != 2 || lines[0].CustomID != "r1" || lines[1].CustomID != "r2" {
		t.Fatalf("unexpected output records: %+v", lines)
	}
	if lines[0].Response.Body.Data[0].Dimensions != 512 {
		t.Fatalf("r1 dimensions = %d, want 512", lines[0].Response.Body.Data[0].Dimensions)
	}
	if _, ok := lines[1].Response.Body.Data[1].Embedding.(string); !ok {
		t.Fatalf("r2 base64 embedding type = %T, want string", lines[1].Response.Body.Data[1].Embedding)
	}
}

func TestManagerValidationFailureCreatesFailedBatch(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	bad := `{"custom_id":"dup","method":"POST","url":"/v1/embeddings","body":{"input":"ok"}}` + "\n" +
		`{"custom_id":"dup","method":"POST","url":"/v1/embeddings","body":{"input":"second"}}` + "\n" +
		`{"custom_id":"bad-dim","method":"POST","url":"/v1/embeddings","body":{"input":"x","dimensions":256}}` + "\n"
	b := mustUploadAndCreate(t, mgr, "bad.jsonl", bad, nil)
	if b.Status != StatusFailed || b.Errors == nil || len(b.Errors.Data) != 2 {
		t.Fatalf("expected failed batch with 2 validation errors, got status=%s errors=%+v", b.Status, b.Errors)
	}
	if b.Errors.TotalErrors != 2 || b.Errors.Truncated {
		t.Fatalf("expected total_errors=2 truncated=false, got total_errors=%d truncated=%v", b.Errors.TotalErrors, b.Errors.Truncated)
	}
	got, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch: %v", err)
	}
	if got.Errors == nil || got.Errors.TotalErrors != 2 || got.Errors.Truncated {
		t.Fatalf("persisted batch expected total_errors=2 truncated=false, got %+v", got.Errors)
	}
}

func TestManagerValidationFailureTruncationMetadata(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	var bad strings.Builder
	const totalInvalid = 55
	for i := range totalInvalid {
		fmt.Fprintf(&bad, `{"custom_id":"bad-%d","method":"POST","url":"/v1/embeddings","body":{"input":"x","dimensions":256}}`+"\n", i)
	}
	b := mustUploadAndCreate(t, mgr, "many-bad.jsonl", bad.String(), nil)
	if b.Status != StatusFailed || b.Errors == nil {
		t.Fatalf("expected failed batch with errors, got status=%s errors=%+v", b.Status, b.Errors)
	}
	if len(b.Errors.Data) != maxValidationErrors || b.Errors.TotalErrors != totalInvalid || !b.Errors.Truncated {
		t.Fatalf("returned errors got len=%d total=%d truncated=%v, want len=%d total=%d truncated=true",
			len(b.Errors.Data), b.Errors.TotalErrors, b.Errors.Truncated, maxValidationErrors, totalInvalid)
	}
	got, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch: %v", err)
	}
	if got.Errors == nil || len(got.Errors.Data) != maxValidationErrors || got.Errors.TotalErrors != totalInvalid || !got.Errors.Truncated {
		t.Fatalf("persisted errors got %+v, want len=%d total=%d truncated=true", got.Errors, maxValidationErrors, totalInvalid)
	}

	parsed, emptyErrs, err := ParseInputFile(strings.NewReader(""), 10)
	if err != nil {
		t.Fatalf("ParseInputFile(empty): %v", err)
	}
	if len(emptyErrs) != 1 || parsed.ValidationErrorCount != 1 {
		t.Fatalf("empty file got len=%d total=%d, want 1/1", len(emptyErrs), parsed.ValidationErrorCount)
	}
}

func setManagerTestStorageQuota(store *Store, quota int64) {
	store.mu.Lock()
	store.maxStorageBytes = quota
	store.mu.Unlock()
}

//nolint:gocyclo // sequential quota rejection scenario verifies validating batch discard and accounting paths.
func TestManagerValidationFailureMetadataQuotaRejectionDiscardsValidatingBatch(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	store, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	mgr.now = func() time.Time { return now }
	defer func() { _ = mgr.Close() }()

	content := `{"custom_id":"dup","method":"POST","url":"/v1/embeddings","body":{"input":"ok"}}` + "\n" +
		`{"custom_id":"dup","method":"POST","url":"/v1/embeddings","body":{"input":"second"}}` + "\n" +
		`{"custom_id":"bad-dim","method":"POST","url":"/v1/embeddings","body":{"input":"x","dimensions":256}}` + "\n"
	uploaded, err := mgr.UploadFile("bad.jsonl", FilePurposeBatch, strings.NewReader(content))
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	parsed, valErrs, err := ParseInputFile(strings.NewReader(content), mgr.cfg.MaxRequestsPerBatch)
	if err != nil {
		t.Fatalf("ParseInputFile: %v", err)
	}
	if len(valErrs) == 0 {
		t.Fatal("expected validation errors for quota rejection fixture")
	}
	req := CreateBatchRequest{InputFileID: uploaded.ID, Endpoint: EndpointEmbeddings}
	validatingTemplate, _, err := mgr.newBatchJob(req)
	if err != nil {
		t.Fatalf("newBatchJob validating template: %v", err)
	}
	validatingMeta := int64(len(mustBatchMetadataPayload(t, validatingTemplate)))
	failedTemplate := cloneJob(validatingTemplate)
	failedTemplate.Status = StatusFailed
	failedTemplate.FailedAt = now.Unix()
	failedTemplate.Errors = &ErrorList{
		Object:      ObjectList,
		Data:        valErrs,
		TotalErrors: parsed.ValidationErrorCount,
		Truncated:   parsed.ValidationErrorCount > len(valErrs),
	}
	failedMeta := int64(len(mustBatchMetadataPayload(t, failedTemplate)))
	growth := failedMeta - validatingMeta
	if growth <= 1 {
		t.Fatalf("failed metadata growth = %d, want > 1", growth)
	}
	usedBefore := store.UsedStorageBytes()
	if usedBefore != uploaded.Bytes {
		t.Fatalf("UsedStorageBytes after upload = %d, want %d", usedBefore, uploaded.Bytes)
	}
	origQuota := store.MaxStorageBytes()
	setManagerTestStorageQuota(store, usedBefore+validatingMeta+growth-1)

	created, err := mgr.CreateBatch(context.Background(), req)
	if !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("CreateBatch over metadata-growth quota err = %v, want ErrStorageQuotaExceeded", err)
	}
	if created != nil {
		t.Fatalf("CreateBatch returned batch %+v alongside error %v", created, err)
	}
	if batches := store.ListBatches(); len(batches) != 0 {
		t.Fatalf("ListBatches after rejected validation failure = %+v, want empty", batches)
	}
	batchesDirEntries, err := os.ReadDir(store.batchesDir)
	if err != nil {
		t.Fatalf("ReadDir batchesDir: %v", err)
	}
	if len(batchesDirEntries) != 0 {
		t.Fatalf("batchesDir entries after rejected validation failure = %v, want empty", batchesDirEntries)
	}
	if got := totalBatchMetadataFileBytes(t, store); got != 0 {
		t.Fatalf("total batch metadata file bytes after rejection = %d, want 0", got)
	}
	if got := store.UsedStorageBytes(); got != uploaded.Bytes {
		t.Fatalf("UsedStorageBytes after rejection = %d, want file bytes %d", got, uploaded.Bytes)
	}

	f, meta, err := store.OpenFile(uploaded.ID)
	if err != nil {
		t.Fatalf("OpenFile input after rejection: %v", err)
	}
	raw, readErr := io.ReadAll(f)
	closeErr := f.Close()
	if readErr != nil {
		t.Fatalf("read input after rejection: %v", readErr)
	}
	if closeErr != nil {
		t.Fatalf("close input after rejection: %v", closeErr)
	}
	if string(raw) != content || meta.Bytes != uploaded.Bytes {
		t.Fatalf("input file after rejection: bytes=%d content=%q, want bytes=%d content=%q", meta.Bytes, raw, uploaded.Bytes, content)
	}

	// With sufficient quota, the same validation failure still persists a failed batch.
	setManagerTestStorageQuota(store, origQuota)
	created, err = mgr.CreateBatch(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateBatch under restored quota: %v", err)
	}
	if created == nil || created.Status != StatusFailed || created.FailedAt != now.Unix() || created.Errors == nil {
		t.Fatalf("created failed batch = %+v, want failed metadata", created)
	}
	if len(created.Errors.Data) != len(valErrs) || created.Errors.TotalErrors != parsed.ValidationErrorCount ||
		created.Errors.Truncated != (parsed.ValidationErrorCount > len(valErrs)) {
		t.Fatalf("created errors = %+v, want len=%d total=%d truncated=%v",
			created.Errors, len(valErrs), parsed.ValidationErrorCount, parsed.ValidationErrorCount > len(valErrs))
	}
	if batches := store.ListBatches(); len(batches) != 1 || batches[0].ID != created.ID {
		t.Fatalf("ListBatches after restored validation failure = %+v, want only %s", batches, created.ID)
	}
	if got := batchMetadataFileSize(t, store, created.ID); got != failedMeta {
		t.Fatalf("persisted failed metadata bytes = %d, want %d", got, failedMeta)
	}
	if got := store.UsedStorageBytes(); got != uploaded.Bytes+failedMeta {
		t.Fatalf("UsedStorageBytes after restored validation failure = %d, want file bytes + failed metadata = %d", got, uploaded.Bytes+failedMeta)
	}
	assertStoredPathExists(t, store.batchMetaPath(created.ID), "persisted failed batch metadata")
}

//nolint:gocyclo // sequential fail-batch persistence scenario exercises WAL preservation and accounting paths.
func TestManagerFailBatchPreservesWALWhenStatePersistenceRejected(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	store, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	mgr.now = func() time.Time { return now }
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "fail-quota.jsonl",
		`{"custom_id":"r1","method":"POST","url":"/v1/embeddings","body":{"input":"fail-batch-quota"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	if b.Status != StatusInProgress {
		t.Fatalf("external batch status = %s, want %s", b.Status, StatusInProgress)
	}
	record := VectorCheckpoint{
		Digest:    "fail-batch-wal-digest",
		Embedding: embed.EncodeEmbedding(emb.vectorFor("fail-batch-wal"), embed.EncodingFormatBase64),
	}
	if err := store.AppendVectors(b.ID, []VectorCheckpoint{record}); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	walPath := store.batchVectorsPath(b.ID)
	walBefore, err := os.ReadFile(walPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read WAL before failBatch: %v", err)
	}
	walSizeBefore := int64(len(walBefore))
	if size, err := store.VectorWALSize(b.ID); err != nil || size != walSizeBefore {
		t.Fatalf("VectorWALSize before failBatch = %d (err=%v), want %d", size, err, walSizeBefore)
	}
	digestsBefore, err := store.LoadVectorDigests(b.ID)
	if err != nil {
		t.Fatalf("LoadVectorDigests before failBatch: %v", err)
	}
	if len(digestsBefore) != 1 {
		t.Fatalf("WAL digests before failBatch = %d, want 1", len(digestsBefore))
	}
	if _, ok := digestsBefore[record.Digest]; !ok {
		t.Fatalf("WAL digests before failBatch missing %q", record.Digest)
	}
	cur, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch before failBatch: %v", err)
	}
	metaPath := store.batchMetaPath(b.ID)
	metaBefore, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata before failBatch: %v", err)
	}
	metaSizeBefore := int64(len(metaBefore))

	const failCode = "backend_error"
	const failMsg = "persistence rejected test failure"
	target := cloneJob(cur)
	target.Status = StatusFailed
	target.FailedAt = now.Unix()
	target.Errors = &ErrorList{
		Object: ObjectList,
		Data:   []ItemError{{Code: failCode, Message: failMsg}},
	}
	targetSize := int64(len(mustBatchMetadataPayload(t, target)))
	delta := targetSize - metaSizeBefore
	if delta <= 0 {
		t.Fatalf("failed metadata growth = %d, want > 0", delta)
	}
	usedBefore := store.UsedStorageBytes()
	origQuota := store.MaxStorageBytes()
	setManagerTestStorageQuota(store, usedBefore+delta-1)

	var logBuf bytes.Buffer
	mgr.logger = slog.New(slog.NewTextHandler(&logBuf, nil)).With("component", "batch_manager")
	mgr.failBatch(b.ID, failCode, failMsg)
	if !strings.Contains(logBuf.String(), ErrStorageQuotaExceeded.Error()) {
		t.Fatalf("failBatch quota rejection warning = %q, want %v", logBuf.String(), ErrStorageQuotaExceeded)
	}

	after, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch after rejected failBatch: %v", err)
	}
	if after.Status != StatusInProgress || after.FailedAt != 0 || after.Errors != nil {
		t.Fatalf("batch mutated after rejected failBatch: status=%s failed_at=%d errors=%+v",
			after.Status, after.FailedAt, after.Errors)
	}
	if got := store.UsedStorageBytes(); got != usedBefore {
		t.Fatalf("UsedStorageBytes after rejected failBatch = %d, want %d", got, usedBefore)
	}
	metaAfter, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata after rejected failBatch: %v", err)
	}
	if !bytes.Equal(metaAfter, metaBefore) {
		t.Fatalf("batch metadata changed after rejected failBatch: got %q, want %q", metaAfter, metaBefore)
	}
	walAfter, err := os.ReadFile(walPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read WAL after rejected failBatch: %v", err)
	}
	if !bytes.Equal(walAfter, walBefore) {
		t.Fatalf("WAL changed after rejected failBatch: got %q, want %q", walAfter, walBefore)
	}
	if gotSize, err := store.VectorWALSize(b.ID); err != nil || gotSize != walSizeBefore {
		t.Fatalf("VectorWALSize after rejected failBatch = %d (err=%v), want %d", gotSize, err, walSizeBefore)
	}
	digestsAfter, err := store.LoadVectorDigests(b.ID)
	if err != nil {
		t.Fatalf("LoadVectorDigests after rejected failBatch: %v", err)
	}
	if len(digestsAfter) != len(digestsBefore) {
		t.Fatalf("WAL digest count after rejected failBatch = %d, want %d", len(digestsAfter), len(digestsBefore))
	}
	for digest := range digestsBefore {
		if _, ok := digestsAfter[digest]; !ok {
			t.Fatalf("WAL digest %q lost after rejected failBatch", digest)
		}
	}

	setManagerTestStorageQuota(store, origQuota)
	mgr.failBatch(b.ID, failCode, failMsg)

	final, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch after retried failBatch: %v", err)
	}
	if final.Status != StatusFailed || final.FailedAt != now.Unix() || final.Errors == nil {
		t.Fatalf("final failed batch = %+v, want status=failed failed_at=%d errors present", final, now.Unix())
	}
	if len(final.Errors.Data) != 1 || final.Errors.Data[0].Code != failCode || final.Errors.Data[0].Message != failMsg {
		t.Fatalf("final batch errors = %+v, want code=%q message=%q", final.Errors, failCode, failMsg)
	}
	assertStoredPathAbsent(t, walPath, "vector WAL after failed batch persisted")
	if size, err := store.VectorWALSize(b.ID); err != nil || size != 0 {
		t.Fatalf("VectorWALSize after retried failBatch = %d (err=%v), want 0", size, err)
	}
	digestsFinal, err := store.LoadVectorDigests(b.ID)
	if err != nil || len(digestsFinal) != 0 {
		t.Fatalf("WAL digests after retried failBatch = %d (err=%v), want 0", len(digestsFinal), err)
	}
	if got := batchMetadataFileSize(t, store, b.ID); got != targetSize {
		t.Fatalf("final failed metadata bytes = %d, want %d", got, targetSize)
	}
	if got, want := store.UsedStorageBytes(), usedBefore+targetSize-metaSizeBefore-walSizeBefore; got != want {
		t.Fatalf("UsedStorageBytes after retried failBatch = %d, want %d (WAL bytes credited)", got, want)
	}
}

//nolint:gocyclo // sequential cancellation persistence scenario exercises WAL preservation and accounting paths.
func TestManagerFinalizeCancelledPreservesWALWhenStatePersistenceRejected(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	store, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	mgr.now = func() time.Time { return now }
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "cancel-quota.jsonl",
		`{"custom_id":"r1","method":"POST","url":"/v1/embeddings","body":{"input":"cancel-batch-quota"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	if _, err := store.UpdateBatch(b.ID, func(cur *Job) error {
		cur.Status = StatusCancelling
		return nil
	}); err != nil {
		t.Fatalf("mark batch cancelling: %v", err)
	}
	record := VectorCheckpoint{
		Digest:    "cancel-batch-wal-digest",
		Embedding: embed.EncodeEmbedding(emb.vectorFor("cancel-batch-wal"), embed.EncodingFormatBase64),
	}
	if err := store.AppendVectors(b.ID, []VectorCheckpoint{record}); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	walPath := store.batchVectorsPath(b.ID)
	walBefore, err := os.ReadFile(walPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read WAL before finalizeCancelled: %v", err)
	}
	walSizeBefore := int64(len(walBefore))
	if size, err := store.VectorWALSize(b.ID); err != nil || size != walSizeBefore {
		t.Fatalf("VectorWALSize before finalizeCancelled = %d (err=%v), want %d", size, err, walSizeBefore)
	}
	digestsBefore, err := store.LoadVectorDigests(b.ID)
	if err != nil {
		t.Fatalf("LoadVectorDigests before finalizeCancelled: %v", err)
	}
	if len(digestsBefore) != 1 {
		t.Fatalf("WAL digests before finalizeCancelled = %d, want 1", len(digestsBefore))
	}
	if _, ok := digestsBefore[record.Digest]; !ok {
		t.Fatalf("WAL digests before finalizeCancelled missing %q", record.Digest)
	}
	cur, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch before finalizeCancelled: %v", err)
	}
	metaPath := store.batchMetaPath(b.ID)
	metaBefore, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata before finalizeCancelled: %v", err)
	}
	metaSizeBefore := int64(len(metaBefore))

	target := cloneJob(cur)
	target.Status = StatusCancelled
	target.CancelledAt = now.Unix()
	targetSize := int64(len(mustBatchMetadataPayload(t, target)))
	delta := targetSize - metaSizeBefore
	if delta <= 0 {
		t.Fatalf("cancelled metadata growth = %d, want > 0", delta)
	}
	usedBefore := store.UsedStorageBytes()
	origQuota := store.MaxStorageBytes()
	setManagerTestStorageQuota(store, usedBefore+delta-1)

	var logBuf bytes.Buffer
	mgr.logger = slog.New(slog.NewTextHandler(&logBuf, nil)).With("component", "batch_manager")
	mgr.finalizeCancelled(b.ID)
	if !strings.Contains(logBuf.String(), ErrStorageQuotaExceeded.Error()) {
		t.Fatalf("finalizeCancelled quota rejection warning = %q, want %v", logBuf.String(), ErrStorageQuotaExceeded)
	}

	after, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch after rejected finalizeCancelled: %v", err)
	}
	if after.Status != StatusCancelling || after.CancelledAt != 0 {
		t.Fatalf("batch mutated after rejected finalizeCancelled: status=%s cancelled_at=%d", after.Status, after.CancelledAt)
	}
	if got := store.UsedStorageBytes(); got != usedBefore {
		t.Fatalf("UsedStorageBytes after rejected finalizeCancelled = %d, want %d", got, usedBefore)
	}
	metaAfter, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata after rejected finalizeCancelled: %v", err)
	}
	if !bytes.Equal(metaAfter, metaBefore) {
		t.Fatalf("batch metadata changed after rejected finalizeCancelled: got %q, want %q", metaAfter, metaBefore)
	}
	walAfter, err := os.ReadFile(walPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read WAL after rejected finalizeCancelled: %v", err)
	}
	if !bytes.Equal(walAfter, walBefore) {
		t.Fatalf("WAL changed after rejected finalizeCancelled: got %q, want %q", walAfter, walBefore)
	}
	if gotSize, err := store.VectorWALSize(b.ID); err != nil || gotSize != walSizeBefore {
		t.Fatalf("VectorWALSize after rejected finalizeCancelled = %d (err=%v), want %d", gotSize, err, walSizeBefore)
	}
	digestsAfter, err := store.LoadVectorDigests(b.ID)
	if err != nil {
		t.Fatalf("LoadVectorDigests after rejected finalizeCancelled: %v", err)
	}
	if len(digestsAfter) != len(digestsBefore) {
		t.Fatalf("WAL digest count after rejected finalizeCancelled = %d, want %d", len(digestsAfter), len(digestsBefore))
	}
	for digest := range digestsBefore {
		if _, ok := digestsAfter[digest]; !ok {
			t.Fatalf("WAL digest %q lost after rejected finalizeCancelled", digest)
		}
	}

	setManagerTestStorageQuota(store, origQuota)
	mgr.finalizeCancelled(b.ID)

	final, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch after retried finalizeCancelled: %v", err)
	}
	if final.Status != StatusCancelled || final.CancelledAt != now.Unix() {
		t.Fatalf("final cancelled batch = %+v, want status=cancelled cancelled_at=%d", final, now.Unix())
	}
	assertStoredPathAbsent(t, walPath, "vector WAL after cancelled batch persisted")
	if size, err := store.VectorWALSize(b.ID); err != nil || size != 0 {
		t.Fatalf("VectorWALSize after retried finalizeCancelled = %d (err=%v), want 0", size, err)
	}
	digestsFinal, err := store.LoadVectorDigests(b.ID)
	if err != nil || len(digestsFinal) != 0 {
		t.Fatalf("WAL digests after retried finalizeCancelled = %d (err=%v), want 0", len(digestsFinal), err)
	}
	if got := batchMetadataFileSize(t, store, b.ID); got != targetSize {
		t.Fatalf("final cancelled metadata bytes = %d, want %d", got, targetSize)
	}
	if got, want := store.UsedStorageBytes(), usedBefore+targetSize-metaSizeBefore-walSizeBefore; got != want {
		t.Fatalf("UsedStorageBytes after retried finalizeCancelled = %d, want %d (WAL bytes credited)", got, want)
	}
}

//nolint:gocyclo // sequential worker-tick scenario verifies cancellation backoff and WAL accounting paths.
func TestManagerProcessNextLocalBatchBacksOffWhenFinalizeCancelledRejected(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	store, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	mgr.now = func() time.Time { return now }
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "cancel-backoff.jsonl",
		`{"custom_id":"r1","method":"POST","url":"/v1/embeddings","body":{"input":"cancel-backoff"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	if _, err := store.UpdateBatch(b.ID, func(cur *Job) error {
		cur.Status = StatusCancelling
		return nil
	}); err != nil {
		t.Fatalf("mark batch cancelling: %v", err)
	}
	record := VectorCheckpoint{
		Digest:    "cancel-backoff-wal-digest",
		Embedding: embed.EncodeEmbedding(emb.vectorFor("cancel-backoff-wal"), embed.EncodingFormatBase64),
	}
	if err := store.AppendVectors(b.ID, []VectorCheckpoint{record}); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	walPath := store.batchVectorsPath(b.ID)
	walBefore, err := os.ReadFile(walPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read WAL before rejected finalizeCancelled: %v", err)
	}
	walSizeBefore := int64(len(walBefore))
	digestsBefore, err := store.LoadVectorDigests(b.ID)
	if err != nil {
		t.Fatalf("LoadVectorDigests before rejected finalizeCancelled: %v", err)
	}
	if len(digestsBefore) != 1 {
		t.Fatalf("WAL digests before rejected finalizeCancelled = %d, want 1", len(digestsBefore))
	}
	if _, ok := digestsBefore[record.Digest]; !ok {
		t.Fatalf("WAL digests before rejected finalizeCancelled missing %q", record.Digest)
	}
	cur, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch before rejected finalizeCancelled: %v", err)
	}
	metaPath := store.batchMetaPath(b.ID)
	metaBefore, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata before rejected finalizeCancelled: %v", err)
	}
	metaSizeBefore := int64(len(metaBefore))
	target := cloneJob(cur)
	target.Status = StatusCancelled
	target.CancelledAt = now.Unix()
	targetSize := int64(len(mustBatchMetadataPayload(t, target)))
	delta := targetSize - metaSizeBefore
	if delta <= 0 {
		t.Fatalf("cancelled metadata growth = %d, want > 0", delta)
	}
	usedBefore := store.UsedStorageBytes()
	origQuota := store.MaxStorageBytes()
	setManagerTestStorageQuota(store, usedBefore+delta-1)

	if mgr.processNextLocalBatch() {
		t.Fatal("processNextLocalBatch returned true after rejected finalizeCancelled, want false backoff")
	}
	after, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch after rejected finalizeCancelled: %v", err)
	}
	if after.Status != StatusCancelling || after.CancelledAt != 0 {
		t.Fatalf("batch mutated after rejected finalizeCancelled: status=%s cancelled_at=%d", after.Status, after.CancelledAt)
	}
	if got := store.UsedStorageBytes(); got != usedBefore {
		t.Fatalf("UsedStorageBytes after rejected finalizeCancelled = %d, want %d", got, usedBefore)
	}
	metaAfter, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata after rejected finalizeCancelled: %v", err)
	}
	if !bytes.Equal(metaAfter, metaBefore) {
		t.Fatalf("batch metadata changed after rejected finalizeCancelled: got %q, want %q", metaAfter, metaBefore)
	}
	walAfter, err := os.ReadFile(walPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read WAL after rejected finalizeCancelled: %v", err)
	}
	if !bytes.Equal(walAfter, walBefore) {
		t.Fatalf("WAL changed after rejected finalizeCancelled: got %q, want %q", walAfter, walBefore)
	}
	digestsAfter, err := store.LoadVectorDigests(b.ID)
	if err != nil {
		t.Fatalf("LoadVectorDigests after rejected finalizeCancelled: %v", err)
	}
	if len(digestsAfter) != len(digestsBefore) {
		t.Fatalf("WAL digest count after rejected finalizeCancelled = %d, want %d", len(digestsAfter), len(digestsBefore))
	}
	for digest := range digestsBefore {
		if _, ok := digestsAfter[digest]; !ok {
			t.Fatalf("WAL digest %q lost after rejected finalizeCancelled", digest)
		}
	}
	if size, err := store.VectorWALSize(b.ID); err != nil || size != walSizeBefore {
		t.Fatalf("VectorWALSize after rejected finalizeCancelled = %d (err=%v), want %d", size, err, walSizeBefore)
	}

	setManagerTestStorageQuota(store, origQuota)
	if !mgr.processNextLocalBatch() {
		t.Fatal("processNextLocalBatch returned false after quota restore, want true")
	}
	final, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch after retried finalizeCancelled: %v", err)
	}
	if final.Status != StatusCancelled || final.CancelledAt != now.Unix() {
		t.Fatalf("final cancelled batch = %+v, want status=cancelled cancelled_at=%d", final, now.Unix())
	}
	assertStoredPathAbsent(t, walPath, "vector WAL after cancelled batch persisted")
	if size, err := store.VectorWALSize(b.ID); err != nil || size != 0 {
		t.Fatalf("VectorWALSize after retried finalizeCancelled = %d (err=%v), want 0", size, err)
	}
	if digestsFinal, err := store.LoadVectorDigests(b.ID); err != nil || len(digestsFinal) != 0 {
		t.Fatalf("WAL digests after retried finalizeCancelled = %d (err=%v), want 0", len(digestsFinal), err)
	}
	if got := batchMetadataFileSize(t, store, b.ID); got != targetSize {
		t.Fatalf("final cancelled metadata bytes = %d, want %d", got, targetSize)
	}
	if got, want := store.UsedStorageBytes(), usedBefore+targetSize-metaSizeBefore-walSizeBefore; got != want {
		t.Fatalf("UsedStorageBytes after retried finalizeCancelled = %d, want %d (WAL bytes credited)", got, want)
	}
}

//nolint:gocyclo // sequential worker-tick scenario verifies input-failure backoff and WAL accounting paths.
func TestManagerLocalWorkerBacksOffWhenFailBatchRejected(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	store, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	mgr.now = func() time.Time { return now }
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "fail-backoff.jsonl",
		`{"custom_id":"r1","method":"POST","url":"/v1/embeddings","body":{"input":"fail-backoff"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionLocal})
	if b.Status != StatusInProgress {
		t.Fatalf("local batch status = %s, want %s", b.Status, StatusInProgress)
	}
	record := VectorCheckpoint{
		Digest:    "fail-backoff-wal-digest",
		Embedding: embed.EncodeEmbedding(emb.vectorFor("fail-backoff-wal"), embed.EncodingFormatBase64),
	}
	if err := store.AppendVectors(b.ID, []VectorCheckpoint{record}); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	walPath := store.batchVectorsPath(b.ID)
	walBefore, err := os.ReadFile(walPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read WAL before rejected failBatch: %v", err)
	}
	walSizeBefore := int64(len(walBefore))
	digestsBefore, err := store.LoadVectorDigests(b.ID)
	if err != nil {
		t.Fatalf("LoadVectorDigests before rejected failBatch: %v", err)
	}
	if len(digestsBefore) != 1 {
		t.Fatalf("WAL digests before rejected failBatch = %d, want 1", len(digestsBefore))
	}
	if _, ok := digestsBefore[record.Digest]; !ok {
		t.Fatalf("WAL digests before rejected failBatch missing %q", record.Digest)
	}
	contentPath := store.fileContentPath(b.InputFileID)
	if err := os.Remove(contentPath); err != nil { //nolint:gosec // G304: test-controlled stored input under t.TempDir
		t.Fatalf("remove input content path: %v", err)
	}
	_, parseErr := mgr.parseStoredInput(b.InputFileID)
	if parseErr == nil {
		t.Fatal("parseStoredInput succeeded after removing input content, want error")
	}
	cur, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch before rejected failBatch: %v", err)
	}
	metaPath := store.batchMetaPath(b.ID)
	metaBefore, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata before rejected failBatch: %v", err)
	}
	metaSizeBefore := int64(len(metaBefore))
	target := cloneJob(cur)
	target.Status = StatusFailed
	target.FailedAt = now.Unix()
	target.Errors = &ErrorList{
		Object: ObjectList,
		Data:   []ItemError{{Code: "input_read_error", Message: parseErr.Error()}},
	}
	targetSize := int64(len(mustBatchMetadataPayload(t, target)))
	delta := targetSize - metaSizeBefore
	if delta <= 0 {
		t.Fatalf("failed metadata growth = %d, want > 0", delta)
	}
	usedBefore := store.UsedStorageBytes()
	origQuota := store.MaxStorageBytes()
	setManagerTestStorageQuota(store, usedBefore+delta-1)

	if mgr.processNextLocalBatch() {
		t.Fatal("processNextLocalBatch returned true after rejected failBatch, want false backoff")
	}
	after, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch after rejected failBatch: %v", err)
	}
	if after.Status != StatusInProgress || after.FailedAt != 0 || after.Errors != nil {
		t.Fatalf("batch mutated after rejected failBatch: status=%s failed_at=%d errors=%+v",
			after.Status, after.FailedAt, after.Errors)
	}
	if got := store.UsedStorageBytes(); got != usedBefore {
		t.Fatalf("UsedStorageBytes after rejected failBatch = %d, want %d", got, usedBefore)
	}
	metaAfter, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata after rejected failBatch: %v", err)
	}
	if !bytes.Equal(metaAfter, metaBefore) {
		t.Fatalf("batch metadata changed after rejected failBatch: got %q, want %q", metaAfter, metaBefore)
	}
	walAfter, err := os.ReadFile(walPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read WAL after rejected failBatch: %v", err)
	}
	if !bytes.Equal(walAfter, walBefore) {
		t.Fatalf("WAL changed after rejected failBatch: got %q, want %q", walAfter, walBefore)
	}
	digestsAfter, err := store.LoadVectorDigests(b.ID)
	if err != nil {
		t.Fatalf("LoadVectorDigests after rejected failBatch: %v", err)
	}
	if len(digestsAfter) != len(digestsBefore) {
		t.Fatalf("WAL digest count after rejected failBatch = %d, want %d", len(digestsAfter), len(digestsBefore))
	}
	for digest := range digestsBefore {
		if _, ok := digestsAfter[digest]; !ok {
			t.Fatalf("WAL digest %q lost after rejected failBatch", digest)
		}
	}
	if size, err := store.VectorWALSize(b.ID); err != nil || size != walSizeBefore {
		t.Fatalf("VectorWALSize after rejected failBatch = %d (err=%v), want %d", size, err, walSizeBefore)
	}

	setManagerTestStorageQuota(store, origQuota)
	if !mgr.processNextLocalBatch() {
		t.Fatal("processNextLocalBatch returned false after quota restore, want true")
	}
	final, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch after retried failBatch: %v", err)
	}
	if final.Status != StatusFailed || final.FailedAt != now.Unix() || final.Errors == nil {
		t.Fatalf("final failed batch = %+v, want status=failed failed_at=%d errors present", final, now.Unix())
	}
	if len(final.Errors.Data) != 1 || final.Errors.Data[0].Code != "input_read_error" || final.Errors.Data[0].Message != parseErr.Error() {
		t.Fatalf("final batch errors = %+v, want code=input_read_error message=%q", final.Errors, parseErr.Error())
	}
	assertStoredPathAbsent(t, walPath, "vector WAL after failed batch persisted")
	if size, err := store.VectorWALSize(b.ID); err != nil || size != 0 {
		t.Fatalf("VectorWALSize after retried failBatch = %d (err=%v), want 0", size, err)
	}
	if digestsFinal, err := store.LoadVectorDigests(b.ID); err != nil || len(digestsFinal) != 0 {
		t.Fatalf("WAL digests after retried failBatch = %d (err=%v), want 0", len(digestsFinal), err)
	}
	if got := batchMetadataFileSize(t, store, b.ID); got != targetSize {
		t.Fatalf("final failed metadata bytes = %d, want %d", got, targetSize)
	}
	if got, want := store.UsedStorageBytes(), usedBefore+targetSize-metaSizeBefore-walSizeBefore; got != want {
		t.Fatalf("UsedStorageBytes after retried failBatch = %d, want %d (WAL bytes credited)", got, want)
	}
}

func TestManagerLocalWorkerYieldsAndResumesAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	store1 := mustNewTestStore(t, dir, time.Now())

	var inFlight atomic.Int64
	inFlight.Store(1)

	blockedCh := make(chan struct{}, 1)
	emb1 := newDeterministicEmbedder()
	emb1.blockAfterN = 1
	emb1.onBlock = func() {
		select {
		case blockedCh <- struct{}{}:
		default:
		}
	}

	mgr1 := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store1, emb1, nil, inFlight.Load, func() int { return 2 }, nil, MetricsHooks{})
	mgr1.Start()

	input := `{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":["t1","t2"]}}` + "\n" +
		`{"custom_id":"c2","method":"POST","url":"/v1/embeddings","body":{"input":["t2","t3","t4"]}}` + "\n"
	b := mustUploadAndCreate(t, mgr1, "resume.jsonl", input, nil)

	time.Sleep(120 * time.Millisecond)
	if emb1.callCount() != 0 {
		t.Fatalf("worker ran while online inFlight=1 (calls=%d)", emb1.callCount())
	}

	inFlight.Store(0)
	select {
	case <-blockedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for chunk 1 checkpoint and chunk 2 block")
	}
	_ = mgr1.Close()

	store2 := mustNewTestStore(t, dir, time.Now())
	emb2 := newDeterministicEmbedder()
	mgr2 := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store2, emb2, nil, nil, func() int { return 2 }, nil, MetricsHooks{})
	mgr2.Start()
	defer func() { _ = mgr2.Close() }()

	got := waitForBatchComplete(t, store2, b.ID)
	if got.RequestCounts.Completed != 2 || got.OutputFileID == "" {
		t.Fatalf("unexpected completed batch: %+v", got)
	}
	if emb2.callCount() != 1 || len(emb2.seenTexts) != 2 {
		t.Fatalf("after restart emb2 calls=%d texts=%v, want 1 call with 2 remaining texts", emb2.callCount(), emb2.seenTexts)
	}
}

func TestManagerChunkSizeResolvedAfterReadiness(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()

	var ready atomic.Bool
	var readyChecks atomic.Int64
	var earlySizes atomic.Int64
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, nil, nil, func() int {
		if !ready.Load() {
			earlySizes.Add(1)
			return 32
		}
		return 4
	}, nil, MetricsHooks{})
	mgr.SetReadyChecker(func() bool {
		readyChecks.Add(1)
		return ready.Load()
	})
	mgr.Start()
	defer func() { _ = mgr.Close() }()

	input := `{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":"t1"}}` + "\n" +
		`{"custom_id":"c2","method":"POST","url":"/v1/embeddings","body":{"input":"t2"}}` + "\n" +
		`{"custom_id":"c3","method":"POST","url":"/v1/embeddings","body":{"input":"t3"}}` + "\n" +
		`{"custom_id":"c4","method":"POST","url":"/v1/embeddings","body":{"input":"t4"}}` + "\n" +
		`{"custom_id":"c5","method":"POST","url":"/v1/embeddings","body":{"input":"t5"}}` + "\n" +
		`{"custom_id":"c6","method":"POST","url":"/v1/embeddings","body":{"input":"t6"}}` + "\n"
	b := mustUploadAndCreate(t, mgr, "chunk-size.jsonl", input, nil)

	deadline := time.Now().Add(3 * time.Second)
	for readyChecks.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if readyChecks.Load() == 0 {
		t.Fatal("worker never reached the readiness gate")
	}
	ready.Store(true)

	got := waitForBatchComplete(t, store, b.ID)
	if got.OutputFileID == "" {
		t.Fatalf("batch did not complete: %+v", got)
	}
	if earlySizes.Load() != 0 {
		t.Fatalf("chunk size sampled before readiness %d times", earlySizes.Load())
	}
	if sizes := emb.sizes(); !slices.Equal(sizes, []int{4, 2}) {
		t.Fatalf("embed call sizes = %v, want [4 2] resolved after readiness", sizes)
	}
}

func TestManagerExternalBurstExportIngestAndParityGate(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	local := cache.NewLocalCacheWithBudget(1000, 16<<20, time.Minute)
	defer func() { _ = local.Close() }()
	tiered := cache.NewTieredCache(local, nil, time.Minute)

	var parityPassed, parityFailed atomic.Int32
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, tiered, nil, func() int { return 8 }, nil, MetricsHooks{
		OnParityCheck: func(result string) {
			if result == "passed" {
				parityPassed.Add(1)
			} else {
				parityFailed.Add(1)
			}
		},
	})
	mgr.Start()
	defer func() { _ = mgr.Close() }()

	input := `{"custom_id":"e1","method":"POST","url":"/v1/embeddings","body":{"input":"ext-one"}}` + "\n" +
		`{"custom_id":"e2","method":"POST","url":"/v1/embeddings","body":{"input":"ext-two"}}` + "\n"
	b := mustUploadAndCreate(t, mgr, "ext.jsonl", input, &FDCreateOptions{ExecutionMode: ExecutionExternal})
	if b.FDEstimate.ActiveRunner != RunnerExternal {
		t.Fatalf("active_runner = %q, want external", b.FDEstimate.ActiveRunner)
	}

	canaries, misses := readExportedMisses(t, mgr, b.ID)
	if len(canaries) != len(canaryCorpus) || len(misses) != 2 {
		t.Fatalf("exported canaries=%d misses=%d, want %d and 2", len(canaries), len(misses), len(canaryCorpus))
	}

	assertDriftedIngestRejected(t, mgr, emb, tiered, b.ID, canaries, misses, &parityFailed)
	assertChunkedValidIngestCompletes(t, mgr, emb, tiered, b.ID, canaries, misses, &parityPassed)
}

func assertDriftedIngestRejected(t *testing.T, mgr *Manager, emb *deterministicEmbedder, tiered *cache.TieredCache, batchID string, canaries, misses []MissLine, parityFailed *atomic.Int32) {
	t.Helper()
	drifted := buildIngestPayload(emb, canaries, misses, true)
	if summary, err := mgr.IngestVectors(context.Background(), batchID, drifted); !errors.Is(err, ErrParityMismatch) || summary.Parity.Passed {
		t.Fatalf("drifted ingest err=%v summary=%+v, want ErrParityMismatch", err, summary)
	}
	if _, hit := tiered.GetIfPresent(context.Background(), "ext-one", CanonicalDim); hit || parityFailed.Load() != 1 {
		t.Fatal("drifted ingest must not populate cache and must record parity failure")
	}
	digests, err := mgr.store.LoadVectorDigests(batchID)
	if err != nil || len(digests) != 0 {
		t.Fatalf("drifted ingest wrote %d WAL records (err=%v), want none", len(digests), err)
	}
	assertNoIngestSpoolFiles(t, mgr.store)
}

func assertNoIngestSpoolFiles(t *testing.T, store *Store) {
	t.Helper()
	entries, err := os.ReadDir(store.filesDir)
	if err != nil {
		t.Fatalf("ReadDir files dir: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "ingest-spool") {
			t.Fatalf("ingest spool temp file leaked: %s", entry.Name())
		}
	}
}

func assertChunkedValidIngestCompletes(t *testing.T, mgr *Manager, emb *deterministicEmbedder, tiered *cache.TieredCache, batchID string, canaries, misses []MissLine, parityPassed *atomic.Int32) {
	t.Helper()
	s1, err := mgr.IngestVectors(context.Background(), batchID, buildIngestPayload(emb, canaries, misses[:1], false))
	if err != nil || s1.Status != StatusInProgress || s1.RemainingMisses != 1 || !s1.Parity.Passed {
		t.Fatalf("partial ingest 1 err=%v summary=%+v", err, s1)
	}
	if _, hit := tiered.GetIfPresent(context.Background(), misses[0].Text, CanonicalDim); !hit {
		t.Fatal("valid ingested vector should backfill tiered cache")
	}

	s2, err := mgr.IngestVectors(context.Background(), batchID, buildIngestPayload(emb, canaries, misses[1:], false))
	if err != nil || s2.Status != StatusCompleted || s2.RemainingMisses != 0 || s2.OutputFileID == "" || parityPassed.Load() != 2 {
		t.Fatalf("final ingest err=%v summary=%+v passed=%d", err, s2, parityPassed.Load())
	}
}

func TestManagerReadinessGateAndConcurrentIngestCancelRace(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()

	var ready atomic.Bool
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, nil, nil, func() int { return 4 }, nil, MetricsHooks{})
	mgr.SetReadyChecker(ready.Load)
	mgr.Start()
	defer func() { _ = mgr.Close() }()

	// Reject execution_mode=local when local worker disabled.
	disabledMgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = disabledMgr.Close() }()
	upTmp, _ := disabledMgr.UploadFile("d.jsonl", FilePurposeBatch, strings.NewReader(`{"custom_id":"d1","method":"POST","url":"/v1/embeddings","body":{"input":"x"}}`+"\n"))
	if _, err := disabledMgr.CreateBatch(context.Background(), CreateBatchRequest{
		InputFileID: upTmp.ID,
		Endpoint:    EndpointEmbeddings,
		FDOptions:   &FDCreateOptions{ExecutionMode: ExecutionLocal},
	}); !errors.Is(err, ErrInvalidBatchFile) {
		t.Fatalf("expected ErrInvalidBatchFile for local mode when worker disabled, got %v", err)
	}

	b := mustUploadAndCreate(t, mgr, "ready.jsonl", `{"custom_id":"r1","method":"POST","url":"/v1/embeddings","body":{"input":"ready-text"}}`+"\n", nil)
	time.Sleep(100 * time.Millisecond)
	if emb.callCount() != 0 {
		t.Fatalf("worker ran before ready=true (calls=%d)", emb.callCount())
	}
	ready.Store(true)
	got := waitForBatchComplete(t, store, b.ID)
	if got.OutputFileID == "" || emb.callCount() != 1 {
		t.Fatalf("expected batch to complete in a single embed call, got=%+v calls=%d", got, emb.callCount())
	}

	// Concurrent ingest + cancel race check (-race).
	ext := mustUploadAndCreate(t, mgr, "race.jsonl", `{"custom_id":"rc1","method":"POST","url":"/v1/embeddings","body":{"input":"race-text"}}`+"\n", &FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, ext.ID)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = mgr.IngestVectors(context.Background(), ext.ID, buildIngestPayload(emb, canaries, misses, false))
	}()
	go func() {
		defer wg.Done()
		_, _ = mgr.CancelBatch(ext.ID)
	}()
	wg.Wait()
	finalJob, err := store.GetBatch(ext.ID)
	if err != nil || !finalJob.Status.IsTerminal() {
		t.Fatalf("expected terminal status after concurrent ingest/cancel, got err=%v job=%+v", err, finalJob)
	}
}

func TestManagerLocalDrainDoesNotRetryFailedChunk(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	emb.failFirstN = 10 // fail every call

	var chunkErrors atomic.Int32
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, nil, nil, func() int { return 4 }, nil, MetricsHooks{
		OnChunk: func(runner, result string) {
			if runner == RunnerLocal && result == metricResultError {
				chunkErrors.Add(1)
			}
		},
	})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "fail-once.jsonl", `{"custom_id":"f1","method":"POST","url":"/v1/embeddings","body":{"input":"always-fail"}}`+"\n", nil)
	parsed, err := mgr.parseStoredInput(b.InputFileID)
	if err != nil {
		t.Fatalf("parseStoredInput: %v", err)
	}
	if ok := mgr.drainMissingChunks(b.ID, parsed, map[string]struct{}{}); ok {
		t.Fatal("expected drainMissingChunks to return false on permanent embedder failure")
	}
	if calls := emb.callCount(); calls != 1 {
		t.Fatalf("Embed called %d times, want 1 (no outer retry)", calls)
	}
	if chunkErrors.Load() != 1 {
		t.Fatalf("local error chunk metric count = %d, want 1", chunkErrors.Load())
	}
	got, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch: %v", err)
	}
	if got.Status != StatusFailed || got.Errors == nil || len(got.Errors.Data) != 1 || got.Errors.Data[0].Code != "backend_error" {
		t.Fatalf("expected failed batch with backend_error, got status=%s errors=%+v", got.Status, got.Errors)
	}
	if got.Errors.TotalErrors != 0 || got.Errors.Truncated {
		t.Fatalf("runtime failure must leave truncation metadata unset, got %+v", got.Errors)
	}
}

func TestManagerIngestSpoolsLargeChunkAcrossWindows(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	local := cache.NewLocalCacheWithBudget(2000, 32<<20, time.Minute)
	defer func() { _ = local.Close() }()
	tiered := cache.NewTieredCache(local, nil, time.Minute)
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, tiered, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	var input strings.Builder
	const total = 200
	for i := range total {
		fmt.Fprintf(&input, `{"custom_id":"s%d","method":"POST","url":"/v1/embeddings","body":{"input":"spool-item-%d","encoding_format":"base64"}}`+"\n", i, i)
	}
	b := mustUploadAndCreate(t, mgr, "spool.jsonl", input.String(), &FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	if len(misses) != total {
		t.Fatalf("misses = %d, want %d", len(misses), total)
	}

	// More misses than one replay window, plus a duplicate record: the digest
	// set must collapse duplicates within the request while the WAL and cache
	// backfill stay correct across window boundaries.
	const firstChunk = 150
	s1, err := mgr.IngestVectors(context.Background(), b.ID, ingestPayloadWithDuplicate(t, emb, canaries, misses[:firstChunk], misses[0]))
	assertIngestChunkPersisted(t, store, tiered, emb, b.ID, misses[:firstChunk], total, s1, err)
	assertNoIngestSpoolFiles(t, store)

	s2, err := mgr.IngestVectors(context.Background(), b.ID, buildIngestPayload(emb, canaries, misses[firstChunk:], false))
	if err != nil || s2.Status != StatusCompleted || s2.RemainingMisses != 0 || s2.OutputFileID == "" {
		t.Fatalf("chunked ingest 2 err=%v summary=%+v", err, s2)
	}
	records := readOutputRecords(t, store, s2.OutputFileID)
	if len(records) != total {
		t.Fatalf("output records = %d, want %d", len(records), total)
	}
	assertSpoolOutputRecords(t, emb, records, []int{0, ingestWindowSize - 1, ingestWindowSize, firstChunk - 1, total - 1})
	assertNoIngestSpoolFiles(t, store)
}

func assertSpoolOutputRecords(t *testing.T, emb *deterministicEmbedder, records []outputRecord, indices []int) {
	t.Helper()
	for _, idx := range indices {
		rec := records[idx]
		if rec.CustomID != fmt.Sprintf("s%d", idx) || rec.Response == nil || len(rec.Response.Body.Data) != 1 {
			t.Fatalf("record[%d] = %+v, want custom_id s%d with one embedding", idx, rec, idx)
		}
		want := embed.EncodeEmbedding(emb.vectorFor(fmt.Sprintf("spool-item-%d", idx)), embed.EncodingFormatBase64)
		if rec.Response.Body.Data[0].Embedding != want {
			t.Fatalf("record[%d] embedding does not match the spooled text across the window boundary", idx)
		}
	}
}

func TestManagerIngestReplayWindows(t *testing.T) {
	emb := newDeterministicEmbedder()
	batchID := "batch_0011223344556677"
	for _, total := range []int{ingestWindowSize - 1, ingestWindowSize, ingestWindowSize + 1, 2 * ingestWindowSize, 300} {
		t.Run(fmt.Sprintf("records=%d", total), func(t *testing.T) {
			store := mustNewTestStore(t, t.TempDir(), time.Now())
			mgr := NewManager(Config{StorageDir: t.TempDir()}, store, emb, nil, nil, nil, nil, MetricsHooks{})
			spool, err := newIngestSpool(store)
			if err != nil {
				t.Fatalf("newIngestSpool: %v", err)
			}
			defer spool.cleanup()
			texts := make(map[string]string, total)
			for i := range total {
				digest := fmt.Sprintf("%064x", i+1)
				text := fmt.Sprintf("replay-item-%d", i)
				texts[digest] = text
				rec := VectorCheckpoint{Digest: digest, Embedding: embed.EncodeEmbedding(emb.vectorFor(text), embed.EncodingFormatBase64)}
				if err := spool.append(rec); err != nil {
					t.Fatalf("spool append: %v", err)
				}
			}

			var sizes []int
			appendFn := func(_ string, recs []VectorCheckpoint) error {
				sizes = append(sizes, len(recs))
				return nil
			}
			appended, err := mgr.replayIngestSpool(context.Background(), batchID, texts, spool, appendFn)
			if err != nil {
				t.Fatalf("replayIngestSpool: %v", err)
			}
			if appended != total {
				t.Fatalf("replayIngestSpool appended = %d, want %d", appended, total)
			}
			var want []int
			for start := 0; start < total; start += ingestWindowSize {
				want = append(want, min(ingestWindowSize, total-start))
			}
			if !slices.Equal(sizes, want) {
				t.Fatalf("append windows = %v, want %v", sizes, want)
			}
		})
	}
}

func TestManagerIngestReplayRollsBackFailedWindow(t *testing.T) {
	store := mustNewTestStore(t, t.TempDir(), time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: t.TempDir()}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	spool, err := newIngestSpool(store)
	if err != nil {
		t.Fatalf("newIngestSpool: %v", err)
	}
	defer spool.cleanup()
	texts := make(map[string]string)
	total := 2 * ingestWindowSize
	for i := range total {
		digest := fmt.Sprintf("%064x", i+1)
		text := fmt.Sprintf("rollback-item-%d", i)
		texts[digest] = text
		rec := VectorCheckpoint{Digest: digest, Embedding: embed.EncodeEmbedding(emb.vectorFor(text), embed.EncodingFormatBase64)}
		if err := spool.append(rec); err != nil {
			t.Fatalf("spool append: %v", err)
		}
	}

	batchID := "batch_0011223344556677"
	boom := errors.New("injected append failure")
	calls := 0
	appendFn := func(id string, recs []VectorCheckpoint) error {
		calls++
		if calls == 2 {
			return boom
		}
		return store.AppendVectors(id, recs)
	}
	appended, err := mgr.replayIngestSpool(context.Background(), batchID, texts, spool, appendFn)
	if !errors.Is(err, boom) || appended != 0 {
		t.Fatalf("replay appended=%d err=%v, want 0 and injected failure", appended, err)
	}
	if calls != 2 {
		t.Fatalf("append calls = %d, want 2 (third window must not be attempted)", calls)
	}
	digests, err := store.LoadVectorDigests(batchID)
	if err != nil || len(digests) != 0 {
		t.Fatalf("failed replay left %d WAL records (err=%v), want rollback", len(digests), err)
	}
	// Rollback must release the written WAL bytes; only the still-open spool's
	// reservation remains until cleanup removes it.
	if used := store.UsedStorageBytes(); used != spool.reserved {
		t.Fatalf("failed replay accounted %d bytes, want only %d reserved for the spool", used, spool.reserved)
	}
	spool.cleanup()
	if used := store.UsedStorageBytes(); used != 0 {
		t.Fatalf("failed replay left %d accounted bytes after spool cleanup, want 0", used)
	}
}

func ingestPayloadWithDuplicate(t *testing.T, emb *deterministicEmbedder, canaries, misses []MissLine, dup MissLine) *bytes.Buffer {
	t.Helper()
	payload := buildIngestPayload(emb, canaries, misses, false)
	var dupLine bytes.Buffer
	err := json.NewEncoder(&dupLine).Encode(IngestLine{
		Type:      MissRecordMiss,
		Digest:    dup.Digest,
		Embedding: embed.EncodeEmbedding(emb.vectorFor(dup.Text), embed.EncodingFormatBase64),
	})
	if err != nil {
		t.Fatalf("encode duplicate ingest line: %v", err)
	}
	payload.Write(dupLine.Bytes())
	return payload
}

func assertIngestChunkPersisted(t *testing.T, store *Store, tiered *cache.TieredCache, emb *deterministicEmbedder, batchID string, misses []MissLine, total int, s *IngestSummary, err error) {
	t.Helper()
	if err != nil || s.VectorsIngested != len(misses) || !s.Parity.Passed {
		t.Fatalf("chunked ingest err=%v summary=%+v, want %d ingested", err, s, len(misses))
	}
	if s.Status != StatusInProgress || s.RemainingMisses != total-len(misses) {
		t.Fatalf("chunked ingest status=%s remaining=%d, want in_progress/%d", s.Status, s.RemainingMisses, total-len(misses))
	}
	digests, err := store.LoadVectorDigests(batchID)
	if err != nil || len(digests) != len(misses) {
		t.Fatalf("WAL digests after chunk = %d (err=%v), want %d", len(digests), err, len(misses))
	}
	for _, miss := range misses {
		if _, ok := digests[miss.Digest]; !ok {
			t.Fatalf("WAL missing digest %s after chunk", miss.Digest)
		}
	}
	for _, idx := range []int{0, ingestWindowSize - 1, ingestWindowSize, len(misses) - 1} {
		if idx >= len(misses) {
			continue
		}
		vec, hit := tiered.GetIfPresent(context.Background(), misses[idx].Text, CanonicalDim)
		if !hit || !slices.Equal(vec, emb.vectorFor(misses[idx].Text)) {
			t.Fatalf("cache backfill for record %d is missing or mismatched across the window boundary", idx)
		}
	}
}

func TestManagerIngestRejectsOverQuotaBeforeWriting(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStoreWithQuota(dir, time.Hour, 32<<10)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	var input strings.Builder
	const total = 10
	for i := range total {
		fmt.Fprintf(&input, `{"custom_id":"q%d","method":"POST","url":"/v1/embeddings","body":{"input":"quota-item-%d"}}`+"\n", i, i)
	}
	b := mustUploadAndCreate(t, mgr, "quota.jsonl", input.String(), &FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)

	payload := buildIngestPayload(emb, canaries, misses, false)
	if _, err := mgr.IngestVectors(context.Background(), b.ID, payload); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("over-quota ingest err = %v, want ErrStorageQuotaExceeded", err)
	}
	digests, err := store.LoadVectorDigests(b.ID)
	if err != nil || len(digests) != 0 {
		t.Fatalf("over-quota ingest wrote %d WAL records (err=%v), want none", len(digests), err)
	}
	assertNoIngestSpoolFiles(t, store)
}

func TestManagerIngestZeroRemainingQuotaRejectedWhileSpooling(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStoreWithQuota(dir, time.Hour, 32<<10)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "zero-quota.jsonl",
		`{"custom_id":"q0","method":"POST","url":"/v1/embeddings","body":{"input":"zero-quota-item"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)

	// Exhaust the quota after setup so RemainingVectorWALBytes() is exactly 0.
	store.mu.Lock()
	store.usedBytes = store.maxStorageBytes
	store.mu.Unlock()

	payload := buildIngestPayload(emb, canaries, misses, false)
	_, err = mgr.IngestVectors(context.Background(), b.ID, payload)
	if !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("zero-budget ingest err = %v, want ErrStorageQuotaExceeded", err)
	}
	if !strings.Contains(err.Error(), "ingest spool") {
		t.Fatalf("zero-budget ingest err = %v, want rejection while spooling rather than at replay", err)
	}
	digests, err := store.LoadVectorDigests(b.ID)
	if err != nil || len(digests) != 0 {
		t.Fatalf("zero-budget ingest wrote %d WAL records (err=%v), want none", len(digests), err)
	}
	assertNoIngestSpoolFiles(t, store)
}

func TestIngestSpoolReservesSharedQuotaAndReleasesOnCleanup(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStoreWithQuota(dir, time.Hour, 5<<10)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	base := store.UsedStorageBytes()
	rec := VectorCheckpoint{Digest: "d1", Embedding: strings.Repeat("A", 3<<10)}

	first, err := newIngestSpool(store)
	if err != nil {
		t.Fatalf("newIngestSpool(first): %v", err)
	}
	if err := first.append(rec); err != nil {
		t.Fatalf("first.append: %v", err)
	}
	if got := store.UsedStorageBytes(); got <= base {
		t.Fatalf("spooled record did not reserve quota: base=%d used=%d", base, got)
	}

	// A concurrent ingest for another batch must see the reserved bytes and be
	// rejected during spooling instead of overcommitting the shared quota.
	second, err := newIngestSpool(store)
	if err != nil {
		first.cleanup()
		t.Fatalf("newIngestSpool(second): %v", err)
	}
	if err := second.append(rec); !errors.Is(err, ErrStorageQuotaExceeded) {
		first.cleanup()
		second.cleanup()
		t.Fatalf("second.append err = %v, want ErrStorageQuotaExceeded", err)
	}
	second.cleanup()
	first.cleanup()
	if got := store.UsedStorageBytes(); got != base {
		t.Fatalf("UsedStorageBytes after spool cleanup = %d, want %d", got, base)
	}
	assertNoIngestSpoolFiles(t, store)
}

func TestLocalCheckpointSerializesWithBatchLock(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	// LocalWorkerEnabled permits ExecutionLocal batches; Start is not called so
	// the test drives the drain directly under a held batch lock.
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, nil, nil, func() int { return 4 }, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "local-lock.jsonl",
		`{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":"lock-one"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionLocal})
	parsed, err := mgr.parseStoredInput(b.InputFileID)
	if err != nil {
		t.Fatalf("parseStoredInput: %v", err)
	}

	// Hold the per-batch lock as IngestVectors does across its WAL baseline and
	// rollback; a local checkpoint append must wait instead of racing it.
	unlock, err := mgr.lockBatch(context.Background(), b.ID)
	if err != nil {
		t.Fatalf("lockBatch: %v", err)
	}
	done := make(chan bool, 1)
	go func() { done <- mgr.drainMissingChunks(b.ID, parsed, map[string]struct{}{}) }()

	deadline := time.Now().Add(3 * time.Second)
	for emb.callCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if emb.callCount() == 0 {
		unlock()
		t.Fatal("embedder was never called")
	}
	time.Sleep(100 * time.Millisecond)
	if digests, err := store.LoadVectorDigests(b.ID); err != nil || len(digests) != 0 {
		unlock()
		t.Fatalf("local checkpoint appended while batch lock held: %d records (err=%v)", len(digests), err)
	}
	unlock()

	select {
	case ok := <-done:
		if !ok {
			t.Fatal("drainMissingChunks returned false")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("drainMissingChunks did not finish after lock release")
	}
	if digests, err := store.LoadVectorDigests(b.ID); err != nil || len(digests) == 0 {
		t.Fatalf("local checkpoint missing after lock release: %d records (err=%v)", len(digests), err)
	}
}

func TestLocalCheckpointStopsWhenBatchCancelling(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, nil, nil, func() int { return 4 }, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "local-cancel.jsonl",
		`{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":"cancel-one"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionLocal})
	parsed, err := mgr.parseStoredInput(b.InputFileID)
	if err != nil {
		t.Fatalf("parseStoredInput: %v", err)
	}

	unlock, err := mgr.lockBatch(context.Background(), b.ID)
	if err != nil {
		t.Fatalf("lockBatch: %v", err)
	}
	done := make(chan bool, 1)
	go func() { done <- mgr.drainMissingChunks(b.ID, parsed, map[string]struct{}{}) }()

	deadline := time.Now().Add(3 * time.Second)
	for emb.callCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if emb.callCount() == 0 {
		unlock()
		t.Fatal("embedder was never called")
	}
	if _, err := store.UpdateBatch(b.ID, func(cur *Job) error {
		cur.Status = StatusCancelling
		return nil
	}); err != nil {
		unlock()
		t.Fatalf("mark batch cancelling: %v", err)
	}
	unlock()

	select {
	case ok := <-done:
		if ok {
			t.Fatal("drainMissingChunks succeeded after batch moved to cancelling")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("drainMissingChunks did not stop after cancellation")
	}
	if digests, err := store.LoadVectorDigests(b.ID); err != nil || len(digests) != 0 {
		t.Fatalf("cancelling batch wrote %d WAL records (err=%v), want none", len(digests), err)
	}
	cur, err := store.GetBatch(b.ID)
	if err != nil || cur.Status != StatusCancelled {
		t.Fatalf("batch status = %v (err=%v), want cancelled", cur.Status, err)
	}
}

func TestIngestSpoolStripsBase64NewlinesBeforeReservation(t *testing.T) {
	store := mustNewTestStore(t, t.TempDir(), time.Now())
	emb := newDeterministicEmbedder()
	digest := fmt.Sprintf("%064x", 1)
	wrapped := embed.EncodeEmbedding(emb.vectorFor("newline-item"), embed.EncodingFormatBase64) +
		"\r\n" + strings.Repeat("\n", 5998)

	var payload bytes.Buffer
	if err := json.NewEncoder(&payload).Encode(IngestLine{Type: MissRecordMiss, Digest: digest, Embedding: wrapped}); err != nil {
		t.Fatalf("encode ingest line: %v", err)
	}
	spool, err := newIngestSpool(store)
	if err != nil {
		t.Fatalf("newIngestSpool: %v", err)
	}
	defer spool.cleanup()
	if _, err := decodeIngestToSpool(bytes.NewReader(payload.Bytes()), map[string]string{digest: "newline-item"}, spool); err != nil {
		t.Fatalf("decodeIngestToSpool: %v", err)
	}
	if spool.n != 1 {
		t.Fatalf("spooled records = %d, want 1", spool.n)
	}
	dec, err := spool.rewind()
	if err != nil {
		t.Fatalf("rewind spool: %v", err)
	}
	info, err := os.Stat(spool.f.Name())
	if err != nil {
		t.Fatalf("stat spool: %v", err)
	}
	if info.Size() > spool.reserved {
		t.Fatalf("spool file %d bytes exceeds %d-byte quota reservation", info.Size(), spool.reserved)
	}
	var got VectorCheckpoint
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("decode spooled record: %v", err)
	}
	if strings.ContainsAny(got.Embedding, "\r\n") {
		t.Fatal("spooled embedding still contains CR/LF")
	}
	if _, err := DecodeBase64Vector(got.Embedding); err != nil {
		t.Fatalf("spooled embedding no longer decodes: %v", err)
	}
}

func TestManagerIngestRejectsConflictingDuplicateDigest(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "dup-conflict.jsonl",
		`{"custom_id":"d0","method":"POST","url":"/v1/embeddings","body":{"input":"dup-item-0"}}`+"\n"+
			`{"custom_id":"d1","method":"POST","url":"/v1/embeddings","body":{"input":"dup-item-1"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	if len(misses) != 2 {
		t.Fatalf("misses = %d, want 2", len(misses))
	}

	baseUsed := store.UsedStorageBytes()
	payload := buildIngestPayload(emb, canaries, misses, false)
	// Append a conflicting second vector for misses[0].Digest instead of an identical duplicate.
	var conflict bytes.Buffer
	err := json.NewEncoder(&conflict).Encode(IngestLine{
		Type:      MissRecordMiss,
		Digest:    misses[0].Digest,
		Embedding: embed.EncodeEmbedding(emb.vectorFor("different-vector-for-same-digest"), embed.EncodingFormatBase64),
	})
	if err != nil {
		t.Fatalf("encode conflicting duplicate line: %v", err)
	}
	payload.Write(conflict.Bytes())

	_, err = mgr.IngestVectors(context.Background(), b.ID, payload)
	if !errors.Is(err, ErrInvalidBatchFile) {
		t.Fatalf("conflicting duplicate ingest err = %v, want ErrInvalidBatchFile", err)
	}
	if !strings.Contains(err.Error(), "conflicting duplicate") {
		t.Fatalf("conflicting duplicate ingest err = %v, want conflicting duplicate message", err)
	}
	digests, err := store.LoadVectorDigests(b.ID)
	if err != nil || len(digests) != 0 {
		t.Fatalf("conflicting duplicate ingest wrote %d WAL records (err=%v), want none", len(digests), err)
	}
	if got := store.UsedStorageBytes(); got != baseUsed {
		t.Fatalf("UsedStorageBytes after rejected ingest = %d, want %d", got, baseUsed)
	}
	assertNoIngestSpoolFiles(t, store)
}

func TestManagerLazyWALMaterializationAcrossWindowsWithoutCache(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	// Nil cache forces MaterializeOutputBatched to resolve all vectors lazily from
	// the WAL across multiple <=128-digest windows without retaining a full map.
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, func() int { return 8 }, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	var input strings.Builder
	const totalLines = 300
	for i := range totalLines {
		fmt.Fprintf(&input, `{"custom_id":"w%d","method":"POST","url":"/v1/embeddings","body":{"input":"lazy-item-%d","dimensions":512,"encoding_format":"base64"}}`+"\n", i, i)
	}
	b := mustUploadAndCreate(t, mgr, "lazy150.jsonl", input.String(), &FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	if len(misses) != totalLines {
		t.Fatalf("misses = %d, want %d", len(misses), totalLines)
	}

	// Partial chunk 1 (150 misses, more than one replay window) -> stays
	// in_progress without loading prior vectors.
	s1, err := mgr.IngestVectors(context.Background(), b.ID, buildIngestPayload(emb, canaries, misses[:150], false))
	if err != nil || s1.Status != StatusInProgress || s1.RemainingMisses != 150 {
		t.Fatalf("partial ingest 1 err=%v summary=%+v", err, s1)
	}
	// Partial chunk 2 (remaining 150 misses) -> completes via batched lazy WAL reader.
	s2, err := mgr.IngestVectors(context.Background(), b.ID, buildIngestPayload(emb, canaries, misses[150:], false))
	if err != nil || s2.Status != StatusCompleted || s2.RemainingMisses != 0 || s2.OutputFileID == "" {
		t.Fatalf("final ingest err=%v summary=%+v", err, s2)
	}

	records := readOutputRecords(t, store, s2.OutputFileID)
	if len(records) != totalLines {
		t.Fatalf("output records = %d, want %d", len(records), totalLines)
	}
	assertBoundaryOutputRecords(t, emb, records, []int{0, ingestWindowSize - 1, ingestWindowSize, 149, 150, totalLines - 1})
}

func assertBoundaryOutputRecords(t *testing.T, emb *deterministicEmbedder, records []outputRecord, indices []int) {
	t.Helper()
	for _, idx := range indices {
		rec := records[idx]
		wantID := fmt.Sprintf("w%d", idx)
		if rec.CustomID != wantID || rec.Response == nil || len(rec.Response.Body.Data) != 1 {
			t.Fatalf("record[%d] = %+v, want custom_id=%q with 1 embedding", idx, rec, wantID)
		}
		item := rec.Response.Body.Data[0]
		wantB64 := embed.EncodeEmbedding(emb.vectorFor(fmt.Sprintf("lazy-item-%d", idx))[:512], embed.EncodingFormatBase64)
		if item.Dimensions != 512 || item.Embedding != wantB64 {
			t.Fatalf("record[%d] dim=%d embedding mismatch across window boundary", idx, item.Dimensions)
		}
	}
}

func TestManagerLocalBatchRecoversFromMidRunCacheEviction(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	local := cache.NewLocalCacheWithBudget(1000, 16<<20, time.Minute)
	defer func() { _ = local.Close() }()
	tiered := cache.NewTieredCache(local, nil, time.Minute)
	// Pre-populate "cached-hit" in L1 so loadKnownDigests sees it as a hit at pass 0,
	// then flush L1 as soon as the worker embeds "cold-miss" (simulating 30s L1 TTL
	// expiry during a long local CPU run).
	tiered.SetMany(context.Background(), []string{"cached-hit"}, CanonicalDim, [][]float32{emb.vectorFor("cached-hit")})

	evictedOnce := atomic.Bool{}
	evictingEmb := &evictingTestEmbedder{
		base: emb,
		onEmbed: func() {
			if evictedOnce.CompareAndSwap(false, true) {
				local.Flush(context.Background())
			}
		},
	}

	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, evictingEmb, tiered, nil, func() int { return 4 }, nil, MetricsHooks{})
	mgr.Start()
	defer func() { _ = mgr.Close() }()

	input := `{"custom_id":"e1","method":"POST","url":"/v1/embeddings","body":{"input":"cached-hit"}}` + "\n" +
		`{"custom_id":"e2","method":"POST","url":"/v1/embeddings","body":{"input":"cold-miss"}}` + "\n"
	b := mustUploadAndCreate(t, mgr, "evict.jsonl", input, nil)
	got := waitForBatchComplete(t, store, b.ID)
	if got.RequestCounts.Completed != 2 || got.RequestCounts.Failed != 0 || got.ErrorFileID != "" {
		t.Fatalf("expected 2 completed / 0 failed after cache eviction recovery, got %+v", got)
	}
}

type evictingTestEmbedder struct {
	base    *deterministicEmbedder
	onEmbed func()
}

func (e *evictingTestEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	vecs, err := e.base.Embed(ctx, texts)
	if err == nil && e.onEmbed != nil {
		e.onEmbed()
	}
	return vecs, err
}

func nonCanonicalBase64Variant(t *testing.T, b64 string) string {
	t.Helper()
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	if !strings.HasSuffix(b64, "==") {
		t.Fatalf("expected base64 padded with ==: %q", b64)
	}
	idx := strings.LastIndexAny(b64, alphabet)
	if idx < 0 {
		t.Fatalf("no base64 data char in %q", b64)
	}
	pos := strings.IndexByte(alphabet, b64[idx])
	return b64[:idx] + string(alphabet[(pos+1)%64]) + b64[idx+1:]
}

func corruptGzipDeflateStream() []byte {
	return []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff}
}

func TestIngestScanClassifiesCorruptDeflateAsInvalidBatchFile(t *testing.T) {
	store := mustNewTestStore(t, t.TempDir(), time.Now())
	spool, err := newIngestSpool(store)
	if err != nil {
		t.Fatalf("newIngestSpool: %v", err)
	}
	defer spool.cleanup()

	gz, err := gzip.NewReader(bytes.NewReader(corruptGzipDeflateStream()))
	if err != nil {
		t.Fatalf("gzip.NewReader on valid header: %v", err)
	}
	defer func() { _ = gz.Close() }()
	_, err = decodeIngestToSpool(gz, map[string]string{}, spool)
	if !errors.Is(err, ErrInvalidBatchFile) {
		t.Fatalf("corrupt deflate ingest err = %v, want ErrInvalidBatchFile", err)
	}
	if !strings.Contains(err.Error(), "corrupt compressed stream") {
		t.Fatalf("corrupt deflate ingest err = %v, want corrupt compressed stream", err)
	}
}

func TestManagerIngestRejectsConflictingDuplicateCanary(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "canary-conflict.jsonl",
		`{"custom_id":"c0","method":"POST","url":"/v1/embeddings","body":{"input":"canary-conflict-item"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	if len(canaries) == 0 {
		t.Fatal("expected exported canaries")
	}
	baseUsed := store.UsedStorageBytes()

	payload := buildIngestPayload(emb, canaries, misses, false)
	var conflict bytes.Buffer
	if err := json.NewEncoder(&conflict).Encode(IngestLine{
		Type:      MissRecordCanary,
		Digest:    canaries[0].Digest,
		Embedding: embed.EncodeEmbedding(emb.vectorFor("conflicting-canary-vector"), embed.EncodingFormatBase64),
	}); err != nil {
		t.Fatalf("encode conflicting canary: %v", err)
	}
	payload.Write(conflict.Bytes())

	_, err := mgr.IngestVectors(context.Background(), b.ID, payload)
	if !errors.Is(err, ErrInvalidBatchFile) {
		t.Fatalf("conflicting canary ingest err = %v, want ErrInvalidBatchFile", err)
	}
	if !strings.Contains(err.Error(), "conflicting duplicate canary") {
		t.Fatalf("conflicting canary ingest err = %v, want conflicting duplicate canary", err)
	}
	digests, err := store.LoadVectorDigests(b.ID)
	if err != nil || len(digests) != 0 {
		t.Fatalf("conflicting canary wrote %d WAL records (err=%v), want none", len(digests), err)
	}
	if got := store.UsedStorageBytes(); got != baseUsed {
		t.Fatalf("UsedStorageBytes after rejected canary ingest = %d, want %d", got, baseUsed)
	}
	assertNoIngestSpoolFiles(t, store)
}

//nolint:gocyclo // end-to-end regression exercises chunk retry, dedup, and conflict paths.
func TestManagerIngestCrossChunkRetryDedupAndConflict(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "cross-chunk.jsonl",
		`{"custom_id":"x0","method":"POST","url":"/v1/embeddings","body":{"input":"cross-chunk-0"}}`+"\n"+
			`{"custom_id":"x1","method":"POST","url":"/v1/embeddings","body":{"input":"cross-chunk-1"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	if len(misses) != 2 {
		t.Fatalf("misses = %d, want 2", len(misses))
	}

	firstChunk := buildIngestPayload(emb, canaries, misses[:1], false)
	if s1, err := mgr.IngestVectors(context.Background(), b.ID, firstChunk); err != nil || s1.Status != StatusInProgress {
		t.Fatalf("chunk 1 err=%v summary=%+v", err, s1)
	}
	walSize1, err := store.VectorWALSize(b.ID)
	if err != nil || walSize1 <= 0 {
		t.Fatalf("VectorWALSize after chunk 1 = %d (err=%v)", walSize1, err)
	}

	// Retrying the identical chunk must succeed without appending duplicate WAL bytes
	// or inflating ingested vector counts.
	retrySummary, err := mgr.IngestVectors(context.Background(), b.ID, buildIngestPayload(emb, canaries, misses[:1], false))
	if err != nil || retrySummary.Status != StatusInProgress {
		t.Fatalf("retry chunk 1 err=%v summary=%+v", err, retrySummary)
	}
	if retrySummary.VectorsIngested != 0 {
		t.Fatalf("retrySummary.VectorsIngested = %d, want 0", retrySummary.VectorsIngested)
	}
	if curJob, err := store.GetBatch(b.ID); err != nil || curJob.FDEstimate == nil || curJob.FDEstimate.IngestedVectors != 1 {
		t.Fatalf("FDEstimate.IngestedVectors after retry = %+v (err=%v), want 1", curJob, err)
	}
	walSize2, err := store.VectorWALSize(b.ID)
	if err != nil || walSize2 != walSize1 {
		t.Fatalf("VectorWALSize after retry = %d (err=%v), want unchanged %d", walSize2, err, walSize1)
	}

	// A later chunk with a conflicting vector for an earlier digest must leave
	// the existing WAL untouched.
	beforeConflictUsed := store.UsedStorageBytes()
	conflictPayload := buildIngestPayload(emb, canaries, misses[1:], false)
	var conflict bytes.Buffer
	if err := json.NewEncoder(&conflict).Encode(IngestLine{
		Type:      MissRecordMiss,
		Digest:    misses[0].Digest,
		Embedding: embed.EncodeEmbedding(emb.vectorFor("conflicting-cross-chunk-vector"), embed.EncodingFormatBase64),
	}); err != nil {
		t.Fatalf("encode conflicting cross-chunk line: %v", err)
	}
	conflictPayload.Write(conflict.Bytes())

	_, err = mgr.IngestVectors(context.Background(), b.ID, conflictPayload)
	if !errors.Is(err, ErrInvalidBatchFile) {
		t.Fatalf("cross-chunk conflict err = %v, want ErrInvalidBatchFile", err)
	}
	if !strings.Contains(err.Error(), "conflicting duplicate embedding for digest") {
		t.Fatalf("cross-chunk conflict err = %v, want conflicting duplicate message", err)
	}
	walSizeAfterConflict, err := store.VectorWALSize(b.ID)
	if err != nil || walSizeAfterConflict != walSize1 {
		t.Fatalf("VectorWALSize after conflict = %d (err=%v), want %d", walSizeAfterConflict, err, walSize1)
	}
	digests, err := store.LoadVectorDigests(b.ID)
	if err != nil || len(digests) != 1 {
		t.Fatalf("WAL digests after conflict = %d (err=%v), want 1", len(digests), err)
	}
	if _, ok := digests[misses[0].Digest]; !ok {
		t.Fatalf("baseline digest %s missing after conflict", misses[0].Digest)
	}
	if got := store.UsedStorageBytes(); got != beforeConflictUsed {
		t.Fatalf("UsedStorageBytes after conflict = %d, want %d", got, beforeConflictUsed)
	}
	assertNoIngestSpoolFiles(t, store)
}

//nolint:gocyclo // regression exercises flush-before-conflict and rollback accounting paths.
func TestIngestReplayCrossChunkConflictRollsBackEarlierWindow(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	batchID, err := GenerateID(batchIDPrefix)
	if err != nil {
		t.Fatalf("GenerateID: %v", err)
	}
	if err := store.SaveBatch(&Job{
		ID: batchID, Object: ObjectBatch, Endpoint: EndpointEmbeddings,
		CompletionWindow: DefaultCompletionWindow, Status: StatusInProgress,
		CreatedAt: store.now().Unix(), ExpiresAt: store.now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}
	baselineDigest := fmt.Sprintf("%064x", 999999)
	baselineVec := emb.vectorFor("baseline-item")
	if err := store.AppendVectors(batchID, []VectorCheckpoint{{
		Digest:    baselineDigest,
		Embedding: embed.EncodeEmbedding(baselineVec, embed.EncodingFormatBase64),
	}}); err != nil {
		t.Fatalf("seed AppendVectors: %v", err)
	}
	baselineSize, err := store.VectorWALSize(batchID)
	if err != nil || baselineSize <= 0 {
		t.Fatalf("VectorWALSize baseline = %d (err=%v)", baselineSize, err)
	}
	baselineUsed := store.UsedStorageBytes()
	spool, err := newIngestSpool(store)
	if err != nil {
		t.Fatalf("newIngestSpool: %v", err)
	}
	defer spool.cleanup()
	for i := range ingestWindowSize {
		digest := fmt.Sprintf("%064x", i+1)
		rec := VectorCheckpoint{
			Digest:    digest,
			Embedding: embed.EncodeEmbedding(emb.vectorFor(fmt.Sprintf("new-item-%d", i)), embed.EncodingFormatBase64),
		}
		if err := spool.append(rec); err != nil {
			t.Fatalf("spool append %d: %v", i, err)
		}
	}
	conflictRec := VectorCheckpoint{
		Digest:    baselineDigest,
		Embedding: embed.EncodeEmbedding(emb.vectorFor("conflicting-baseline-item"), embed.EncodingFormatBase64),
	}
	if err := spool.append(conflictRec); err != nil {
		t.Fatalf("spool append conflict: %v", err)
	}

	appended, err := mgr.replayIngestSpool(context.Background(), batchID, map[string]string{}, spool, store.AppendVectors)
	if !errors.Is(err, ErrInvalidBatchFile) || appended != 0 {
		t.Fatalf("replay appended=%d err=%v, want 0 and ErrInvalidBatchFile", appended, err)
	}
	if !strings.Contains(err.Error(), "conflicting duplicate embedding for digest") {
		t.Fatalf("replay err = %v, want conflicting duplicate message", err)
	}
	afterSize, err := store.VectorWALSize(batchID)
	if err != nil || afterSize != baselineSize {
		t.Fatalf("VectorWALSize after conflict = %d (err=%v), want rolled back to %d", afterSize, err, baselineSize)
	}
	digests, err := store.LoadVectorDigests(batchID)
	if err != nil || len(digests) != 1 {
		t.Fatalf("WAL digests after conflict = %d (err=%v), want 1", len(digests), err)
	}
	if _, ok := digests[baselineDigest]; !ok {
		t.Fatalf("baseline digest %s missing after rollback", baselineDigest)
	}
	if got, want := store.UsedStorageBytes(), baselineUsed+spool.reserved; got != want {
		t.Fatalf("UsedStorageBytes after rollback = %d, want %d", got, want)
	}
	spool.cleanup()
	if got := store.UsedStorageBytes(); got != baselineUsed {
		t.Fatalf("UsedStorageBytes after spool cleanup = %d, want %d", got, baselineUsed)
	}
	reader, err := store.OpenVectorWALReader(batchID)
	if err != nil {
		t.Fatalf("OpenVectorWALReader: %v", err)
	}
	defer func() { _ = reader.Close() }()
	gotVec, ok := reader.Get(baselineDigest)
	if !ok || !slices.Equal(gotVec, baselineVec) {
		t.Fatalf("baseline vector changed after rollback (ok=%v)", ok)
	}
}

//nolint:gocyclo // table-driven terminal-state regression checks multiple fields per status.
func TestTerminalBatchesIgnoreLateCancelAndFailure(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store := mustNewTestStore(t, dir, now)
	emb := newDeterministicEmbedder()
	events := []string{}
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, emb, nil, nil, nil, nil, MetricsHooks{
		OnJobState: func(status string) { events = append(events, status) },
	})
	defer func() { _ = mgr.Close() }()

	for _, terminal := range []Status{StatusCompleted, StatusExpired} {
		t.Run(string(terminal), func(t *testing.T) {
			batchID, err := GenerateID(batchIDPrefix)
			if err != nil {
				t.Fatalf("GenerateID: %v", err)
			}
			if err := store.SaveBatch(&Job{
				ID: batchID, Object: ObjectBatch, Endpoint: EndpointEmbeddings,
				CompletionWindow: DefaultCompletionWindow, Status: StatusInProgress,
				CreatedAt: now.Unix(), ExpiresAt: now.Add(time.Hour).Unix(),
			}); err != nil {
				t.Fatalf("SaveBatch: %v", err)
			}
			vec := emb.vectorFor("terminal-wal")
			if err := store.AppendVectors(batchID, []VectorCheckpoint{{
				Digest:    "terminal-digest",
				Embedding: embed.EncodeEmbedding(vec, embed.EncodingFormatBase64),
			}}); err != nil {
				t.Fatalf("AppendVectors: %v", err)
			}
			if _, err := store.UpdateBatch(batchID, func(j *Job) error {
				j.Status = terminal
				if terminal == StatusCompleted {
					j.CompletedAt = now.Unix() - 5
				} else {
					j.ExpiredAt = now.Unix() - 5
				}
				return nil
			}); err != nil {
				t.Fatalf("mark terminal: %v", err)
			}
			before, err := store.GetBatch(batchID)
			if err != nil {
				t.Fatalf("GetBatch before: %v", err)
			}
			walSizeBefore, err := store.VectorWALSize(batchID)
			if err != nil {
				t.Fatalf("VectorWALSize before: %v", err)
			}
			usedBefore := store.UsedStorageBytes()
			eventsBefore := len(events)

			mgr.finalizeCancelled(batchID)
			mgr.failBatch(batchID, "late_error", "late failure")

			after, err := store.GetBatch(batchID)
			if err != nil {
				t.Fatalf("GetBatch after: %v", err)
			}
			if after.Status != terminal || after.Status != before.Status {
				t.Fatalf("status = %s, want unchanged %s", after.Status, terminal)
			}
			if after.CancelledAt != before.CancelledAt || after.FailedAt != before.FailedAt ||
				after.CompletedAt != before.CompletedAt || after.ExpiredAt != before.ExpiredAt {
				t.Fatalf("terminal timestamps mutated: before=%+v after=%+v", before, after)
			}
			if after.Errors != nil {
				t.Fatalf("late failure attached errors: %+v", after.Errors)
			}
			walSizeAfter, err := store.VectorWALSize(batchID)
			if err != nil || walSizeAfter != walSizeBefore {
				t.Fatalf("WAL size after = %d (err=%v), want unchanged %d", walSizeAfter, err, walSizeBefore)
			}
			digests, err := store.LoadVectorDigests(batchID)
			if err != nil || len(digests) != 1 {
				t.Fatalf("WAL digests after = %d (err=%v), want 1", len(digests), err)
			}
			if got := store.UsedStorageBytes(); got != usedBefore {
				t.Fatalf("UsedStorageBytes after = %d, want %d", got, usedBefore)
			}
			if len(events) != eventsBefore {
				t.Fatalf("job state metrics fired for terminal batch: %v", events)
			}
		})
	}
}

func TestManagerIngestAcceptsNonCanonicalBase64Duplicate(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "noncanonical.jsonl",
		`{"custom_id":"n0","method":"POST","url":"/v1/embeddings","body":{"input":"noncanonical-item"}}`+"\n"+
			`{"custom_id":"n1","method":"POST","url":"/v1/embeddings","body":{"input":"noncanonical-other"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	if len(misses) != 2 {
		t.Fatalf("misses = %d, want 2", len(misses))
	}

	canonical := embed.EncodeEmbedding(emb.vectorFor(misses[0].Text), embed.EncodingFormatBase64)
	nonCanonical := nonCanonicalBase64Variant(t, canonical)

	payload := buildIngestPayload(emb, canaries, misses[:1], false)
	var dupLine bytes.Buffer
	if err := json.NewEncoder(&dupLine).Encode(IngestLine{
		Type:      MissRecordMiss,
		Digest:    misses[0].Digest,
		Embedding: nonCanonical,
	}); err != nil {
		t.Fatalf("encode non-canonical duplicate: %v", err)
	}
	payload.Write(dupLine.Bytes())

	summary, err := mgr.IngestVectors(context.Background(), b.ID, payload)
	if err != nil || summary.Status != StatusInProgress || summary.RemainingMisses != 1 || !summary.Parity.Passed {
		t.Fatalf("non-canonical duplicate ingest err=%v summary=%+v", err, summary)
	}
	digests, err := store.LoadVectorDigests(b.ID)
	if err != nil || len(digests) != 1 {
		t.Fatalf("WAL digests = %d (err=%v), want 1", len(digests), err)
	}
	if _, ok := digests[misses[0].Digest]; !ok {
		t.Fatalf("WAL missing digest %s", misses[0].Digest)
	}
	assertNoIngestSpoolFiles(t, store)
}

func TestDecodeIngestToSpoolIgnoresUnknownCanaries(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	spool, err := newIngestSpool(store)
	if err != nil {
		t.Fatalf("newIngestSpool: %v", err)
	}
	defer spool.cleanup()

	emb := newDeterministicEmbedder()
	canaries := CanaryTexts()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// Conflicting embeddings for an unknown canary digest must be ignored before
	// seenCanaries is populated so unknown canaries cannot retain unbounded RAM.
	for _, seed := range []string{"unknown-canary-a", "unknown-canary-b"} {
		if err := enc.Encode(IngestLine{
			Type:      MissRecordCanary,
			Digest:    "unknown-canary-digest",
			Embedding: embed.EncodeEmbedding(emb.vectorFor(seed), embed.EncodingFormatBase64),
		}); err != nil {
			t.Fatalf("encode unknown canary: %v", err)
		}
	}
	for _, c := range canaries {
		if err := enc.Encode(IngestLine{
			Type:      MissRecordCanary,
			Digest:    c.Digest,
			Embedding: embed.EncodeEmbedding(emb.vectorFor(c.Text), embed.EncodingFormatBase64),
		}); err != nil {
			t.Fatalf("encode canary: %v", err)
		}
	}

	got, err := decodeIngestToSpool(&buf, map[string]string{}, spool)
	if err != nil {
		t.Fatalf("decodeIngestToSpool: %v", err)
	}
	if len(got) != len(canaries) {
		t.Fatalf("canaries = %d, want %d", len(got), len(canaries))
	}
	if _, found := got["unknown-canary-digest"]; found {
		t.Fatalf("unexpected unknown canary retained in result map")
	}
}

type tightQuotaRetryFixture struct {
	store             *Store
	emb               *deterministicEmbedder
	mgr               *Manager
	batchID           string
	canaries          []MissLine
	misses            []MissLine
	walSizeAfterFirst int64
	recEst            int64
}

func newTightQuotaRetryFixture(t *testing.T) *tightQuotaRetryFixture {
	t.Helper()
	dir := t.TempDir()
	store, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	t.Cleanup(func() { _ = mgr.Close() })

	b := mustUploadAndCreate(t, mgr, "retry-quota.jsonl",
		`{"custom_id":"r0","method":"POST","url":"/v1/embeddings","body":{"input":"retry-quota-0"}}`+"\n"+
			`{"custom_id":"r1","method":"POST","url":"/v1/embeddings","body":{"input":"retry-quota-1"}}`+"\n"+
			`{"custom_id":"r2","method":"POST","url":"/v1/embeddings","body":{"input":"retry-quota-2"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	if len(misses) != 3 {
		t.Fatalf("misses = %d, want 3", len(misses))
	}
	if _, err := mgr.IngestVectors(context.Background(), b.ID, buildIngestPayload(emb, canaries, misses[:1], false)); err != nil {
		t.Fatalf("first ingest: %v", err)
	}
	walSize, err := store.VectorWALSize(b.ID)
	if err != nil {
		t.Fatalf("VectorWALSize: %v", err)
	}
	recEst := vectorWALRecordSize(VectorCheckpoint{
		Digest:    misses[0].Digest,
		Embedding: embed.EncodeEmbedding(emb.vectorFor(misses[0].Text), embed.EncodingFormatBase64),
	})
	return &tightQuotaRetryFixture{
		store:             store,
		emb:               emb,
		mgr:               mgr,
		batchID:           b.ID,
		canaries:          canaries,
		misses:            misses,
		walSizeAfterFirst: walSize,
		recEst:            recEst,
	}
}

func (f *tightQuotaRetryFixture) setRemainingQuota(extra int64) {
	f.store.mu.Lock()
	f.store.maxStorageBytes = f.store.usedBytes + extra
	f.store.mu.Unlock()
}

func TestManagerIngestRetryUnderTightQuota(t *testing.T) {
	fx := newTightQuotaRetryFixture(t)
	// Room for spooling 1 record (+128B), strictly less than recEst left after spool.
	fx.setRemainingQuota(fx.recEst + 128)

	summary, err := fx.mgr.IngestVectors(context.Background(), fx.batchID, buildIngestPayload(fx.emb, fx.canaries, fx.misses[:1], false))
	if err != nil || summary.Status != StatusInProgress || summary.RemainingMisses != 2 || summary.VectorsIngested != 0 {
		t.Fatalf("identical retry under tight quota err=%v summary=%+v, want VectorsIngested=0", err, summary)
	}
	if gotSize, err := fx.store.VectorWALSize(fx.batchID); err != nil || gotSize != fx.walSizeAfterFirst {
		t.Fatalf("WAL size after identical retry = %d (err=%v), want %d", gotSize, err, fx.walSizeAfterFirst)
	}

	// Conflicting retry under the exact same tight quota must fail as ErrInvalidBatchFile.
	conflictEmb := newDeterministicEmbedder()
	conflictEmb.scale = 1.5
	conflictPayload := buildIngestPayload(fx.emb, fx.canaries, nil, false)
	if err := json.NewEncoder(conflictPayload).Encode(IngestLine{
		Type:      MissRecordMiss,
		Digest:    fx.misses[0].Digest,
		Embedding: embed.EncodeEmbedding(conflictEmb.vectorFor("conflict-other"), embed.EncodingFormatBase64),
	}); err != nil {
		t.Fatalf("encode conflicting retry: %v", err)
	}
	if _, err := fx.mgr.IngestVectors(context.Background(), fx.batchID, conflictPayload); !errors.Is(err, ErrInvalidBatchFile) {
		t.Fatalf("conflicting retry under tight quota err = %v, want ErrInvalidBatchFile", err)
	}
	assertNoIngestSpoolFiles(t, fx.store)
}

func TestManagerIngestPartialRetryUnderDeltaQuota(t *testing.T) {
	fx := newTightQuotaRetryFixture(t)
	// Allow spooling 2 records + appending 1 new record, strictly less than 2*recEst free after spool.
	fx.setRemainingQuota(3*fx.recEst + 64)

	summary, err := fx.mgr.IngestVectors(context.Background(), fx.batchID, buildIngestPayload(fx.emb, fx.canaries, fx.misses[:2], false))
	if err != nil || summary.Status != StatusInProgress || summary.RemainingMisses != 1 || summary.VectorsIngested != 1 {
		t.Fatalf("partial retry under delta quota err=%v summary=%+v, want VectorsIngested=1", err, summary)
	}
	if curJob, err := fx.store.GetBatch(fx.batchID); err != nil || curJob.FDEstimate == nil || curJob.FDEstimate.IngestedVectors != 2 {
		t.Fatalf("FDEstimate.IngestedVectors after partial retry = %+v (err=%v), want 2", curJob, err)
	}
	digests, err := fx.store.LoadVectorDigests(fx.batchID)
	if err != nil || len(digests) != 2 {
		t.Fatalf("WAL digests after partial retry = %d (err=%v), want 2", len(digests), err)
	}
	assertNoIngestSpoolFiles(t, fx.store)
}

func TestReplayIngestSpoolRollsBackOnContextCancel(t *testing.T) {
	cases := []struct {
		name  string
		total int
	}{
		{name: "multi_window", total: ingestWindowSize + 5},
		{name: "single_final_window", total: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertCancelledReplayRollsBack(t, tc.total)
		})
	}
}

func assertCancelledReplayRollsBack(t *testing.T, total int) {
	t.Helper()
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	// Nil cache explicitly verifies cancellation does not depend on cache writes.
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	var input strings.Builder
	for i := range total {
		fmt.Fprintf(&input, `{"custom_id":"c%d","method":"POST","url":"/v1/embeddings","body":{"input":"cancel-item-%d"}}`+"\n", i, i)
	}
	b := mustUploadAndCreate(t, mgr, "cancel-replay.jsonl", input.String(), &FDCreateOptions{ExecutionMode: ExecutionExternal})
	parsed, err := mgr.parseStoredInput(b.InputFileID)
	if err != nil {
		t.Fatalf("parseStoredInput: %v", err)
	}

	spool, err := newIngestSpool(store)
	if err != nil {
		t.Fatalf("newIngestSpool: %v", err)
	}
	defer spool.cleanup()
	for _, dig := range parsed.UniqueOrder {
		if err := spool.append(VectorCheckpoint{
			Digest:    dig,
			Embedding: embed.EncodeEmbedding(emb.vectorFor(parsed.UniqueTexts[dig]), embed.EncodingFormatBase64),
		}); err != nil {
			t.Fatalf("spool.append: %v", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	appendCalls := 0
	appended, err := mgr.replayIngestSpool(ctx, b.ID, parsed.UniqueTexts, spool, func(batchID string, records []VectorCheckpoint) error {
		appendCalls++
		if err := store.AppendVectors(batchID, records); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || appended != 0 {
		t.Fatalf("replayIngestSpool appended=%d err=%v, want 0 and context.Canceled", appended, err)
	}
	if appendCalls != 1 {
		t.Fatalf("appendCalls = %d, want 1 (replay must stop after cancellation)", appendCalls)
	}
	walSize, err := store.VectorWALSize(b.ID)
	if err != nil {
		t.Fatalf("VectorWALSize: %v", err)
	}
	if walSize != 0 {
		t.Fatalf("WAL size after cancelled replay = %d, want 0 (rolled back to baseline)", walSize)
	}
}

func TestIngestVectorsDoesNotHoldBatchLockDuringUpload(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "slow-upload.jsonl",
		`{"custom_id":"s0","method":"POST","url":"/v1/embeddings","body":{"input":"slow-upload-item"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	fullPayload := buildIngestPayload(emb, canaries, misses, false).Bytes()

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	readStarted := make(chan struct{})
	var once sync.Once
	signalingReader := readerFunc(func(p []byte) (int, error) {
		once.Do(func() { close(readStarted) })
		return pr.Read(p)
	})

	type ingestResult struct {
		summary *IngestSummary
		err     error
	}
	resCh := make(chan ingestResult, 1)
	go func() {
		s, err := mgr.IngestVectors(context.Background(), b.ID, signalingReader)
		resCh <- ingestResult{summary: s, err: err}
	}()

	<-readStarted
	// Per-batch lock must remain free while IngestVectors is blocked reading r.
	lockCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	unlock, err := mgr.lockBatch(lockCtx, b.ID)
	if err != nil {
		_ = pw.Close()
		t.Fatalf("lockBatch blocked during upload decode: %v", err)
	}
	unlock()

	if _, err := pw.Write(fullPayload); err != nil {
		t.Fatalf("pipe write: %v", err)
	}
	_ = pw.Close()

	res := <-resCh
	if res.err != nil || res.summary == nil || res.summary.Status != StatusCompleted {
		t.Fatalf("IngestVectors after unblocked upload err=%v summary=%+v", res.err, res.summary)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestManagerCloseDoesNotBlockOnContendedBatchLock(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, nil, nil, func() int { return 4 }, nil, MetricsHooks{})

	b := mustUploadAndCreate(t, mgr, "close-contended.jsonl",
		`{"custom_id":"k0","method":"POST","url":"/v1/embeddings","body":{"input":"close-contended-item"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionLocal})

	// Hold the batch lock to simulate an in-flight external WAL replay.
	unlock, err := mgr.lockBatch(context.Background(), b.ID)
	if err != nil {
		t.Fatalf("lockBatch: %v", err)
	}
	defer unlock()

	mgr.Start()
	deadline := time.Now().Add(3 * time.Second)
	for emb.callCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if emb.callCount() == 0 {
		t.Fatal("local worker never embedded a chunk before Close")
	}
	// Give the worker a moment to reach appendLocalCheckpoint's lockBatch wait.
	time.Sleep(50 * time.Millisecond)

	closed := make(chan error, 1)
	go func() { closed <- mgr.Close() }()

	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Manager.Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Manager.Close blocked on contended batch lock")
	}
}

func TestIngestVectorsCancelsWhileWaitingForBatchLock(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "cancel-lock-wait.jsonl",
		`{"custom_id":"w0","method":"POST","url":"/v1/embeddings","body":{"input":"cancel-lock-wait-item"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)

	unlock, err := mgr.lockBatch(context.Background(), b.ID)
	if err != nil {
		t.Fatalf("lockBatch: %v", err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err = mgr.IngestVectors(ctx, b.ID, buildIngestPayload(emb, canaries, misses, false))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("IngestVectors err = %v, want context.DeadlineExceeded", err)
	}
	assertNoIngestSpoolFiles(t, store)
}

func batchLockMapState(mgr *Manager, batchID string) (mapLen, refs int, exists bool) {
	mgr.batchLocksMu.Lock()
	defer mgr.batchLocksMu.Unlock()
	entry, ok := mgr.batchLocks[batchID]
	if !ok {
		return len(mgr.batchLocks), 0, false
	}
	return len(mgr.batchLocks), entry.refs, true
}

func assertBatchLockState(t *testing.T, mgr *Manager, batchID, label string, wantLen, wantRefs int, wantExists bool) {
	t.Helper()
	n, refs, exists := batchLockMapState(mgr, batchID)
	if n != wantLen || refs != wantRefs || exists != wantExists {
		t.Fatalf("%s: len=%d refs=%d exists=%v, want %d/%d/%v", label, n, refs, exists, wantLen, wantRefs, wantExists)
	}
}

func waitForBatchLockRefs(mgr *Manager, batchID string, wantRefs int, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, refs, _ := batchLockMapState(mgr, batchID); refs == wantRefs {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func assertLockBatchPreCanceledNoEntry(t *testing.T, mgr *Manager, batchID string) {
	t.Helper()
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := mgr.lockBatch(canceledCtx, batchID); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled lockBatch err = %v, want context.Canceled", err)
	}
	assertBatchLockState(t, mgr, batchID, "pre-canceled lockBatch mutated map", 0, 0, false)
}

func assertLockBatchWaiterAndCancelPrune(t *testing.T, mgr *Manager, batchID string) {
	t.Helper()
	unlock1, err := mgr.lockBatch(context.Background(), batchID)
	if err != nil {
		t.Fatalf("lockBatch 1: %v", err)
	}
	assertBatchLockState(t, mgr, batchID, "while held", 1, 1, true)

	// Start a waiter that will acquire after unlock1 releases.
	waiterAcquired := make(chan func(), 1)
	waiterErr := make(chan error, 1)
	go func() {
		u, err := mgr.lockBatch(context.Background(), batchID)
		if err != nil {
			waiterErr <- err
			return
		}
		waiterAcquired <- u
	}()

	waitForBatchLockRefs(mgr, batchID, 2, time.Second)
	assertBatchLockState(t, mgr, batchID, "with waiter", 1, 2, true)

	// A canceled waiter must decrement refs without leaking or breaking the other waiter.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelWait()
	if _, err := mgr.lockBatch(waitCtx, batchID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled waiter err = %v, want context.DeadlineExceeded", err)
	}
	assertBatchLockState(t, mgr, batchID, "after canceled waiter", 1, 2, true)

	// Release holder; waiter must acquire and map must still have 1 entry.
	unlock1()
	var unlock2 func()
	select {
	case err := <-waiterErr:
		t.Fatalf("waiter lockBatch: %v", err)
	case unlock2 = <-waiterAcquired:
	case <-time.After(time.Second):
		t.Fatal("waiter did not acquire after holder released")
	}
	assertBatchLockState(t, mgr, batchID, "while waiter holds", 1, 1, true)

	// Release last holder; entry must be pruned.
	unlock2()
	assertBatchLockState(t, mgr, batchID, "after final release", 0, 0, false)
}

func assertLockBatchRelockAfterPrune(t *testing.T, mgr *Manager, batchID string) {
	t.Helper()
	unlock3, err := mgr.lockBatch(context.Background(), batchID)
	if err != nil {
		t.Fatalf("re-lock after prune: %v", err)
	}
	assertBatchLockState(t, mgr, batchID, "while re-locked", 1, 1, true)
	unlock3()
	assertBatchLockState(t, mgr, batchID, "after re-lock release", 0, 0, false)
}

func TestLockBatchPrunesRefCountedEntries(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	const batchID = "batch_lock_prune"
	assertLockBatchPreCanceledNoEntry(t, mgr, batchID)
	assertLockBatchWaiterAndCancelPrune(t, mgr, batchID)
	assertLockBatchRelockAfterPrune(t, mgr, batchID)
}

func TestLockBatchMutualExclusionAndPruneUnderContention(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	const batchID = "batch_lock_race"
	var inCritical atomic.Int32
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := context.Background()
			var cancel context.CancelFunc
			if i%4 == 0 {
				ctx, cancel = context.WithTimeout(ctx, 5*time.Millisecond)
				defer cancel()
			}
			unlock, err := mgr.lockBatch(ctx, batchID)
			if err != nil {
				return
			}
			if inCritical.Add(1) != 1 {
				t.Errorf("mutual exclusion violated for batch %s", batchID)
			}
			time.Sleep(2 * time.Millisecond)
			inCritical.Add(-1)
			unlock()
		}(i)
	}
	wg.Wait()

	mgr.batchLocksMu.Lock()
	n := len(mgr.batchLocks)
	mgr.batchLocksMu.Unlock()
	if n != 0 {
		t.Fatalf("batchLocks retained %d entries after contention settled, want 0", n)
	}
}

func assertNoBatchMaterializeFiles(t *testing.T, store *Store) {
	t.Helper()
	entries, err := os.ReadDir(store.filesDir)
	if err != nil {
		t.Fatalf("ReadDir files dir: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.Contains(name, "batch-out") || strings.Contains(name, "batch-err") || strings.Contains(name, "_output.jsonl") || strings.Contains(name, "_errors.jsonl") {
			t.Fatalf("unexpected materialized/temp file left behind: %s", name)
		}
	}
}

func buildMultiWindowParsedBatch(t *testing.T, count int) *ParsedBatch {
	t.Helper()
	var buf strings.Builder
	for i := range count {
		fmt.Fprintf(&buf, `{"custom_id":"m%d","method":"POST","url":"/v1/embeddings","body":{"input":"mat-cancel-%d"}}`+"\n", i, i)
	}
	parsed, valErrs, err := ParseInputFile(strings.NewReader(buf.String()), count+1)
	if err != nil || len(valErrs) > 0 {
		t.Fatalf("ParseInputFile err=%v valErrs=%v", err, valErrs)
	}
	return parsed
}

func TestMaterializeOutputBatchedPreCanceled(t *testing.T) {
	store := mustNewTestStore(t, t.TempDir(), time.Now())
	parsed := buildMultiWindowParsedBatch(t, 3)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	resolveCalled := false
	outFile, errFile, _, _, err := MaterializeOutputBatched(ctx, store, "batch_precancel", parsed, func([]string) map[string][]float32 {
		resolveCalled = true
		return nil
	}, "m", time.Hour, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if resolveCalled || outFile != nil || errFile != nil {
		t.Fatalf("unexpected side effects: resolveCalled=%v out=%v err=%v", resolveCalled, outFile, errFile)
	}
	assertNoBatchMaterializeFiles(t, store)
}

func TestMaterializeOutputBatchedMidWindowCancel(t *testing.T) {
	store := mustNewTestStore(t, t.TempDir(), time.Now())
	emb := newDeterministicEmbedder()
	parsed := buildMultiWindowParsedBatch(t, defaultCacheLookupSize+10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	windows := 0
	resolveMany := func(digests []string) map[string][]float32 {
		windows++
		if windows == 2 {
			cancel()
			// Return empty map to prove ctx.Err() takes precedence over errMissingVector.
			return map[string][]float32{}
		}
		res := make(map[string][]float32, len(digests))
		for _, dig := range digests {
			res[dig] = emb.vectorFor(parsed.UniqueTexts[dig])
		}
		return res
	}
	outFile, errFile, _, _, err := MaterializeOutputBatched(ctx, store, "batch_midcancel", parsed, resolveMany, "m", time.Hour, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled (not errMissingVector)", err)
	}
	if windows != 2 || outFile != nil || errFile != nil {
		t.Fatalf("windows=%d out=%v err=%v, want 2/nil/nil", windows, outFile, errFile)
	}
	assertNoBatchMaterializeFiles(t, store)
}

type blockingValkeyServer struct {
	addr        string
	mgetEntered chan struct{}
	release     chan struct{}
	blockOnMGet atomic.Int32
	mgetCalls   atomic.Int32
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func startBlockingValkeyServer(t *testing.T, blockAtCall int32) *blockingValkeyServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake valkey: %v", err)
	}
	s := &blockingValkeyServer{
		addr:        ln.Addr().String(),
		mgetEntered: make(chan struct{}),
		release:     make(chan struct{}),
	}
	s.blockOnMGet.Store(blockAtCall)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serveConn(conn)
		}
	}()
	t.Cleanup(func() {
		s.unblock()
		_ = ln.Close()
	})
	return s
}

func (s *blockingValkeyServer) unblock() {
	s.releaseOnce.Do(func() { close(s.release) })
}

func (s *blockingValkeyServer) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	for {
		args, err := readRESPArray(br)
		if err != nil || len(args) == 0 {
			return
		}
		if err := s.handleCommand(conn, args); err != nil {
			return
		}
	}
}

func (s *blockingValkeyServer) handleCommand(conn net.Conn, args []string) error {
	switch strings.ToUpper(args[0]) {
	case "HELLO":
		_, err := io.WriteString(conn, "-ERR unknown command 'HELLO'\r\n")
		return err
	case "PING":
		_, err := io.WriteString(conn, "+PONG\r\n")
		return err
	case "MGET":
		if s.mgetCalls.Add(1) == s.blockOnMGet.Load() {
			s.enteredOnce.Do(func() { close(s.mgetEntered) })
			<-s.release
		}
		var b strings.Builder
		fmt.Fprintf(&b, "*%d\r\n", len(args)-1)
		for range len(args) - 1 {
			b.WriteString("$-1\r\n")
		}
		_, err := io.WriteString(conn, b.String())
		return err
	default:
		_, err := io.WriteString(conn, "+OK\r\n")
		return err
	}
}

func readRESPArray(br *bufio.Reader) ([]string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("invalid RESP array header %q", line)
	}
	args := make([]string, n)
	for i := range n {
		hdr, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("invalid RESP bulk header %q", hdr)
		}
		sz, err := strconv.Atoi(hdr[1:])
		if err != nil || sz < 0 {
			return nil, fmt.Errorf("invalid RESP bulk len %q", hdr)
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:sz])
	}
	return args, nil
}

func newBlockingTieredCache(t *testing.T, addr string) *cache.TieredCache {
	t.Helper()
	local := cache.NewLocalCacheWithBudget(1000, 16<<20, time.Minute)
	vc := cache.NewValkeyCache(addr, "test:", 2)
	t.Cleanup(func() { _ = vc.Close() })
	return cache.NewTieredCache(local, vc, time.Minute)
}

func seedBatchWALForAllParsed(t *testing.T, store *Store, emb *deterministicEmbedder, batchID string, parsed *ParsedBatch) int64 {
	t.Helper()
	recs := make([]VectorCheckpoint, len(parsed.UniqueOrder))
	for i, dig := range parsed.UniqueOrder {
		recs[i] = VectorCheckpoint{
			Digest:    dig,
			Embedding: embed.EncodeEmbedding(emb.vectorFor(parsed.UniqueTexts[dig]), embed.EncodingFormatBase64),
		}
	}
	if err := store.AppendVectors(batchID, recs); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	walSize, err := store.VectorWALSize(batchID)
	if err != nil || walSize <= 0 {
		t.Fatalf("VectorWALSize = %d (err=%v)", walSize, err)
	}
	return walSize
}

func TestManagerCloseDuringCompleteLazyPreservesWAL(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	// Keep MGET unblocked during CreateBatch setup; arm right before tryCompleteLocalBatch.
	srv := startBlockingValkeyServer(t, 0)
	tiered := newBlockingTieredCache(t, srv.addr)
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, tiered, nil, nil, nil, MetricsHooks{})

	b := mustUploadAndCreate(t, mgr, "close-mat.jsonl",
		`{"custom_id":"w0","method":"POST","url":"/v1/embeddings","body":{"input":"close-mat-0"}}`+"\n"+
			`{"custom_id":"w1","method":"POST","url":"/v1/embeddings","body":{"input":"close-mat-1"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	parsed, err := mgr.parseStoredInput(b.InputFileID)
	if err != nil {
		t.Fatalf("parseStoredInput: %v", err)
	}
	walSizeBefore := seedBatchWALForAllParsed(t, store, emb, b.ID, parsed)

	srv.blockOnMGet.Store(srv.mgetCalls.Load() + 1)
	type result struct{ done, retry bool }
	resCh := make(chan result, 1)
	go func() {
		done, retry := mgr.tryCompleteLocalBatch(b, parsed)
		resCh <- result{done: done, retry: retry}
	}()

	// Block until completeLazy -> MaterializeOutputBatched -> Valkey GetMany is active.
	select {
	case <-srv.mgetEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("completeLazy never entered MaterializeOutputBatched cache lookup")
	}
	assertBatchLockState(t, mgr, b.ID, "batch lock must be held during completeLazy", 1, 1, true)

	if err := mgr.Close(); err != nil {
		t.Fatalf("Manager.Close: %v", err)
	}
	srv.unblock()

	res := <-resCh
	if !res.done || res.retry {
		t.Fatalf("tryCompleteLocalBatch = (done=%v, retry=%v), want (true, false)", res.done, res.retry)
	}
	after, err := store.GetBatch(b.ID)
	if err != nil || after.Status != StatusInProgress {
		t.Fatalf("batch after shutdown cancel = %+v (err=%v), want StatusInProgress", after, err)
	}
	walSizeAfter, err := store.VectorWALSize(b.ID)
	if err != nil || walSizeAfter != walSizeBefore {
		t.Fatalf("VectorWALSize after = %d (err=%v), want unchanged %d", walSizeAfter, err, walSizeBefore)
	}
	assertNoBatchMaterializeFiles(t, store)
}

func TestFinalizeIngestProgressCancellationPreservesIngestedCount(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	// Keep MGET unblocked during setup; arm on the 2nd MGET after arming
	// (#1 is loadKnownDigests, #2 is completeLazy -> MaterializeOutputBatched).
	srv := startBlockingValkeyServer(t, 0)
	tiered := newBlockingTieredCache(t, srv.addr)
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, emb, tiered, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "fin-cancel.jsonl",
		`{"custom_id":"f0","method":"POST","url":"/v1/embeddings","body":{"input":"fin-cancel-0"}}`+"\n"+
			`{"custom_id":"f1","method":"POST","url":"/v1/embeddings","body":{"input":"fin-cancel-1"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	parsed, err := mgr.parseStoredInput(b.InputFileID)
	if err != nil {
		t.Fatalf("parseStoredInput: %v", err)
	}
	seedBatchWALForAllParsed(t, store, emb, b.ID, parsed)
	if _, err := store.UpdateBatch(b.ID, func(cur *Job) error {
		cur.FDEstimate.IngestedVectors = 1
		return nil
	}); err != nil {
		t.Fatalf("seed IngestedVectors: %v", err)
	}
	cur, err := store.GetBatch(b.ID)
	if err != nil {
		t.Fatalf("GetBatch: %v", err)
	}

	srv.blockOnMGet.Store(srv.mgetCalls.Load() + 2)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.finalizeIngestProgress(ctx, cur, parsed, ParityReport{Passed: true}, 1)
		errCh <- err
	}()

	select {
	case <-srv.mgetEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("finalizeIngestProgress never entered completeLazy materialization lookup")
	}
	cancel()
	srv.unblock()

	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("finalizeIngestProgress err = %v, want context.Canceled", err)
	}
	mid, err := store.GetBatch(b.ID)
	if err != nil || mid.Status != StatusInProgress || mid.FDEstimate.IngestedVectors != 2 {
		t.Fatalf("batch after canceled finalize = %+v (err=%v), want in_progress with IngestedVectors=2", mid, err)
	}
	assertNoBatchMaterializeFiles(t, store)

	// Retrying the same payload sees zero newly appended WAL records and completes
	// with the exact persisted count (2, neither 1 nor 3).
	retry, err := mgr.IngestVectors(context.Background(), b.ID, buildIngestPayload(emb, canaries, misses, false))
	if err != nil || retry.Status != StatusCompleted || retry.VectorsIngested != 0 {
		t.Fatalf("retry ingest err=%v summary=%+v, want completed with VectorsIngested=0", err, retry)
	}
	done, err := store.GetBatch(b.ID)
	if err != nil || done.FDEstimate.IngestedVectors != 2 {
		t.Fatalf("final IngestedVectors = %+v (err=%v), want 2", done, err)
	}
}

func TestManagerCreateBatchTTLValidation(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Unix(1_700_000_000, 0))
	mgr := NewManager(Config{
		StorageDir:         dir,
		ModelID:            "m",
		Retention:          2 * time.Hour,
		LocalWorkerEnabled: false,
	}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()
	mgr.now = func() time.Time { return time.Unix(1_700_000_000, 0) }

	input := `{"custom_id":"r1","method":"POST","url":"/v1/embeddings","body":{"input":"ttl-test"}}` + "\n"
	f, err := mgr.UploadFile("ttl.jsonl", FilePurposeBatch, strings.NewReader(input))
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}

	for _, tc := range []struct {
		name    string
		opts    *FDCreateOptions
		wantTTL int64
	}{
		{"omitted", nil, int64((2 * time.Hour).Seconds())},
		{"zero", &FDCreateOptions{ExecutionMode: ExecutionExternal, OutputTTLSec: 0}, int64((2 * time.Hour).Seconds())},
		{"explicit", &FDCreateOptions{ExecutionMode: ExecutionExternal, OutputTTLSec: 3600}, 3600},
		{"boundary_30d", &FDCreateOptions{ExecutionMode: ExecutionExternal, OutputTTLSec: maxOutputTTLSeconds}, maxOutputTTLSeconds},
	} {
		job, err := mgr.CreateBatch(context.Background(), CreateBatchRequest{
			InputFileID: f.ID,
			Endpoint:    EndpointEmbeddings,
			FDOptions:   tc.opts,
		})
		if err != nil {
			t.Fatalf("%s: CreateBatch err=%v", tc.name, err)
		}
		if got := job.ExpiresAt - job.CreatedAt; got != tc.wantTTL {
			t.Fatalf("%s: TTL=%d, want %d", tc.name, got, tc.wantTTL)
		}
	}

	beforeCount := len(store.ListBatches())
	for _, bad := range []int64{-1, maxOutputTTLSeconds + 1, math.MaxInt64} {
		_, err := mgr.CreateBatch(context.Background(), CreateBatchRequest{
			InputFileID: f.ID,
			Endpoint:    EndpointEmbeddings,
			FDOptions:   &FDCreateOptions{ExecutionMode: ExecutionExternal, OutputTTLSec: bad},
		})
		if !errors.Is(err, ErrInvalidBatchFile) {
			t.Fatalf("output_ttl_seconds=%d: err=%v, want ErrInvalidBatchFile", bad, err)
		}
	}
	if afterCount := len(store.ListBatches()); afterCount != beforeCount {
		t.Fatalf("invalid TTL left batch records in store: got %d, want %d", afterCount, beforeCount)
	}
}

type canaryTestEmbedder struct {
	mu      sync.Mutex
	calls   atomic.Int32
	failErr error
	bias    float32
	entered chan struct{}
	once    sync.Once
	release chan struct{}
}

func (e *canaryTestEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	if e.entered != nil {
		e.once.Do(func() { close(e.entered) })
	}
	if e.release != nil {
		select {
		case <-e.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	e.mu.Lock()
	failErr := e.failErr
	bias := e.bias
	e.mu.Unlock()
	if failErr != nil {
		return nil, failErr
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		vec := make([]float32, CanonicalDim)
		vec[0] = bias + float32(i)*0.001
		out[i] = vec
	}
	return out, nil
}

type canaryResult struct {
	ref map[string][]float32
	err error
}

type doneProbeContext struct {
	context.Context
	done     chan struct{}
	doneOnce sync.Once
	called   chan struct{}
	callOnce sync.Once
	canceled atomic.Bool
}

func newDoneProbeContext() *doneProbeContext {
	return &doneProbeContext{
		Context: context.Background(),
		done:    make(chan struct{}),
		called:  make(chan struct{}),
	}
}

func (c *doneProbeContext) Done() <-chan struct{} {
	c.callOnce.Do(func() { close(c.called) })
	return c.done
}

func (c *doneProbeContext) Err() error {
	if c.canceled.Load() {
		return context.Canceled
	}
	return nil
}

func (c *doneProbeContext) cancel() {
	c.canceled.Store(true)
	c.doneOnce.Do(func() { close(c.done) })
}

func waitSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s timed out", label)
	}
}

func waitResult(t *testing.T, ch <-chan canaryResult, label string) canaryResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(3 * time.Second):
		t.Fatalf("%s timed out", label)
		return canaryResult{}
	}
}

func TestManagerCanaryReferenceCoalescesAndWaiterCancels(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := &canaryTestEmbedder{
		bias:    1.0,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	mgr := NewManager(Config{
		StorageDir: dir,
		ModelID:    "model-a",
	}, store, emb, nil, nil, func() int { return defaultLocalBurstCap }, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	leaderCh := make(chan canaryResult, 1)
	go func() {
		ref, err := mgr.getCanaryReference(context.Background())
		leaderCh <- canaryResult{ref, err}
	}()

	waitSignal(t, emb.entered, "leader entering Embed")

	waiterCtx := newDoneProbeContext()
	waiterCh := make(chan canaryResult, 1)
	go func() {
		ref, err := mgr.getCanaryReference(waiterCtx)
		waiterCh <- canaryResult{ref, err}
	}()
	waitSignal(t, waiterCtx.called, "coalescing waiter reaching select")

	probeCtx := newDoneProbeContext()
	cancelCh := make(chan canaryResult, 1)
	go func() {
		ref, err := mgr.getCanaryReference(probeCtx)
		cancelCh <- canaryResult{ref, err}
	}()
	waitSignal(t, probeCtx.called, "canceled waiter reaching select")
	probeCtx.cancel()
	if res := waitResult(t, cancelCh, "canceled waiter"); !errors.Is(res.err, context.Canceled) {
		t.Fatalf("canceled waiter err=%v, want context.Canceled", res.err)
	}

	close(emb.release)

	leaderRes := waitResult(t, leaderCh, "leader")
	waiterRes := waitResult(t, waiterCh, "waiter")
	if leaderRes.err != nil || waiterRes.err != nil {
		t.Fatalf("leaderErr=%v waiterErr=%v", leaderRes.err, waiterRes.err)
	}
	if emb.calls.Load() != 1 {
		t.Fatalf("Embed calls=%d, want 1", emb.calls.Load())
	}
	sampleDigest := CanaryTexts()[0].Digest
	if leaderRes.ref[sampleDigest][0] != waiterRes.ref[sampleDigest][0] {
		t.Fatalf("mismatched coalesced refs: leader=%v waiter=%v", leaderRes.ref[sampleDigest][0], waiterRes.ref[sampleDigest][0])
	}
}

func TestManagerCanaryReferenceCanceledByClose(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := &canaryTestEmbedder{
		bias:    1.0,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	mgr := NewManager(Config{
		StorageDir: dir,
		ModelID:    "model-a",
	}, store, emb, nil, nil, func() int { return defaultLocalBurstCap }, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	resCh := make(chan canaryResult, 1)
	go func() {
		ref, err := mgr.getCanaryReference(context.Background())
		resCh <- canaryResult{ref, err}
	}()

	waitSignal(t, emb.entered, "Embed entry")

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close err=%v", err)
	}
	if res := waitResult(t, resCh, "canary call canceled by Close"); !errors.Is(res.err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", res.err)
	}
	if mgr.cachedCanaryReference("model-a") != nil {
		t.Fatal("canceled canary computation must not be cached")
	}
}

func TestManagerCanaryReferenceRetriesFailureAndKeysByModel(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := &canaryTestEmbedder{
		failErr: errors.New("transient tei error"),
		bias:    1.0,
	}
	mgr := NewManager(Config{
		StorageDir: dir,
		ModelID:    "model-a",
	}, store, emb, nil, nil, func() int { return defaultLocalBurstCap }, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()

	if _, err := mgr.getCanaryReference(context.Background()); err == nil {
		t.Fatal("expected first call to fail")
	}
	if mgr.cachedCanaryReference("model-a") != nil {
		t.Fatal("failed computation must not be cached")
	}

	emb.mu.Lock()
	emb.failErr = nil
	emb.mu.Unlock()

	refA1, err := mgr.getCanaryReference(context.Background())
	if err != nil {
		t.Fatalf("retry call failed: %v", err)
	}
	refA2, err := mgr.getCanaryReference(context.Background())
	if err != nil {
		t.Fatalf("cached call failed: %v", err)
	}
	if emb.calls.Load() != 2 {
		t.Fatalf("Embed calls after retry+cache hit=%d, want 2", emb.calls.Load())
	}

	emb.mu.Lock()
	emb.bias = 2.0
	emb.mu.Unlock()
	mgr.cfg.ModelID = "model-b"

	refB, err := mgr.getCanaryReference(context.Background())
	if err != nil {
		t.Fatalf("model-b call failed: %v", err)
	}
	if emb.calls.Load() != 3 {
		t.Fatalf("Embed calls after model change=%d, want 3", emb.calls.Load())
	}
	sampleDigest := CanaryTexts()[0].Digest
	if refA1[sampleDigest][0] != refA2[sampleDigest][0] || refA1[sampleDigest][0] == refB[sampleDigest][0] {
		t.Fatalf("unexpected canary refs: A1=%v A2=%v B=%v", refA1[sampleDigest][0], refA2[sampleDigest][0], refB[sampleDigest][0])
	}
}

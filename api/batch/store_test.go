package batch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"fd-api/embed"
)

func TestStoreFileLifecycleAndSizeLimit(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, time.Hour)
	if err != nil {
		t.Fatalf("NewStore error: %v", err)
	}

	content := "{\"custom_id\":\"1\",\"method\":\"POST\",\"url\":\"/v1/embeddings\",\"body\":{\"input\":\"hello\"}}\n"
	meta, err := store.SaveFile("../evil/input.jsonl", FilePurposeBatch, strings.NewReader(content), 1024)
	if err != nil {
		t.Fatalf("SaveFile error: %v", err)
	}
	if !ValidateID(fileIDPrefix, meta.ID) {
		t.Fatalf("invalid file id %q", meta.ID)
	}
	if meta.Filename != "input.jsonl" {
		t.Fatalf("filename = %q, want input.jsonl", meta.Filename)
	}
	if meta.Bytes != int64(len(content)) {
		t.Fatalf("bytes = %d, want %d", meta.Bytes, len(content))
	}

	// Oversized upload must fail cleanly without leaving temp files behind.
	if _, err := store.SaveFile("big.jsonl", FilePurposeBatch, strings.NewReader(strings.Repeat("a", 64)), 32); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("oversized SaveFile err = %v, want ErrFileTooLarge", err)
	}

	// Re-open store from disk to verify restart persistence.
	reloaded, err := NewStore(dir, time.Hour)
	if err != nil {
		t.Fatalf("reload NewStore error: %v", err)
	}
	f, gotMeta, err := reloaded.OpenFile(meta.ID)
	if err != nil {
		t.Fatalf("OpenFile after reload error: %v", err)
	}
	defer func() { _ = f.Close() }()
	gotBytes, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll error: %v", err)
	}
	if string(gotBytes) != content || gotMeta.ID != meta.ID {
		t.Fatalf("reloaded content mismatch")
	}

	// Path traversal IDs must be rejected.
	if _, err := reloaded.GetFile("file_../../etc/passwd"); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("traversal GetFile err = %v, want ErrInvalidID", err)
	}
}

func mustNewTestStore(t *testing.T, dir string, now time.Time) *Store {
	t.Helper()
	store, err := NewStore(dir, time.Hour)
	if err != nil {
		t.Fatalf("NewStore error: %v", err)
	}
	store.now = func() time.Time { return now }
	return store
}

func TestStoreProtectsActiveBatchFilesAndRecoversVectorWAL(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store := mustNewTestStore(t, dir, now)

	fmeta, err := store.SaveFile("in.jsonl", FilePurposeBatch, strings.NewReader("{}\n"), 1024)
	if err != nil {
		t.Fatalf("SaveFile error: %v", err)
	}
	batchID, err := GenerateID(batchIDPrefix)
	if err != nil {
		t.Fatalf("GenerateID error: %v", err)
	}
	b := &Job{
		ID:               batchID,
		Object:           ObjectBatch,
		Endpoint:         EndpointEmbeddings,
		InputFileID:      fmeta.ID,
		CompletionWindow: DefaultCompletionWindow,
		Status:           StatusInProgress,
		CreatedAt:        now.Unix(),
		ExpiresAt:        now.Add(2 * time.Hour).Unix(),
	}
	if err := store.SaveBatch(b); err != nil {
		t.Fatalf("SaveBatch error: %v", err)
	}
	if err := store.DeleteFile(fmeta.ID); !errors.Is(err, ErrFileInUse) {
		t.Fatalf("DeleteFile active err = %v, want ErrFileInUse", err)
	}

	assertWALRecovery(t, store, dir, batchID)

	if expired, removed := store.SweepExpired(now.Add(90 * time.Minute)); expired != 0 || removed != 0 {
		t.Fatalf("SweepExpired while active = (%d, %d), want (0, 0)", expired, removed)
	}
	if expired, removed := store.SweepExpired(now.Add(3 * time.Hour)); expired != 1 || removed != 1 {
		t.Fatalf("SweepExpired after expiry = (%d, %d), want (1, 1)", expired, removed)
	}
	expiredBatch, err := store.GetBatch(batchID)
	if err != nil || expiredBatch.Status != StatusExpired {
		t.Fatalf("expired batch err=%v status=%v, want expired", err, expiredBatch)
	}
}

func assertWALRecovery(t *testing.T, store *Store, dir, batchID string) {
	t.Helper()
	emb := newDeterministicEmbedder()
	v1 := emb.vectorFor("wal-abc")
	v2 := emb.vectorFor("wal-def")
	v3 := emb.vectorFor("wal-ghi")
	v1Updated := emb.vectorFor("wal-abc-v2")

	if err := store.AppendVectors(batchID, []VectorCheckpoint{
		{Digest: "abc", Embedding: embed.EncodeEmbedding(v1, embed.EncodingFormatBase64)},
		{Digest: "def", Embedding: embed.EncodeEmbedding(v2, embed.EncodingFormatBase64)},
	}); err != nil {
		t.Fatalf("AppendVectors error: %v", err)
	}
	walPath := filepath.Join(dir, "batches", batchID+".vectors.jsonl")
	//nolint:gosec // G304: test appends torn tail to t.TempDir() WAL file
	walFile, err := os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, filePerm)
	if err != nil {
		t.Fatalf("open wal: %v", err)
	}
	_, _ = walFile.WriteString(`{"digest":"torn`)
	_ = walFile.Close()

	digests, err := store.LoadVectorDigests(batchID)
	if err != nil {
		t.Fatalf("LoadVectorDigests error: %v", err)
	}
	if _, ok1 := digests["abc"]; !ok1 || len(digests) != 2 {
		t.Fatalf("loaded digests = %#v, want 2 intact records (abc, def)", digests)
	}

	// Appending after a torn tail without trailing newline must not corrupt the next record;
	// overwriting "abc" verifies last-write-wins in OpenVectorWALReader.
	if err := store.AppendVectors(batchID, []VectorCheckpoint{
		{Digest: "ghi", Embedding: embed.EncodeEmbedding(v3, embed.EncodingFormatBase64)},
		{Digest: "abc", Embedding: embed.EncodeEmbedding(v1Updated, embed.EncodingFormatBase64)},
	}); err != nil {
		t.Fatalf("AppendVectors after torn tail: %v", err)
	}
	digestsAfter, err := store.LoadVectorDigests(batchID)
	if err != nil {
		t.Fatalf("LoadVectorDigests after re-append: %v", err)
	}
	if _, ok := digestsAfter["ghi"]; !ok || len(digestsAfter) != 3 {
		t.Fatalf("loaded digests after torn-tail append = %#v, want 3 intact records including ghi", digestsAfter)
	}

	reader, err := store.OpenVectorWALReader(batchID)
	if err != nil {
		t.Fatalf("OpenVectorWALReader error: %v", err)
	}
	defer func() { _ = reader.Close() }()
	gotAbc, okAbc := reader.Get("abc")
	gotGhi, okGhi := reader.Get("ghi")
	if !okAbc || gotAbc[0] != v1Updated[0] || !okGhi || gotGhi[0] != v3[0] {
		t.Fatalf("OpenVectorWALReader torn-tail recovery failed: okAbc=%v okGhi=%v", okAbc, okGhi)
	}
}

func TestStoreStorageQuotaAccountingAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStoreWithQuota(dir, time.Hour, 256)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	if store.MaxStorageBytes() != 256 {
		t.Fatalf("MaxStorageBytes = %d, want 256", store.MaxStorageBytes())
	}

	f1, err := store.SaveFile("one.jsonl", FilePurposeBatch, strings.NewReader(strings.Repeat("a", 150)), 200)
	if err != nil {
		t.Fatalf("SaveFile 1: %v", err)
	}
	if store.UsedStorageBytes() != 150 {
		t.Fatalf("UsedStorageBytes = %d, want 150", store.UsedStorageBytes())
	}
	if _, err := store.SaveFile("two.jsonl", FilePurposeBatch, strings.NewReader(strings.Repeat("b", 120)), 200); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("quota overflow SaveFile err = %v, want ErrStorageQuotaExceeded", err)
	}

	// Reloading store preserves exact file byte accounting.
	reloaded, err := NewStoreWithQuota(dir, time.Hour, 256)
	if err != nil {
		t.Fatalf("reload NewStoreWithQuota: %v", err)
	}
	if reloaded.UsedStorageBytes() != 150 {
		t.Fatalf("reloaded UsedStorageBytes = %d, want 150", reloaded.UsedStorageBytes())
	}
	if err := reloaded.DeleteFile(f1.ID); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if reloaded.UsedStorageBytes() != 0 {
		t.Fatalf("UsedStorageBytes after delete = %d, want 0", reloaded.UsedStorageBytes())
	}

	// Concurrent uploads racing against a 200-byte quota must never exceed MaxStorageBytes.
	raceStore, err := NewStoreWithQuota(t.TempDir(), time.Hour, 200)
	if err != nil {
		t.Fatalf("raceStore: %v", err)
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = raceStore.SaveFile("c.jsonl", FilePurposeBatch, strings.NewReader(strings.Repeat("x", 80)), 200)
		}()
	}
	wg.Wait()
	if got := raceStore.UsedStorageBytes(); got > 200 || got == 0 {
		t.Fatalf("concurrent UsedStorageBytes = %d, want (0, 200]", got)
	}
}

//nolint:gocyclo // sequential quota/reload/sweep scenario exercises WAL accounting and terminal rejection paths.
func TestStoreWALQuotaReloadSweepAndTerminalReject(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	walStore, err := NewStoreWithQuota(dir, time.Hour, 10000)
	if err != nil {
		t.Fatalf("NewStoreWithQuota walStore: %v", err)
	}
	walStore.now = func() time.Time { return now }

	batchID, _ := GenerateID(batchIDPrefix)
	if err := walStore.SaveBatch(&Job{
		ID: batchID, Object: ObjectBatch, Endpoint: EndpointEmbeddings,
		Status: StatusInProgress, CreatedAt: now.Unix(), ExpiresAt: now.Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}

	emb := newDeterministicEmbedder()
	vec1 := emb.vectorFor("wal-lazy-1")
	enc1 := embed.EncodeEmbedding(vec1, embed.EncodingFormatBase64)
	enc2 := embed.EncodeEmbedding(emb.vectorFor("wal-lazy-2"), embed.EncodingFormatBase64)
	if err := walStore.AppendVectors(batchID, []VectorCheckpoint{{Digest: "d1", Embedding: enc1}}); err != nil {
		t.Fatalf("AppendVectors 1: %v", err)
	}
	walUsed := walStore.UsedStorageBytes()
	if walUsed <= 0 {
		t.Fatalf("expected positive WAL usage, got %d", walUsed)
	}
	if err := walStore.AppendVectors(batchID, []VectorCheckpoint{{Digest: "d2", Embedding: enc2}}); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("WAL quota overflow err = %v, want ErrStorageQuotaExceeded", err)
	}

	// Reload preserves WAL and batch metadata byte usage and lazy reader decodes d1 cleanly.
	reloaded, err := NewStoreWithQuota(dir, time.Hour, 10000)
	if err != nil {
		t.Fatalf("reload walStore: %v", err)
	}
	if got := reloaded.UsedStorageBytes(); got != walUsed {
		t.Fatalf("reloaded UsedStorageBytes = %d, want %d", got, walUsed)
	}
	reader, err := reloaded.OpenVectorWALReader(batchID)
	if err != nil {
		t.Fatalf("OpenVectorWALReader: %v", err)
	}
	got, ok := reader.Get("d1")
	if !ok || len(got) != CanonicalDim || got[0] != vec1[0] {
		t.Fatalf("reader.Get(d1) ok=%v len=%d, want canonical vector", ok, len(got))
	}
	_ = reader.Close()

	// SweepExpired marks batch expired, deletes WAL, and reclaims WAL bytes;
	// expired batch metadata stays charged inside the retention grace window.
	if expired, _ := reloaded.SweepExpired(now.Add(2 * time.Hour)); expired != 1 {
		t.Fatalf("SweepExpired = %d, want 1", expired)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "batches", batchID+".vectors.jsonl")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("WAL stat after SweepExpired err = %v, want os.ErrNotExist", statErr)
	}
	expiredMetaBytes := batchMetadataFileSize(t, reloaded, batchID)
	if expiredMetaBytes <= 0 {
		t.Fatalf("expired batch metadata size = %d, want > 0", expiredMetaBytes)
	}
	if got := reloaded.UsedStorageBytes(); got != expiredMetaBytes {
		t.Fatalf("UsedStorageBytes after SweepExpired = %d, want metadata size %d", got, expiredMetaBytes)
	}
	// AppendVectors on a terminal batch must fail with ErrInvalidState.
	if err := reloaded.AppendVectors(batchID, []VectorCheckpoint{{Digest: "d3", Embedding: enc1}}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("AppendVectors on expired batch err = %v, want ErrInvalidState", err)
	}
	// A restart years after ExpiredAt is past the 1h grace: loadBatches prunes the
	// expired metadata so restart accounting matches the (now empty) directory.
	sweptReloaded, err := NewStoreWithQuota(dir, time.Hour, 10000)
	if err != nil {
		t.Fatalf("reload after SweepExpired: %v", err)
	}
	if got := sweptReloaded.UsedStorageBytes(); got != 0 {
		t.Fatalf("reloaded UsedStorageBytes after grace = %d, want 0", got)
	}
	if _, err := sweptReloaded.GetBatch(batchID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch after grace reload err = %v, want ErrNotFound", err)
	}
	assertStoredPathAbsent(t, sweptReloaded.batchMetaPath(batchID), "expired batch metadata after grace reload")
	if batches := sweptReloaded.ListBatches(); len(batches) != 0 {
		t.Fatalf("ListBatches after grace reload = %+v, want empty", batches)
	}
}

func newTestBatchJob(id string, now time.Time) *Job {
	return &Job{
		ID:               id,
		Object:           ObjectBatch,
		Endpoint:         EndpointEmbeddings,
		CompletionWindow: DefaultCompletionWindow,
		Status:           StatusInProgress,
		CreatedAt:        now.Unix(),
		ExpiresAt:        now.Add(time.Hour).Unix(),
	}
}

func mustBatchMetadataPayload(t *testing.T, job *Job) []byte {
	t.Helper()
	payload, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		t.Fatalf("marshal batch metadata: %v", err)
	}
	return payload
}

func batchMetadataFileSize(t *testing.T, store *Store, id string) int64 {
	t.Helper()
	path := store.batchMetaPath(id)
	raw, err := os.ReadFile(path) //nolint:gosec // G304: path derived from validated batch ID under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata %s: %v", id, err)
	}
	info, err := os.Stat(path) //nolint:gosec // G304: path derived from validated batch ID under t.TempDir
	if err != nil {
		t.Fatalf("stat batch metadata %s: %v", id, err)
	}
	if info.Size() != int64(len(raw)) {
		t.Fatalf("batch metadata %s stat size = %d, read size = %d", id, info.Size(), len(raw))
	}
	return int64(len(raw))
}

func totalBatchMetadataFileBytes(t *testing.T, store *Store) int64 {
	t.Helper()
	entries, err := os.ReadDir(store.batchesDir)
	if err != nil {
		t.Fatalf("ReadDir(batchesDir): %v", err)
	}
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			t.Fatalf("stat batch metadata %s: %v", entry.Name(), err)
		}
		total += info.Size()
	}
	return total
}

func assertStoredPathExists(t *testing.T, path, label string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("%s %s stat err: %v", label, path, err)
	}
}

func assertStoredPathAbsent(t *testing.T, path, label string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s %s stat err: %v, want os.ErrNotExist", label, path, err)
	}
}

func assertSaveBatchQuotaRejected(t *testing.T, store *Store, job *Job) {
	t.Helper()
	if err := store.SaveBatch(job); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("SaveBatch(%s) overflow err = %v, want ErrStorageQuotaExceeded", job.ID, err)
	}
	if _, err := store.GetBatch(job.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rejected batch %s GetBatch err = %v, want ErrNotFound", job.ID, err)
	}
	assertStoredPathAbsent(t, store.batchMetaPath(job.ID), "rejected batch metadata")
}

func TestStoreBatchMetadataQuotaAcrossReload(t *testing.T) {
	now := time.Unix(1700000000, 0)
	dir := t.TempDir()
	seed := newTestBatchJob("batch_0000000000000001", now)
	seedPayload := mustBatchMetadataPayload(t, seed)
	quota := int64(len(seedPayload))*2 + 64
	store, err := NewStoreWithQuota(dir, time.Hour, quota)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }

	job1 := newTestBatchJob("batch_0000000000000001", now)
	job2 := newTestBatchJob("batch_0000000000000002", now)
	job3 := newTestBatchJob("batch_0000000000000003", now)
	for _, job := range []*Job{job1, job2} {
		if err := store.SaveBatch(job); err != nil {
			t.Fatalf("SaveBatch(%s): %v", job.ID, err)
		}
	}
	assertSaveBatchQuotaRejected(t, store, job3)
	wantUsed := totalBatchMetadataFileBytes(t, store)
	if wantUsed != int64(len(seedPayload))*2 {
		t.Fatalf("total metadata file bytes = %d, want %d", wantUsed, len(seedPayload)*2)
	}
	if got := store.UsedStorageBytes(); got != wantUsed {
		t.Fatalf("UsedStorageBytes = %d, want metadata file sum %d", got, wantUsed)
	}
	entries, err := os.ReadDir(store.batchesDir)
	if err != nil {
		t.Fatalf("ReadDir(batchesDir): %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("batchesDir entries = %d, want 2", len(entries))
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			t.Fatalf("unexpected batchesDir entry %q", e.Name())
		}
	}

	reloaded, err := NewStoreWithQuota(dir, time.Hour, quota)
	if err != nil {
		t.Fatalf("reload NewStoreWithQuota: %v", err)
	}
	if got := reloaded.UsedStorageBytes(); got != wantUsed {
		t.Fatalf("reloaded UsedStorageBytes = %d, want %d", got, wantUsed)
	}
	job4 := newTestBatchJob("batch_0000000000000004", now)
	assertSaveBatchQuotaRejected(t, reloaded, job4)
}

func TestStoreUpdateBatchMetadataGrowthQuotaRejection(t *testing.T) {
	now := time.Unix(1700000000, 0)
	dir := t.TempDir()
	job := newTestBatchJob("batch_0000000000000011", now)
	payload := mustBatchMetadataPayload(t, job)
	store, err := NewStoreWithQuota(dir, time.Hour, int64(len(payload))+64)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	if err := store.SaveBatch(job); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}
	metaPath := store.batchMetaPath(job.ID)
	diskBefore, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read metadata: %v", err)
	}
	if got := store.UsedStorageBytes(); got != int64(len(payload)) {
		t.Fatalf("UsedStorageBytes = %d, want %d", got, len(payload))
	}
	_, err = store.UpdateBatch(job.ID, func(b *Job) error {
		b.Metadata = map[string]string{"note": strings.Repeat("x", 128)}
		return nil
	})
	if !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("UpdateBatch growth err = %v, want ErrStorageQuotaExceeded", err)
	}
	got, err := store.GetBatch(job.ID)
	if err != nil {
		t.Fatalf("GetBatch after rejected growth: %v", err)
	}
	if len(got.Metadata) != 0 {
		t.Fatalf("Metadata after rejected growth = %#v, want empty", got.Metadata)
	}
	if used := store.UsedStorageBytes(); used != int64(len(payload)) {
		t.Fatalf("UsedStorageBytes after rejected growth = %d, want %d", used, len(payload))
	}
	diskAfter, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read metadata after rejected growth: %v", err)
	}
	if !bytes.Equal(diskAfter, diskBefore) {
		t.Fatalf("metadata changed after rejected growth: got %q, want %q", diskAfter, diskBefore)
	}
	entries, err := os.ReadDir(store.batchesDir)
	if err != nil {
		t.Fatalf("ReadDir(batchesDir): %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != job.ID+".json" {
		t.Fatalf("batchesDir entries after rejected growth = %v, want only %s.json", entries, job.ID)
	}
}

func TestStoreUpdateBatchMetadataShrinkFreesQuota(t *testing.T) {
	now := time.Unix(1700000000, 0)
	dir := t.TempDir()
	large := newTestBatchJob("batch_0000000000000021", now)
	large.Metadata = map[string]string{"padding": strings.Repeat("x", 160)}
	largePayload := mustBatchMetadataPayload(t, large)
	followup := newTestBatchJob("batch_0000000000000022", now)
	followupPayload := mustBatchMetadataPayload(t, followup)
	if len(largePayload) <= len(followupPayload)+1 {
		t.Fatalf("large payload %d not larger than followup %d", len(largePayload), len(followupPayload))
	}
	quota := int64(len(largePayload) + len(followupPayload) - 1)
	store, err := NewStoreWithQuota(dir, time.Hour, quota)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	if err := store.SaveBatch(large); err != nil {
		t.Fatalf("SaveBatch(large): %v", err)
	}
	if got := store.UsedStorageBytes(); got != int64(len(largePayload)) {
		t.Fatalf("UsedStorageBytes after large batch = %d, want %d", got, len(largePayload))
	}
	if err := store.SaveBatch(followup); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("SaveBatch followup before shrink err = %v, want ErrStorageQuotaExceeded", err)
	}
	if _, err := store.GetBatch(followup.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("followup GetBatch before shrink err = %v, want ErrNotFound", err)
	}
	updated, err := store.UpdateBatch(large.ID, func(b *Job) error {
		b.Metadata = nil
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateBatch shrink: %v", err)
	}
	if len(updated.Metadata) != 0 {
		t.Fatalf("shrunk Metadata = %#v, want empty", updated.Metadata)
	}
	shrunkSize := batchMetadataFileSize(t, store, large.ID)
	if shrunkSize >= int64(len(largePayload)) {
		t.Fatalf("shrunk metadata size = %d, want < %d", shrunkSize, len(largePayload))
	}
	if got := store.UsedStorageBytes(); got != shrunkSize {
		t.Fatalf("UsedStorageBytes after shrink = %d, want %d", got, shrunkSize)
	}
	if err := store.SaveBatch(followup); err != nil {
		t.Fatalf("SaveBatch followup after shrink: %v", err)
	}
	wantUsed := totalBatchMetadataFileBytes(t, store)
	if got := store.UsedStorageBytes(); got != wantUsed {
		t.Fatalf("UsedStorageBytes after followup = %d, want metadata file sum %d", got, wantUsed)
	}
}

func TestStoreCreateBatchEntryMetadataQuotaRejection(t *testing.T) {
	now := time.Unix(1700000000, 0)
	dir := t.TempDir()
	content := strings.Repeat("{}\n", 8)
	validating := &Job{
		ID:               "batch_0000000000000031",
		Object:           ObjectBatch,
		Endpoint:         EndpointEmbeddings,
		InputFileID:      "file_0000000000000001",
		CompletionWindow: DefaultCompletionWindow,
		Status:           StatusValidating,
		CreatedAt:        now.Unix(),
		ExpiresAt:        now.Add(time.Hour).Unix(),
	}
	validatingPayload := mustBatchMetadataPayload(t, validating)
	quota := int64(len(content)) + int64(len(validatingPayload)) - 1
	store, err := NewStoreWithQuota(dir, time.Hour, quota)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	input, err := store.SaveFile("in.jsonl", FilePurposeBatch, strings.NewReader(content), 1024)
	if err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	if got := store.UsedStorageBytes(); got != int64(len(content)) {
		t.Fatalf("UsedStorageBytes after input file = %d, want %d", got, len(content))
	}
	validating.InputFileID = input.ID
	if err := store.CreateBatchEntry(validating); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("CreateBatchEntry overflow err = %v, want ErrStorageQuotaExceeded", err)
	}
	if _, err := store.GetBatch(validating.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rejected CreateBatchEntry GetBatch err = %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(store.batchMetaPath(validating.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected CreateBatchEntry metadata stat err = %v, want os.ErrNotExist", err)
	}
	if got := store.UsedStorageBytes(); got != input.Bytes {
		t.Fatalf("UsedStorageBytes after rejected CreateBatchEntry = %d, want %d", got, input.Bytes)
	}
	if _, err := store.GetFile(input.ID); err != nil {
		t.Fatalf("GetFile after rejected CreateBatchEntry: %v", err)
	}
	entries, err := os.ReadDir(store.batchesDir)
	if err != nil {
		t.Fatalf("ReadDir(batchesDir): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("batchesDir entries after rejected CreateBatchEntry = %v, want empty", entries)
	}
}

func TestStoreDeleteBatchIfValidatingReleasesMetadataQuota(t *testing.T) {
	now := time.Unix(1700000000, 0)
	dir := t.TempDir()
	content := strings.Repeat("{}\n", 8)
	validating := &Job{
		ID:               "batch_0000000000000041",
		Object:           ObjectBatch,
		Endpoint:         EndpointEmbeddings,
		InputFileID:      "file_0000000000000001",
		CompletionWindow: DefaultCompletionWindow,
		Status:           StatusValidating,
		CreatedAt:        now.Unix(),
		ExpiresAt:        now.Add(time.Hour).Unix(),
	}
	validatingPayload := mustBatchMetadataPayload(t, validating)
	quota := int64(len(content)) + int64(len(validatingPayload)) + 64
	store, err := NewStoreWithQuota(dir, time.Hour, quota)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	input, err := store.SaveFile("in.jsonl", FilePurposeBatch, strings.NewReader(content), 1024)
	if err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	validating.InputFileID = input.ID
	if err := store.CreateBatchEntry(validating); err != nil {
		t.Fatalf("CreateBatchEntry: %v", err)
	}
	metaSize := batchMetadataFileSize(t, store, validating.ID)
	if metaSize <= 0 {
		t.Fatalf("validating metadata size = %d, want > 0", metaSize)
	}
	if got := store.UsedStorageBytes(); got != input.Bytes+metaSize {
		t.Fatalf("UsedStorageBytes after CreateBatchEntry = %d, want %d", got, input.Bytes+metaSize)
	}
	if err := store.DeleteBatchIfValidating(validating.ID); err != nil {
		t.Fatalf("DeleteBatchIfValidating: %v", err)
	}
	if _, err := store.GetBatch(validating.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch after DeleteBatchIfValidating err = %v, want ErrNotFound", err)
	}
	assertStoredPathAbsent(t, store.batchMetaPath(validating.ID), "deleted validating metadata")
	if got := store.UsedStorageBytes(); got != input.Bytes {
		t.Fatalf("UsedStorageBytes after DeleteBatchIfValidating = %d, want file bytes %d", got, input.Bytes)
	}
	if _, err := store.GetFile(input.ID); err != nil {
		t.Fatalf("GetFile after DeleteBatchIfValidating: %v", err)
	}
	entries, err := os.ReadDir(store.batchesDir)
	if err != nil {
		t.Fatalf("ReadDir(batchesDir): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("batchesDir entries after DeleteBatchIfValidating = %v, want empty", entries)
	}
}

//nolint:gocyclo // sequential hook failure scenario exercises metadata and content unlink rollback paths.
func TestStoreDeleteFileUnlinkFailuresRestoreState(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store := mustNewTestStore(t, dir, now)

	content := "{\"ok\":true}\n"
	fmeta, err := store.SaveFile("in.jsonl", FilePurposeBatch, strings.NewReader(content), 1024)
	if err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	metaPath := store.fileMetaPath(fmeta.ID)
	contentPath := store.fileContentPath(fmeta.ID)
	metaBefore, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read file metadata: %v", err)
	}
	usedBefore := store.UsedStorageBytes()
	if usedBefore != fmeta.Bytes {
		t.Fatalf("UsedStorageBytes = %d, want %d", usedBefore, fmeta.Bytes)
	}

	sentinel := errors.New("injected unlink failure")
	orig := removeStoragePath
	defer func() { removeStoragePath = orig }()

	removeStoragePath = func(path string) error {
		if path == metaPath {
			return sentinel
		}
		return orig(path)
	}
	if err := store.DeleteFile(fmeta.ID); !errors.Is(err, sentinel) {
		t.Fatalf("DeleteFile metadata unlink err = %v, want wrapped %v", err, sentinel)
	}
	if _, err := store.GetFile(fmeta.ID); err != nil {
		t.Fatalf("GetFile after metadata unlink failure: %v", err)
	}
	if files := store.ListFiles(); len(files) != 1 || files[0].ID != fmeta.ID {
		t.Fatalf("ListFiles after metadata unlink failure = %#v, want only %s", files, fmeta.ID)
	}
	if got := store.UsedStorageBytes(); got != usedBefore {
		t.Fatalf("UsedStorageBytes after metadata unlink failure = %d, want %d", got, usedBefore)
	}
	assertStoredPathExists(t, metaPath, "metadata after failed unlink")
	assertStoredPathExists(t, contentPath, "content after failed metadata unlink")

	removeStoragePath = func(path string) error {
		if path == contentPath {
			return sentinel
		}
		return orig(path)
	}
	if err := store.DeleteFile(fmeta.ID); !errors.Is(err, sentinel) {
		t.Fatalf("DeleteFile content unlink err = %v, want wrapped %v", err, sentinel)
	}
	if _, err := store.GetFile(fmeta.ID); err != nil {
		t.Fatalf("GetFile after content unlink failure: %v", err)
	}
	if files := store.ListFiles(); len(files) != 1 || files[0].ID != fmeta.ID {
		t.Fatalf("ListFiles after content unlink failure = %#v, want only %s", files, fmeta.ID)
	}
	if got := store.UsedStorageBytes(); got != usedBefore {
		t.Fatalf("UsedStorageBytes after content unlink failure = %d, want %d", got, usedBefore)
	}
	restoredMeta, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read restored metadata: %v", err)
	}
	if !bytes.Equal(restoredMeta, metaBefore) {
		t.Fatalf("restored metadata = %q, want %q", restoredMeta, metaBefore)
	}
	assertStoredPathExists(t, contentPath, "content after failed content unlink")

	removeStoragePath = orig
	if err := store.DeleteFile(fmeta.ID); err != nil {
		t.Fatalf("DeleteFile after hook restored: %v", err)
	}
	if _, err := store.GetFile(fmeta.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetFile after delete err = %v, want ErrNotFound", err)
	}
	if files := store.ListFiles(); len(files) != 0 {
		t.Fatalf("ListFiles after delete = %d files, want 0", len(files))
	}
	if got := store.UsedStorageBytes(); got != 0 {
		t.Fatalf("UsedStorageBytes after delete = %d, want 0", got)
	}
	assertStoredPathAbsent(t, metaPath, "metadata after delete")
	assertStoredPathAbsent(t, contentPath, "content after delete")
}

//nolint:gocyclo // sequential hook failure and recovery scenario preserves validating batch state.
func TestStoreDeleteBatchIfValidatingUnlinkFailure(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store, err := NewStoreWithQuota(dir, time.Hour, 10000)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }

	content := "{}\n"
	input, err := store.SaveFile("in.jsonl", FilePurposeBatch, strings.NewReader(content), 1024)
	if err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	batchID := "batch_0000000000000041"
	if err := store.CreateBatchEntry(&Job{
		ID:               batchID,
		Object:           ObjectBatch,
		Endpoint:         EndpointEmbeddings,
		InputFileID:      input.ID,
		CompletionWindow: DefaultCompletionWindow,
		Status:           StatusValidating,
		CreatedAt:        now.Unix(),
		ExpiresAt:        now.Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("CreateBatchEntry: %v", err)
	}
	metaPath := store.batchMetaPath(batchID)
	metaBefore, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata: %v", err)
	}
	metaBytes := int64(len(metaBefore))
	if statBytes := batchMetadataFileSize(t, store, batchID); statBytes != metaBytes {
		t.Fatalf("metadata stat size = %d, want %d", statBytes, metaBytes)
	}
	fileBytes := input.Bytes
	usedBefore := store.UsedStorageBytes()
	if usedBefore != fileBytes+metaBytes {
		t.Fatalf("UsedStorageBytes = %d, want file+metadata %d", usedBefore, fileBytes+metaBytes)
	}

	sentinel := errors.New("injected unlink failure")
	orig := removeStoragePath
	defer func() { removeStoragePath = orig }()
	removeStoragePath = func(path string) error {
		if path == metaPath {
			return sentinel
		}
		return orig(path)
	}
	if err := store.DeleteBatchIfValidating(batchID); !errors.Is(err, sentinel) {
		t.Fatalf("DeleteBatchIfValidating unlink err = %v, want wrapped %v", err, sentinel)
	}
	got, err := store.GetBatch(batchID)
	if err != nil {
		t.Fatalf("GetBatch after failed DeleteBatchIfValidating: %v", err)
	}
	if got.Status != StatusValidating {
		t.Fatalf("batch status after failed DeleteBatchIfValidating = %q, want %q", got.Status, StatusValidating)
	}
	if used := store.UsedStorageBytes(); used != usedBefore {
		t.Fatalf("UsedStorageBytes after failed DeleteBatchIfValidating = %d, want %d", used, usedBefore)
	}
	metaAfter, err := os.ReadFile(metaPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("read batch metadata after failed delete: %v", err)
	}
	if !bytes.Equal(metaAfter, metaBefore) {
		t.Fatalf("batch metadata changed after failed delete: got %q, want %q", metaAfter, metaBefore)
	}
	if _, err := store.GetFile(input.ID); err != nil {
		t.Fatalf("GetFile after failed DeleteBatchIfValidating: %v", err)
	}

	removeStoragePath = orig
	if err := store.DeleteBatchIfValidating(batchID); err != nil {
		t.Fatalf("DeleteBatchIfValidating after restore: %v", err)
	}
	if _, err := store.GetBatch(batchID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch after DeleteBatchIfValidating err = %v, want ErrNotFound", err)
	}
	assertStoredPathAbsent(t, metaPath, "batch metadata after delete")
	if used := store.UsedStorageBytes(); used != fileBytes {
		t.Fatalf("UsedStorageBytes after DeleteBatchIfValidating = %d, want file bytes %d", used, fileBytes)
	}
	if _, err := store.GetFile(input.ID); err != nil {
		t.Fatalf("GetFile after DeleteBatchIfValidating: %v", err)
	}
}

func TestStoreSweepExpiredFileUnlinkFailure(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store := mustNewTestStore(t, dir, now)

	content := strings.Repeat("a", 32)
	fmeta, err := store.SaveFile("in.jsonl", FilePurposeBatch, strings.NewReader(content), 1024)
	if err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	metaPath := store.fileMetaPath(fmeta.ID)
	contentPath := store.fileContentPath(fmeta.ID)
	usedBefore := store.UsedStorageBytes()
	if usedBefore != fmeta.Bytes {
		t.Fatalf("UsedStorageBytes = %d, want %d", usedBefore, fmeta.Bytes)
	}

	sentinel := errors.New("injected unlink failure")
	orig := removeStoragePath
	defer func() { removeStoragePath = orig }()
	removeStoragePath = func(path string) error {
		if path == metaPath {
			return sentinel
		}
		return orig(path)
	}

	expired, removed := store.SweepExpired(now.Add(2 * time.Hour))
	if expired != 0 || removed != 0 {
		t.Fatalf("SweepExpired with unlink failure = (%d, %d), want (0, 0)", expired, removed)
	}
	if _, err := store.GetFile(fmeta.ID); err != nil {
		t.Fatalf("GetFile after failed sweep: %v", err)
	}
	if files := store.ListFiles(); len(files) != 1 || files[0].ID != fmeta.ID {
		t.Fatalf("ListFiles after failed sweep = %#v, want only %s", files, fmeta.ID)
	}
	if got := store.UsedStorageBytes(); got != usedBefore {
		t.Fatalf("UsedStorageBytes after failed sweep = %d, want %d", got, usedBefore)
	}
	assertStoredPathExists(t, metaPath, "metadata after failed sweep")
	assertStoredPathExists(t, contentPath, "content after failed sweep")

	removeStoragePath = orig
	expired, removed = store.SweepExpired(now.Add(2 * time.Hour))
	if expired != 0 || removed != 1 {
		t.Fatalf("SweepExpired after restore = (%d, %d), want (0, 1)", expired, removed)
	}
	if _, err := store.GetFile(fmeta.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetFile after sweep err = %v, want ErrNotFound", err)
	}
	if files := store.ListFiles(); len(files) != 0 {
		t.Fatalf("ListFiles after sweep = %d files, want 0", len(files))
	}
	if got := store.UsedStorageBytes(); got != 0 {
		t.Fatalf("UsedStorageBytes after sweep = %d, want 0", got)
	}
	assertStoredPathAbsent(t, metaPath, "metadata after sweep")
	assertStoredPathAbsent(t, contentPath, "content after sweep")
}

//nolint:gocyclo // sequential unlink failure, recovery, and idempotency scenario for WAL removal.
func TestStoreRemoveVectorWALUnlinkFailure(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store, err := NewStoreWithQuota(dir, time.Hour, 10000)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }

	batchID := "batch_0000000000000051"
	if err := store.SaveBatch(newTestBatchJob(batchID, now)); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}
	emb := newDeterministicEmbedder()
	enc := embed.EncodeEmbedding(emb.vectorFor("wal-unlink"), embed.EncodingFormatBase64)
	if err := store.AppendVectors(batchID, []VectorCheckpoint{{Digest: "d1", Embedding: enc}}); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	walPath := store.batchVectorsPath(batchID)
	metaPath := store.batchMetaPath(batchID)
	metaBytes := batchMetadataFileSize(t, store, batchID)
	walInfo, err := os.Stat(walPath) //nolint:gosec // G304: under t.TempDir
	if err != nil {
		t.Fatalf("stat vector WAL: %v", err)
	}
	walBytes := walInfo.Size()
	if walBytes <= 0 {
		t.Fatalf("WAL size = %d, want > 0", walBytes)
	}
	usedBefore := store.UsedStorageBytes()
	if usedBefore != metaBytes+walBytes {
		t.Fatalf("UsedStorageBytes = %d, want metadata+WAL %d", usedBefore, metaBytes+walBytes)
	}

	sentinel := errors.New("injected unlink failure")
	orig := removeStoragePath
	defer func() { removeStoragePath = orig }()
	removeStoragePath = func(path string) error {
		if path == walPath {
			return sentinel
		}
		return orig(path)
	}
	if err := store.RemoveVectorWAL(batchID); !errors.Is(err, sentinel) {
		t.Fatalf("RemoveVectorWAL unlink err = %v, want wrapped %v", err, sentinel)
	}
	if got := store.UsedStorageBytes(); got != usedBefore {
		t.Fatalf("UsedStorageBytes after failed RemoveVectorWAL = %d, want %d", got, usedBefore)
	}
	if info, err := os.Stat(walPath); err != nil || info.Size() != walBytes { //nolint:gosec // G304: under t.TempDir
		t.Fatalf("WAL after failed unlink: info=%v err=%v, want present size %d", info, err, walBytes)
	}
	if gotMeta := batchMetadataFileSize(t, store, batchID); gotMeta != metaBytes {
		t.Fatalf("metadata size after failed RemoveVectorWAL = %d, want %d", gotMeta, metaBytes)
	}
	if _, err := store.GetBatch(batchID); err != nil {
		t.Fatalf("GetBatch after failed RemoveVectorWAL: %v", err)
	}

	removeStoragePath = orig
	if err := store.RemoveVectorWAL(batchID); err != nil {
		t.Fatalf("RemoveVectorWAL after restore: %v", err)
	}
	assertStoredPathAbsent(t, walPath, "vector WAL after remove")
	if got := store.UsedStorageBytes(); got != metaBytes {
		t.Fatalf("UsedStorageBytes after RemoveVectorWAL = %d, want metadata %d", got, metaBytes)
	}
	assertStoredPathExists(t, metaPath, "batch metadata after WAL remove")
	if _, err := store.GetBatch(batchID); err != nil {
		t.Fatalf("GetBatch after RemoveVectorWAL: %v", err)
	}
	if err := store.RemoveVectorWAL(batchID); err != nil {
		t.Fatalf("RemoveVectorWAL idempotent call: %v", err)
	}
	if got := store.UsedStorageBytes(); got != metaBytes {
		t.Fatalf("UsedStorageBytes after idempotent RemoveVectorWAL = %d, want %d", got, metaBytes)
	}
	if err := store.RemoveVectorWAL("invalid"); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("RemoveVectorWAL invalid id err = %v, want ErrInvalidID", err)
	}
}

func TestStoreReserveStorageBytesEnforcesQuotaAndReleases(t *testing.T) {
	store, err := NewStoreWithQuota(t.TempDir(), time.Hour, 100)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	if err := store.ReserveStorageBytes(60); err != nil {
		t.Fatalf("ReserveStorageBytes(60): %v", err)
	}
	if err := store.ReserveStorageBytes(50); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("ReserveStorageBytes(50) with 40 available err = %v, want ErrStorageQuotaExceeded", err)
	}
	if got := store.UsedStorageBytes(); got != 60 {
		t.Fatalf("UsedStorageBytes after rejected reserve = %d, want 60", got)
	}
	store.ReleaseStorageBytes(60)
	if err := store.ReserveStorageBytes(50); err != nil {
		t.Fatalf("ReserveStorageBytes(50) after release: %v", err)
	}
	store.ReleaseStorageBytes(50)
	if got := store.UsedStorageBytes(); got != 0 {
		t.Fatalf("UsedStorageBytes after release = %d, want 0", got)
	}
}

type gatedUploadReader struct {
	first    []byte
	gate     <-chan struct{}
	afterErr error
}

func (r *gatedUploadReader) Read(p []byte) (int, error) {
	if len(r.first) > 0 {
		n := copy(p, r.first)
		r.first = r.first[n:]
		return n, nil
	}
	<-r.gate
	if r.afterErr != nil {
		return 0, r.afterErr
	}
	return 0, io.EOF
}

type chunkUploadReader struct {
	chunks [][]byte
}

func (r *chunkUploadReader) Read(p []byte) (int, error) {
	for len(r.chunks) > 0 {
		chunk := r.chunks[0]
		if len(chunk) == 0 {
			r.chunks = r.chunks[1:]
			continue
		}
		n := copy(p, chunk)
		r.chunks[0] = chunk[n:]
		return n, nil
	}
	return 0, io.EOF
}

func waitStoreUsedBytes(t *testing.T, store *Store, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := store.UsedStorageBytes()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("UsedStorageBytes = %d, want %d", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStoreSaveFileReservesQuotaWhileStreamingAndReleasesOnRejection(t *testing.T) {
	store, err := NewStoreWithQuota(t.TempDir(), time.Hour, 100)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}

	gateA := make(chan struct{})
	readerA := &gatedUploadReader{first: []byte(strings.Repeat("a", 40)), gate: gateA}
	type saveResult struct {
		obj *FileObject
		err error
	}
	doneA := make(chan saveResult, 1)
	go func() {
		obj, err := store.SaveFile("a.jsonl", FilePurposeBatch, readerA, 100)
		doneA <- saveResult{obj: obj, err: err}
	}()
	waitStoreUsedBytes(t, store, 40)
	if files := store.ListFiles(); len(files) != 0 {
		t.Fatalf("in-progress upload committed %d files before completion", len(files))
	}

	readerB := &chunkUploadReader{chunks: [][]byte{
		[]byte(strings.Repeat("b", 40)),
		[]byte(strings.Repeat("b", 21)),
	}}
	if _, err := store.SaveFile("b.jsonl", FilePurposeBatch, readerB, 100); !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("quota rejection err = %v, want ErrStorageQuotaExceeded", err)
	}
	if got := store.UsedStorageBytes(); got != 40 {
		t.Fatalf("UsedStorageBytes after quota rejection = %d, want 40 (partial reservation released)", got)
	}

	close(gateA)
	resA := <-doneA
	if resA.err != nil || resA.obj == nil || resA.obj.Bytes != 40 {
		t.Fatalf("in-progress upload result err=%v obj=%+v", resA.err, resA.obj)
	}
	if got := store.UsedStorageBytes(); got != 40 {
		t.Fatalf("UsedStorageBytes after commit = %d, want 40", got)
	}

	boom := errors.New("upload aborted")
	gateC := make(chan struct{})
	readerC := &gatedUploadReader{first: []byte(strings.Repeat("c", 30)), gate: gateC, afterErr: boom}
	doneC := make(chan error, 1)
	go func() {
		_, err := store.SaveFile("c.jsonl", FilePurposeBatch, readerC, 100)
		doneC <- err
	}()
	waitStoreUsedBytes(t, store, 70)
	close(gateC)
	if errC := <-doneC; !errors.Is(errC, boom) {
		t.Fatalf("aborted upload err = %v, want injected failure", errC)
	}
	if got := store.UsedStorageBytes(); got != 40 {
		t.Fatalf("UsedStorageBytes after aborted upload = %d, want 40", got)
	}
	if files := store.ListFiles(); len(files) != 1 {
		t.Fatalf("committed files = %d, want 1", len(files))
	}
}

//nolint:gocyclo // FIFO setup and goroutine select branches are inherent to the lock test.
func TestStoreLoadVectorDigestsReleasesReadLockDuringScan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX named pipes required")
	}
	mkfifo, err := exec.LookPath("mkfifo")
	if err != nil {
		t.Skip("mkfifo unavailable")
	}
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store := mustNewTestStore(t, dir, now)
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
	fifoPath := filepath.Join(dir, "batches", batchID+".vectors.jsonl")
	//nolint:gosec // G204: mkfifo resolved from PATH; fifoPath is under t.TempDir.
	if out, err := exec.Command(mkfifo, fifoPath).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v: %s", err, out)
	}

	type loadResult struct {
		digests map[string]struct{}
		err     error
	}
	loadDone := make(chan loadResult, 1)
	go func() {
		digests, err := store.LoadVectorDigests(batchID)
		loadDone <- loadResult{digests: digests, err: err}
	}()

	writerReady := make(chan *os.File, 1)
	writerErr := make(chan error, 1)
	go func() {
		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0) //nolint:gosec // G304: fifoPath is under t.TempDir.
		if err != nil {
			writerErr <- err
			return
		}
		writerReady <- wf
	}()
	var wf *os.File
	select {
	case wf = <-writerReady:
	case err := <-writerErr:
		t.Fatalf("open FIFO writer: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out opening FIFO writer")
	}

	// Filling the pipe beyond its capacity forces the reader to be scheduled
	// past os.Open (and its RUnlock), then the open writer keeps the scan
	// blocked waiting for more data.
	line := []byte("{\"digest\":\"d1\",\"embedding\":\"x\"}\n")
	if _, err := wf.Write(bytes.Repeat(line, 20000)); err != nil {
		_ = wf.Close()
		t.Fatalf("write FIFO: %v", err)
	}
	updated := make(chan error, 1)
	go func() {
		_, err := store.UpdateBatch(batchID, func(*Job) error { return nil })
		updated <- err
	}()
	select {
	case err := <-updated:
		if err != nil {
			_ = wf.Close()
			<-loadDone
			t.Fatalf("UpdateBatch: %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = wf.Close()
		<-loadDone
		t.Fatal("UpdateBatch blocked while LoadVectorDigests scanned; RLock held too long")
	}
	if err := wf.Close(); err != nil {
		t.Fatalf("close FIFO writer: %v", err)
	}
	res := <-loadDone
	if res.err != nil {
		t.Fatalf("LoadVectorDigests: %v", res.err)
	}
	if _, ok := res.digests["d1"]; !ok {
		t.Fatalf("LoadVectorDigests = %#v, want digest d1", res.digests)
	}
}

func TestSyncDirSuccessAndMissingPath(t *testing.T) {
	dir := t.TempDir()
	if err := syncDir(dir); err != nil {
		t.Fatalf("syncDir(%q) error: %v", dir, err)
	}
	missing := filepath.Join(dir, "does-not-exist")
	if err := syncDir(missing); err == nil {
		t.Fatalf("syncDir(%q) succeeded, want error", missing)
	}
}

func TestAtomicWriteAndStreamFailOnDirSyncError(t *testing.T) {
	dir := t.TempDir()
	sentinel := errors.New("injected dir fsync failure")

	orig := syncDirectory
	var syncedDirs []string
	syncDirectory = func(d string) error {
		syncedDirs = append(syncedDirs, d)
		return sentinel
	}
	defer func() { syncDirectory = orig }()

	jsonPath := filepath.Join(dir, "meta.json")
	err := writeJSONAtomic(jsonPath, map[string]string{"k": "v"})
	if !errors.Is(err, sentinel) {
		t.Fatalf("writeJSONAtomic err = %v, want wrapped %v", err, sentinel)
	}
	if len(syncedDirs) == 0 || syncedDirs[0] != dir {
		t.Fatalf("writeJSONAtomic syncedDirs = %v, want first %q", syncedDirs, dir)
	}
	if _, statErr := os.Stat(jsonPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("jsonPath stat err = %v, want os.ErrNotExist after dir sync failure", statErr)
	}

	syncedDirs = nil
	streamPath := filepath.Join(dir, "upload.jsonl")
	_, err = streamToFileAtomic(streamPath, strings.NewReader("{}\n"), 1024, ErrFileTooLarge, nil)
	if !errors.Is(err, sentinel) {
		t.Fatalf("streamToFileAtomic err = %v, want wrapped %v", err, sentinel)
	}
	if len(syncedDirs) != 1 || syncedDirs[0] != dir {
		t.Fatalf("streamToFileAtomic syncedDirs = %v, want [%q]", syncedDirs, dir)
	}
	if _, statErr := os.Stat(streamPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("streamPath stat err = %v, want os.ErrNotExist after dir sync failure", statErr)
	}
}

func writeStoreTempFile(t *testing.T, store *Store, content string) string {
	t.Helper()
	tmp, err := store.TempFile("gen")
	if err != nil {
		t.Fatalf("TempFile: %v", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		t.Fatalf("write temp file: %v", err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatalf("close temp file: %v", err)
	}
	return tmpPath
}

func assertGeneratedFileRolledBack(t *testing.T, store *Store, label string) {
	t.Helper()
	if got := store.UsedStorageBytes(); got != 0 {
		t.Fatalf("UsedStorageBytes %s = %d, want 0", label, got)
	}
	if files := store.ListFiles(); len(files) != 0 {
		t.Fatalf("ListFiles count %s = %d, want 0", label, len(files))
	}
	entries, err := os.ReadDir(store.filesDir)
	if err != nil {
		t.Fatalf("ReadDir(filesDir) %s: %v", label, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("filesDir entries %s = %v, want empty", label, names)
	}
}

func TestStoreCreateGeneratedFileForBatchDirSyncFailure(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store := mustNewTestStore(t, dir, now)

	tmpPath := writeStoreTempFile(t, store, "{\"ok\":true}\n")
	sentinel := errors.New("injected generated dir sync failure")
	orig := syncDirectory
	var syncedDir string
	syncDirectory = func(d string) error {
		syncedDir = d
		return sentinel
	}
	defer func() { syncDirectory = orig }()

	obj, err := store.CreateGeneratedFileForBatch("", "out.jsonl", FilePurposeBatchOutput, tmpPath, time.Hour)
	if !errors.Is(err, sentinel) {
		t.Fatalf("CreateGeneratedFileForBatch err = %v, want wrapped %v", err, sentinel)
	}
	if obj != nil {
		t.Fatalf("CreateGeneratedFileForBatch obj = %+v, want nil", obj)
	}
	if syncedDir != store.filesDir {
		t.Fatalf("syncedDir = %q, want %q", syncedDir, store.filesDir)
	}
	assertGeneratedFileRolledBack(t, store, "after dir sync failure")

	// Also verify metadata dir-sync failure after content rename/sync succeeds
	// rolls back both metadata and content with no file record or quota charge.
	tmpPath2 := writeStoreTempFile(t, store, "{\"ok\":true}\n")
	calls := 0
	syncDirectory = func(d string) error {
		calls++
		if calls == 1 {
			return syncDir(d)
		}
		return sentinel
	}
	obj2, err := store.CreateGeneratedFileForBatch("", "out2.jsonl", FilePurposeBatchOutput, tmpPath2, time.Hour)
	if !errors.Is(err, sentinel) {
		t.Fatalf("CreateGeneratedFileForBatch metadata sync err = %v, want wrapped %v", err, sentinel)
	}
	if obj2 != nil {
		t.Fatalf("CreateGeneratedFileForBatch obj2 = %+v, want nil", obj2)
	}
	assertGeneratedFileRolledBack(t, store, "after metadata sync failure")
}

func TestWriteJSONAtomicRestoresPreviousMetadataOnDirSyncError(t *testing.T) {
	dir := t.TempDir()
	destPath := filepath.Join(dir, "meta.json")

	if err := writeJSONAtomic(destPath, map[string]string{"version": "old"}); err != nil {
		t.Fatalf("initial writeJSONAtomic: %v", err)
	}
	wantBytes, err := os.ReadFile(destPath) //nolint:gosec // G304: destPath is under t.TempDir
	if err != nil {
		t.Fatalf("read initial metadata: %v", err)
	}
	entriesAfterSuccess, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir after initial write: %v", err)
	}
	for _, e := range entriesAfterSuccess {
		if strings.HasPrefix(e.Name(), "meta-backup-") {
			t.Fatalf("leftover backup file after success: %s", e.Name())
		}
	}

	sentinel := errors.New("injected metadata overwrite dir sync failure")
	orig := syncDirectory
	syncCalls := 0
	syncDirectory = func(d string) error {
		syncCalls++
		return sentinel
	}
	defer func() { syncDirectory = orig }()

	err = writeJSONAtomic(destPath, map[string]string{"version": "new"})
	if !errors.Is(err, sentinel) {
		t.Fatalf("overwrite writeJSONAtomic err = %v, want wrapped %v", err, sentinel)
	}
	if syncCalls != 2 {
		t.Fatalf("syncCalls = %d, want 2 (initial failing sync + best-effort rollback sync)", syncCalls)
	}

	gotBytes, err := os.ReadFile(destPath) //nolint:gosec // G304: destPath is under t.TempDir
	if err != nil {
		t.Fatalf("read restored metadata: %v", err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("restored metadata = %q, want %q", gotBytes, wantBytes)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir after failed overwrite: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "meta-backup-") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp/backup file after failed overwrite: %s", e.Name())
		}
	}
}

func assertErrorListMetadata(t *testing.T, label string, errs *ErrorList, wantTotal int) {
	t.Helper()
	if errs == nil || errs.TotalErrors != wantTotal || !errs.Truncated {
		t.Fatalf("%s Errors = %+v, want total_errors=%d truncated=true", label, errs, wantTotal)
	}
}

func TestCloneJobAndStoreRoundTripPreserveErrorListMetadata(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store := mustNewTestStore(t, dir, now)

	batchID, err := GenerateID(batchIDPrefix)
	if err != nil {
		t.Fatalf("GenerateID: %v", err)
	}
	orig := &Job{
		ID:               batchID,
		Object:           ObjectBatch,
		Endpoint:         EndpointEmbeddings,
		CompletionWindow: DefaultCompletionWindow,
		Status:           StatusFailed,
		CreatedAt:        now.Unix(),
		ExpiresAt:        now.Add(time.Hour).Unix(),
		Errors: &ErrorList{
			Object:      ObjectList,
			Data:        []ItemError{{Code: "invalid_line", Message: "bad json", Line: 1}},
			TotalErrors: 75,
			Truncated:   true,
		},
	}

	cloned := cloneJob(orig)
	assertErrorListMetadata(t, "cloneJob", cloned.Errors, 75)
	if cloned.Errors.Object != ObjectList {
		t.Fatalf("cloneJob Errors.Object = %q, want %q", cloned.Errors.Object, ObjectList)
	}
	cloned.Errors.Data[0].Message = "mutated"
	if orig.Errors.Data[0].Message != "bad json" {
		t.Fatal("cloneJob aliased Errors.Data slice")
	}

	if err := store.SaveBatch(orig); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}
	got, err := store.GetBatch(batchID)
	if err != nil {
		t.Fatalf("GetBatch: %v", err)
	}
	assertErrorListMetadata(t, "GetBatch", got.Errors, 75)

	updated, err := store.UpdateBatch(batchID, func(b *Job) error {
		b.Errors.TotalErrors = 80
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateBatch: %v", err)
	}
	assertErrorListMetadata(t, "UpdateBatch", updated.Errors, 80)

	gotAfter, err := store.GetBatch(batchID)
	if err != nil {
		t.Fatalf("GetBatch after update: %v", err)
	}
	assertErrorListMetadata(t, "GetBatch after update", gotAfter.Errors, 80)
}

// seedTerminalBatchWithStrayWAL saves an in_progress batch, appends one WAL
// record, then moves it to status stamped at terminalAt. The WAL is left on
// disk, as after a crash between the terminal transition and WAL removal.
func seedTerminalBatchWithStrayWAL(t *testing.T, store *Store, batchID string, now time.Time, status Status, stamp func(*Job, int64)) int64 {
	t.Helper()
	if err := store.SaveBatch(newTestBatchJob(batchID, now)); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}
	emb := newDeterministicEmbedder()
	enc := embed.EncodeEmbedding(emb.vectorFor("stray-wal-"+batchID), embed.EncodingFormatBase64)
	if err := store.AppendVectors(batchID, []VectorCheckpoint{{Digest: "d1", Embedding: enc}}); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	walBytes, err := store.VectorWALSize(batchID)
	if err != nil || walBytes <= 0 {
		t.Fatalf("VectorWALSize = %d (err=%v), want > 0", walBytes, err)
	}
	if _, err := store.UpdateBatch(batchID, func(b *Job) error {
		b.Status = status
		stamp(b, now.Unix())
		return nil
	}); err != nil {
		t.Fatalf("mark batch %s: %v", status, err)
	}
	return walBytes
}

//nolint:gocyclo // table-driven scenario checks pre-sweep, within-grace, boundary, reclaim, and idempotency per terminal status.
func TestStoreSweepExpiredReclaimsTerminalMetadataAfterGrace(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cases := []struct {
		name   string
		status Status
		stamp  func(*Job, int64)
	}{
		{"completed", StatusCompleted, func(b *Job, ts int64) { b.CompletedAt = ts }},
		{"failed", StatusFailed, func(b *Job, ts int64) { b.FailedAt = ts }},
		{"expired", StatusExpired, func(b *Job, ts int64) { b.ExpiredAt = ts }},
		{"cancelled", StatusCancelled, func(b *Job, ts int64) { b.CancelledAt = ts }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewStoreWithQuota(t.TempDir(), time.Hour, 1<<20)
			if err != nil {
				t.Fatalf("NewStoreWithQuota: %v", err)
			}
			store.now = func() time.Time { return now }
			batchID := fmt.Sprintf("batch_%016x", 0x70+i)
			// A stale non-terminal batch keeps its charge regardless of age.
			active := newTestBatchJob(fmt.Sprintf("batch_%016x", 0x80+i), now)
			active.ExpiresAt = now.Add(10 * time.Hour).Unix()
			if err := store.SaveBatch(active); err != nil {
				t.Fatalf("SaveBatch(active): %v", err)
			}
			activeMeta := batchMetadataFileSize(t, store, active.ID)
			walBytes := seedTerminalBatchWithStrayWAL(t, store, batchID, now, tc.status, tc.stamp)
			metaBytes := batchMetadataFileSize(t, store, batchID)
			if got := store.UsedStorageBytes(); got != activeMeta+metaBytes+walBytes {
				t.Fatalf("UsedStorageBytes before sweep = %d, want %d", got, activeMeta+metaBytes+walBytes)
			}

			// Inside the grace window only the stray WAL is reclaimed.
			if expired, removed := store.SweepExpired(now.Add(59 * time.Minute)); expired != 0 || removed != 0 {
				t.Fatalf("SweepExpired inside grace = (%d, %d), want (0, 0)", expired, removed)
			}
			if got := store.UsedStorageBytes(); got != activeMeta+metaBytes {
				t.Fatalf("UsedStorageBytes inside grace = %d, want %d", got, activeMeta+metaBytes)
			}
			if _, err := store.GetBatch(batchID); err != nil {
				t.Fatalf("GetBatch inside grace: %v", err)
			}
			assertStoredPathExists(t, store.batchMetaPath(batchID), "terminal metadata inside grace")

			// At terminal timestamp + retention the metadata is reclaimed too.
			if expired, removed := store.SweepExpired(now.Add(time.Hour)); expired != 0 || removed != 0 {
				t.Fatalf("SweepExpired at grace boundary = (%d, %d), want (0, 0)", expired, removed)
			}
			if _, err := store.GetBatch(batchID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("GetBatch after grace err = %v, want ErrNotFound", err)
			}
			assertStoredPathAbsent(t, store.batchMetaPath(batchID), "terminal metadata after grace")
			if got := store.UsedStorageBytes(); got != activeMeta {
				t.Fatalf("UsedStorageBytes after grace = %d, want active metadata %d", got, activeMeta)
			}
			if _, err := store.GetBatch(active.ID); err != nil {
				t.Fatalf("non-terminal batch lost after sweep: %v", err)
			}
			if expired, _ := store.SweepExpired(now.Add(2 * time.Hour)); expired != 0 {
				t.Fatalf("idempotent sweep = %d, want 0", expired)
			}
			if got := store.UsedStorageBytes(); got != activeMeta {
				t.Fatalf("UsedStorageBytes after idempotent sweep = %d, want %d", got, activeMeta)
			}
		})
	}
}

func TestStoreSweepExpiredKeepsTerminalMetadataWithoutTimestamp(t *testing.T) {
	now := time.Unix(1700000000, 0)
	store, err := NewStoreWithQuota(t.TempDir(), time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	// Legacy metadata that reached a terminal state without recording when.
	seedTerminalBatchWithStrayWAL(t, store, "batch_0000000000000091", now, StatusFailed, func(*Job, int64) {})
	metaBytes := batchMetadataFileSize(t, store, "batch_0000000000000091")
	if expired, _ := store.SweepExpired(now.Add(365 * 24 * time.Hour)); expired != 0 {
		t.Fatalf("SweepExpired = %d, want 0", expired)
	}
	if _, err := store.GetBatch("batch_0000000000000091"); err != nil {
		t.Fatalf("untimestamped terminal metadata pruned: %v", err)
	}
	if got := store.UsedStorageBytes(); got != metaBytes {
		t.Fatalf("UsedStorageBytes = %d, want untimestamped metadata %d", got, metaBytes)
	}
}

func TestStoreSweepExpiredTerminalMetadataUnlinkFailureKeepsCharge(t *testing.T) {
	now := time.Unix(1700000000, 0)
	store, err := NewStoreWithQuota(t.TempDir(), time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	batchID := "batch_00000000000000a1"
	seedTerminalBatchWithStrayWAL(t, store, batchID, now, StatusFailed, func(b *Job, ts int64) { b.FailedAt = ts })
	metaBytes := batchMetadataFileSize(t, store, batchID)
	metaPath := store.batchMetaPath(batchID)

	sentinel := errors.New("injected unlink failure")
	orig := removeStoragePath
	defer func() { removeStoragePath = orig }()
	removeStoragePath = func(path string) error {
		if path == metaPath {
			return sentinel
		}
		return orig(path)
	}
	if expired, removed := store.SweepExpired(now.Add(2 * time.Hour)); expired != 0 || removed != 0 {
		t.Fatalf("SweepExpired with unlink failure = (%d, %d), want (0, 0)", expired, removed)
	}
	// The WAL is gone but the metadata record and its quota charge remain.
	if size, err := store.VectorWALSize(batchID); err != nil || size != 0 {
		t.Fatalf("WAL size after sweep = %d (err=%v), want 0", size, err)
	}
	if _, err := store.GetBatch(batchID); err != nil {
		t.Fatalf("GetBatch after failed metadata unlink: %v", err)
	}
	if got := store.UsedStorageBytes(); got != metaBytes {
		t.Fatalf("UsedStorageBytes after failed metadata unlink = %d, want %d", got, metaBytes)
	}
	assertStoredPathExists(t, metaPath, "terminal metadata after failed unlink")

	removeStoragePath = orig
	_, _ = store.SweepExpired(now.Add(2 * time.Hour))
	if _, err := store.GetBatch(batchID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch after retry err = %v, want ErrNotFound", err)
	}
	if got := store.UsedStorageBytes(); got != 0 {
		t.Fatalf("UsedStorageBytes after retry = %d, want 0", got)
	}
	assertStoredPathAbsent(t, metaPath, "terminal metadata after retry")
}

//nolint:gocyclo // sequential restart scenario covers within-grace, past-grace, and failed-unlink reload paths.
func TestStoreReloadPrunesTerminalMetadataPastGrace(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	now := time.Now()
	fresh := newTestBatchJob("batch_00000000000000b1", now)
	fresh.Status = StatusCompleted
	fresh.CompletedAt = now.Unix()
	active := newTestBatchJob("batch_00000000000000b2", now)
	active.ExpiresAt = now.Add(10 * time.Hour).Unix()
	for _, job := range []*Job{fresh, active} {
		if err := store.SaveBatch(job); err != nil {
			t.Fatalf("SaveBatch(%s): %v", job.ID, err)
		}
	}
	freshMeta := batchMetadataFileSize(t, store, fresh.ID)
	activeMeta := batchMetadataFileSize(t, store, active.ID)

	// Inside the grace window a restart keeps the terminal record and its charge.
	within, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("reload inside grace: %v", err)
	}
	if _, err := within.GetBatch(fresh.ID); err != nil {
		t.Fatalf("GetBatch fresh after reload inside grace: %v", err)
	}
	if got := within.UsedStorageBytes(); got != freshMeta+activeMeta {
		t.Fatalf("UsedStorageBytes inside grace = %d, want %d", got, freshMeta+activeMeta)
	}

	// Age the terminal timestamp past the grace window on disk and leave a stray WAL.
	stale := cloneJob(fresh)
	stale.CompletedAt = now.Add(-2 * time.Hour).Unix()
	stalePayload := mustBatchMetadataPayload(t, stale)
	if err := os.WriteFile(store.batchMetaPath(stale.ID), stalePayload, filePerm); err != nil {
		t.Fatalf("write stale metadata: %v", err)
	}
	strayWAL := []byte(`{"digest":"d1","embedding":""}` + "\n")
	if err := os.WriteFile(store.batchVectorsPath(stale.ID), strayWAL, filePerm); err != nil {
		t.Fatalf("write stray WAL: %v", err)
	}

	// A clean restart prunes the stale terminal metadata and its stray WAL, so
	// accounting exactly matches the files that remain.
	pruned, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("reload after grace: %v", err)
	}
	if _, err := pruned.GetBatch(stale.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch stale after grace reload err = %v, want ErrNotFound", err)
	}
	assertStoredPathAbsent(t, store.batchMetaPath(stale.ID), "stale terminal metadata after grace reload")
	assertStoredPathAbsent(t, store.batchVectorsPath(stale.ID), "stray WAL after grace reload")
	if _, err := pruned.GetBatch(active.ID); err != nil {
		t.Fatalf("GetBatch active after grace reload: %v", err)
	}
	if got := pruned.UsedStorageBytes(); got != activeMeta {
		t.Fatalf("UsedStorageBytes after grace reload = %d, want %d", got, activeMeta)
	}
	if got := totalBatchMetadataFileBytes(t, pruned); got != activeMeta {
		t.Fatalf("metadata files on disk = %d, want %d", got, activeMeta)
	}

	// A failed metadata unlink during reload still reaps the stray WAL but keeps
	// the record loaded and charged for its metadata so the next sweep retries.
	stuck := newTestBatchJob("batch_00000000000000b3", now)
	stuck.Status = StatusCompleted
	stuck.CompletedAt = now.Add(-2 * time.Hour).Unix()
	if err := pruned.SaveBatch(stuck); err != nil {
		t.Fatalf("SaveBatch(stuck): %v", err)
	}
	if err := os.WriteFile(store.batchVectorsPath(stuck.ID), strayWAL, filePerm); err != nil {
		t.Fatalf("write stuck stray WAL: %v", err)
	}
	stuckMetaPath := store.batchMetaPath(stuck.ID)
	sentinel := errors.New("injected unlink failure")
	orig := removeStoragePath
	removeStoragePath = func(path string) error {
		if path == stuckMetaPath {
			return sentinel
		}
		return orig(path)
	}
	failed, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	removeStoragePath = orig
	if err != nil {
		t.Fatalf("reload with failed unlink: %v", err)
	}
	if _, err := failed.GetBatch(stuck.ID); err != nil {
		t.Fatalf("GetBatch stuck after failed unlink reload: %v", err)
	}
	assertStoredPathAbsent(t, store.batchVectorsPath(stuck.ID), "stray WAL after failed unlink reload")
	wantFailed := activeMeta + batchMetadataFileSize(t, failed, stuck.ID)
	if got := failed.UsedStorageBytes(); got != wantFailed {
		t.Fatalf("UsedStorageBytes after failed unlink reload = %d, want %d", got, wantFailed)
	}
	_, _ = failed.SweepExpired(now.Add(3 * time.Hour))
	if _, err := failed.GetBatch(stuck.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch stuck after sweep err = %v, want ErrNotFound", err)
	}
	assertStoredPathAbsent(t, stuckMetaPath, "stuck terminal metadata after sweep retry")
	if got := failed.UsedStorageBytes(); got != activeMeta {
		t.Fatalf("UsedStorageBytes after sweep retry = %d, want %d", got, activeMeta)
	}
}

func TestStoreTerminalMetadataChurnDoesNotGrowQuota(t *testing.T) {
	now := time.Unix(1700000000, 0)
	probe := newTestBatchJob("batch_00000000000000c1", now)
	probe.Status = StatusFailed
	probe.FailedAt = now.Unix()
	probeMeta := int64(len(mustBatchMetadataPayload(t, probe)))
	// Quota fits three terminal records: without reclamation the fourth churn
	// iteration would be rejected and usage would ratchet up with every batch.
	store, err := NewStoreWithQuota(t.TempDir(), time.Hour, probeMeta*3)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	const churn = 12
	for i := range churn {
		job := newTestBatchJob(fmt.Sprintf("batch_%016x", 0x100+i), now)
		job.Status = StatusFailed
		job.FailedAt = now.Unix()
		if err := store.SaveBatch(job); err != nil {
			t.Fatalf("SaveBatch iteration %d: %v", i, err)
		}
		if expired, _ := store.SweepExpired(now.Add(2 * time.Hour)); expired != 0 {
			t.Fatalf("SweepExpired iteration %d = %d, want 0", i, expired)
		}
		if got := store.UsedStorageBytes(); got != 0 {
			t.Fatalf("UsedStorageBytes after sweep iteration %d = %d, want 0", i, got)
		}
		if batches := store.ListBatches(); len(batches) != 0 {
			t.Fatalf("ListBatches after sweep iteration %d = %+v, want empty", i, batches)
		}
	}
	if got := totalBatchMetadataFileBytes(t, store); got != 0 {
		t.Fatalf("metadata files on disk after churn = %d, want 0", got)
	}
	if got := store.UsedStorageBytes(); got != 0 {
		t.Fatalf("UsedStorageBytes after churn = %d, want 0", got)
	}
}

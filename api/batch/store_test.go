package batch

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	if err := store.AppendVectors(batchID, []VectorCheckpoint{
		{Digest: "abc", Embedding: "AAAA"},
		{Digest: "def", Embedding: "BBBB"},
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

	vecs, err := store.LoadVectors(batchID)
	if err != nil {
		t.Fatalf("LoadVectors error: %v", err)
	}
	if len(vecs) != 2 || vecs["abc"] != "AAAA" || vecs["def"] != "BBBB" {
		t.Fatalf("loaded vectors = %#v, want 2 intact records", vecs)
	}

	// Appending after a torn tail without trailing newline must not corrupt the next record.
	if err := store.AppendVectors(batchID, []VectorCheckpoint{
		{Digest: "ghi", Embedding: "CCCC"},
	}); err != nil {
		t.Fatalf("AppendVectors after torn tail: %v", err)
	}
	vecsAfter, err := store.LoadVectors(batchID)
	if err != nil {
		t.Fatalf("LoadVectors after re-append: %v", err)
	}
	if len(vecsAfter) != 3 || vecsAfter["ghi"] != "CCCC" {
		t.Fatalf("loaded vectors after torn-tail append = %#v, want 3 intact records including ghi", vecsAfter)
	}
}

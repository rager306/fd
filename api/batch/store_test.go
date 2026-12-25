package batch

import (
	"bytes"
	"errors"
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

	// Reload preserves WAL byte usage and lazy reader decodes d1 cleanly.
	reloaded, err := NewStoreWithQuota(dir, time.Hour, 10000)
	if err != nil {
		t.Fatalf("reload walStore: %v", err)
	}
	if reloaded.UsedStorageBytes() != walUsed {
		t.Fatalf("reloaded WAL UsedStorageBytes = %d, want %d", reloaded.UsedStorageBytes(), walUsed)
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
	// AppendVectors on a terminal batch must fail with ErrInvalidState.
	if expired, _ := reloaded.SweepExpired(now.Add(2 * time.Hour)); expired != 1 {
		t.Fatalf("SweepExpired = %d, want 1", expired)
	}
	if reloaded.UsedStorageBytes() != 0 {
		t.Fatalf("UsedStorageBytes after SweepExpired = %d, want 0", reloaded.UsedStorageBytes())
	}
	if err := reloaded.AppendVectors(batchID, []VectorCheckpoint{{Digest: "d3", Embedding: enc1}}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("AppendVectors on expired batch err = %v, want ErrInvalidState", err)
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

func TestStoreCreateGeneratedFileForBatchDirSyncFailure(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	store := mustNewTestStore(t, dir, now)

	tmp, err := store.TempFile("gen")
	if err != nil {
		t.Fatalf("TempFile: %v", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString("{\"ok\":true}\n"); err != nil {
		_ = tmp.Close()
		t.Fatalf("write temp file: %v", err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatalf("close temp file: %v", err)
	}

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
	if got := store.UsedStorageBytes(); got != 0 {
		t.Fatalf("UsedStorageBytes = %d, want 0", got)
	}
	if files := store.ListFiles(); len(files) != 0 {
		t.Fatalf("ListFiles count = %d, want 0", len(files))
	}
	entries, err := os.ReadDir(store.filesDir)
	if err != nil {
		t.Fatalf("ReadDir(filesDir): %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("filesDir entries after dir sync failure = %v, want empty", names)
	}

	// Also verify metadata dir-sync failure after content rename/sync succeeds
	// rolls back both metadata and content with no file record or quota charge.
	tmp2, err := store.TempFile("gen")
	if err != nil {
		t.Fatalf("TempFile 2: %v", err)
	}
	tmpPath2 := tmp2.Name()
	if _, err := tmp2.WriteString("{\"ok\":true}\n"); err != nil {
		_ = tmp2.Close()
		t.Fatalf("write temp file 2: %v", err)
	}
	if err := tmp2.Close(); err != nil {
		t.Fatalf("close temp file 2: %v", err)
	}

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
	if got := store.UsedStorageBytes(); got != 0 {
		t.Fatalf("UsedStorageBytes after metadata sync failure = %d, want 0", got)
	}
	if files := store.ListFiles(); len(files) != 0 {
		t.Fatalf("ListFiles count after metadata sync failure = %d, want 0", len(files))
	}
	entries, err = os.ReadDir(store.filesDir)
	if err != nil {
		t.Fatalf("ReadDir(filesDir) after metadata sync failure: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("filesDir entries after metadata sync failure = %v, want empty", names)
	}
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
	if cloned.Errors == nil {
		t.Fatal("cloneJob dropped Errors")
	}
	if cloned.Errors.Object != ObjectList || cloned.Errors.TotalErrors != 75 || !cloned.Errors.Truncated {
		t.Fatalf("cloneJob Errors = %+v, want object=%q total_errors=75 truncated=true", cloned.Errors, ObjectList)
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
	if got.Errors == nil || got.Errors.TotalErrors != 75 || !got.Errors.Truncated {
		t.Fatalf("GetBatch Errors = %+v, want total_errors=75 truncated=true", got.Errors)
	}

	updated, err := store.UpdateBatch(batchID, func(b *Job) error {
		b.Errors.TotalErrors = 80
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateBatch: %v", err)
	}
	if updated.Errors == nil || updated.Errors.TotalErrors != 80 || !updated.Errors.Truncated {
		t.Fatalf("UpdateBatch Errors = %+v, want total_errors=80 truncated=true", updated.Errors)
	}
	gotAfter, err := store.GetBatch(batchID)
	if err != nil {
		t.Fatalf("GetBatch after update: %v", err)
	}
	if gotAfter.Errors == nil || gotAfter.Errors.TotalErrors != 80 || !gotAfter.Errors.Truncated {
		t.Fatalf("GetBatch after update Errors = %+v, want total_errors=80 truncated=true", gotAfter.Errors)
	}
}

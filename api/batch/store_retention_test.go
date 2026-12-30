package batch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fd-api/embed"
)

// mustOpenQuotaStore opens dir under a quota of quota bytes and pins the store
// clock to now. Stores a test reopens directly keep the real clock, so reload
// pruning is judged against the wall clock.
func mustOpenQuotaStore(t *testing.T, dir string, quota int64, now time.Time) *Store {
	t.Helper()
	store, err := NewStoreWithQuota(dir, time.Hour, quota)
	if err != nil {
		t.Fatalf("NewStoreWithQuota: %v", err)
	}
	store.now = func() time.Time { return now }
	return store
}

// assertUsedStorage checks the store's charged bytes; phase labels the step.
func assertUsedStorage(t *testing.T, store *Store, want int64, phase string) {
	t.Helper()
	if got := store.UsedStorageBytes(); got != want {
		t.Fatalf("UsedStorageBytes %s = %d, want %d", phase, got, want)
	}
}

// base64VectorCheckpoint returns the d1 checkpoint holding the deterministic
// vector for text in the base64 wire encoding the WAL stores.
func base64VectorCheckpoint(text string) VectorCheckpoint {
	vec := newDeterministicEmbedder().vectorFor(text)
	return VectorCheckpoint{Digest: "d1", Embedding: embed.EncodeEmbedding(vec, embed.EncodingFormatBase64)}
}

// failStoragePathRemoval makes removing path fail with an injected error until
// restore runs, delegating every other removal. The hook is also dropped at
// cleanup so a failed assertion cannot leak it into later tests.
func failStoragePathRemoval(t *testing.T, path string) (restore func()) {
	t.Helper()
	orig := removeStoragePath
	sentinel := errors.New("injected unlink failure")
	removeStoragePath = func(p string) error {
		if p == path {
			return sentinel
		}
		return orig(p)
	}
	restore = func() { removeStoragePath = orig }
	t.Cleanup(restore)
	return restore
}

// seedTerminalBatchWithStrayWAL saves an in_progress batch, appends one WAL
// record, then moves it to status, letting stamp record now as the terminal
// timestamp. The WAL is left on disk, as after a crash between the terminal
// transition and WAL removal. It returns the stranded WAL size.
func seedTerminalBatchWithStrayWAL(t *testing.T, store *Store, batchID string, now time.Time, status Status, stamp func(*Job, int64)) int64 {
	t.Helper()
	if err := store.SaveBatch(newTestBatchJob(batchID, now)); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}
	if err := store.AppendVectors(batchID, []VectorCheckpoint{base64VectorCheckpoint("stray-wal-" + batchID)}); err != nil {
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

// terminalSweepFixture pairs a terminal batch carrying a stray WAL with a
// non-terminal peer, so a sweep can prove only the terminal record is reclaimed.
type terminalSweepFixture struct {
	store      *Store
	batchID    string
	activeID   string
	activeMeta int64
	metaBytes  int64
}

// seedTerminalSweepFixture stores a batch moved to status (stamped through
// stamp) next to a non-terminal peer that must keep its charge throughout.
func seedTerminalSweepFixture(t *testing.T, now time.Time, i int, status Status, stamp func(*Job, int64)) terminalSweepFixture {
	t.Helper()
	f := terminalSweepFixture{
		store:    mustOpenQuotaStore(t, t.TempDir(), 1<<20, now),
		batchID:  fmt.Sprintf("batch_%016x", 0x70+i),
		activeID: fmt.Sprintf("batch_%016x", 0x80+i),
	}
	active := newTestBatchJob(f.activeID, now)
	active.ExpiresAt = now.Add(10 * time.Hour).Unix()
	if err := f.store.SaveBatch(active); err != nil {
		t.Fatalf("SaveBatch(active): %v", err)
	}
	f.activeMeta = batchMetadataFileSize(t, f.store, active.ID)
	walBytes := seedTerminalBatchWithStrayWAL(t, f.store, f.batchID, now, status, stamp)
	f.metaBytes = batchMetadataFileSize(t, f.store, f.batchID)
	assertUsedStorage(t, f.store, f.activeMeta+f.metaBytes+walBytes, "before sweep")
	return f
}

// assertTerminalMetadataKeptInsideGrace sweeps before retention elapses: only
// the stray WAL is reclaimed; the record, its file, and its charge stay.
func assertTerminalMetadataKeptInsideGrace(t *testing.T, f terminalSweepFixture, now time.Time) {
	t.Helper()
	if expired, removed := f.store.SweepExpired(now.Add(59 * time.Minute)); expired != 0 || removed != 0 {
		t.Fatalf("SweepExpired inside grace = (%d, %d), want (0, 0)", expired, removed)
	}
	assertUsedStorage(t, f.store, f.activeMeta+f.metaBytes, "inside grace")
	if _, err := f.store.GetBatch(f.batchID); err != nil {
		t.Fatalf("GetBatch inside grace: %v", err)
	}
	assertStoredPathExists(t, f.store.batchMetaPath(f.batchID), "terminal metadata inside grace")
}

// assertTerminalMetadataReclaimedAfterGrace sweeps at terminal + retention: the
// metadata file, record, and charge go while the non-terminal peer is untouched.
func assertTerminalMetadataReclaimedAfterGrace(t *testing.T, f terminalSweepFixture, now time.Time) {
	t.Helper()
	if expired, removed := f.store.SweepExpired(now.Add(time.Hour)); expired != 0 || removed != 0 {
		t.Fatalf("SweepExpired at grace boundary = (%d, %d), want (0, 0)", expired, removed)
	}
	if _, err := f.store.GetBatch(f.batchID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch after grace err = %v, want ErrNotFound", err)
	}
	assertStoredPathAbsent(t, f.store.batchMetaPath(f.batchID), "terminal metadata after grace")
	assertUsedStorage(t, f.store, f.activeMeta, "after grace")
	if _, err := f.store.GetBatch(f.activeID); err != nil {
		t.Fatalf("non-terminal batch lost after sweep: %v", err)
	}
}

// assertTerminalMetadataSweepIdempotent sweeps again later: nothing is left to
// reclaim and the charge is unchanged.
func assertTerminalMetadataSweepIdempotent(t *testing.T, f terminalSweepFixture, now time.Time) {
	t.Helper()
	if expired, _ := f.store.SweepExpired(now.Add(2 * time.Hour)); expired != 0 {
		t.Fatalf("idempotent sweep = %d, want 0", expired)
	}
	assertUsedStorage(t, f.store, f.activeMeta, "after idempotent sweep")
}

// Every terminal status keeps its metadata inside the grace window, loses it
// at terminal timestamp + retention, and is left alone by later sweeps.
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
			f := seedTerminalSweepFixture(t, now, i, tc.status, tc.stamp)
			assertTerminalMetadataKeptInsideGrace(t, f, now)
			assertTerminalMetadataReclaimedAfterGrace(t, f, now)
			assertTerminalMetadataSweepIdempotent(t, f, now)
		})
	}
}

func TestStoreSweepExpiredKeepsTerminalMetadataWithoutTimestamp(t *testing.T) {
	now := time.Unix(1700000000, 0)
	store := mustOpenQuotaStore(t, t.TempDir(), 1<<20, now)
	// Legacy metadata that reached a terminal state without recording when.
	const batchID = "batch_0000000000000091"
	seedTerminalBatchWithStrayWAL(t, store, batchID, now, StatusFailed, func(*Job, int64) {})
	metaBytes := batchMetadataFileSize(t, store, batchID)
	if expired, _ := store.SweepExpired(now.Add(365 * 24 * time.Hour)); expired != 0 {
		t.Fatalf("SweepExpired = %d, want 0", expired)
	}
	if _, err := store.GetBatch(batchID); err != nil {
		t.Fatalf("untimestamped terminal metadata pruned: %v", err)
	}
	assertUsedStorage(t, store, metaBytes, "for untimestamped metadata")
}

func TestStoreSweepExpiredTerminalMetadataUnlinkFailureKeepsCharge(t *testing.T) {
	now := time.Unix(1700000000, 0)
	store := mustOpenQuotaStore(t, t.TempDir(), 1<<20, now)
	const batchID = "batch_00000000000000a1"
	seedTerminalBatchWithStrayWAL(t, store, batchID, now, StatusFailed, func(b *Job, ts int64) { b.FailedAt = ts })
	metaBytes := batchMetadataFileSize(t, store, batchID)
	sweepAt := now.Add(2 * time.Hour)

	restore := failStoragePathRemoval(t, store.batchMetaPath(batchID))
	assertSweepKeepsMetadataWhenUnlinkFails(t, sweepUnlinkWant{store: store, batchID: batchID, sweepAt: sweepAt, metaBytes: metaBytes})
	// With the unlink working again the next sweep reclaims the record.
	restore()
	assertSweepRetryReclaimsTerminalMetadata(t, sweepRetryWant{store: store, batchID: batchID, sweepAt: sweepAt})
}

type sweepUnlinkWant struct {
	store     *Store
	batchID   string
	sweepAt   time.Time
	metaBytes int64
}

// assertSweepKeepsMetadataWhenUnlinkFails sweeps at sweepAt while the metadata
// unlink fails: the stray WAL is gone but the record, its file, and its charge
// remain so the next sweep can retry.
func assertSweepKeepsMetadataWhenUnlinkFails(t *testing.T, w sweepUnlinkWant) {
	t.Helper()
	if expired, removed := w.store.SweepExpired(w.sweepAt); expired != 0 || removed != 0 {
		t.Fatalf("SweepExpired with unlink failure = (%d, %d), want (0, 0)", expired, removed)
	}
	if size, err := w.store.VectorWALSize(w.batchID); err != nil || size != 0 {
		t.Fatalf("WAL size after sweep = %d (err=%v), want 0", size, err)
	}
	if _, err := w.store.GetBatch(w.batchID); err != nil {
		t.Fatalf("GetBatch after failed metadata unlink: %v", err)
	}
	assertUsedStorage(t, w.store, w.metaBytes, "after failed metadata unlink")
	assertStoredPathExists(t, w.store.batchMetaPath(w.batchID), "terminal metadata after failed unlink")
}

type sweepRetryWant struct {
	store    *Store
	batchID  string
	sweepAt  time.Time
	wantUsed int64
}

// assertSweepRetryReclaimsTerminalMetadata sweeps at sweepAt once the metadata
// can be unlinked: the record, its file, and its charge are gone.
func assertSweepRetryReclaimsTerminalMetadata(t *testing.T, w sweepRetryWant) {
	t.Helper()
	_, _ = w.store.SweepExpired(w.sweepAt)
	if _, err := w.store.GetBatch(w.batchID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch after retry err = %v, want ErrNotFound", err)
	}
	assertStoredPathAbsent(t, w.store.batchMetaPath(w.batchID), "terminal metadata after retry")
	assertUsedStorage(t, w.store, w.wantUsed, "after retry")
}

type batchSaveSpec struct {
	store       *Store
	id          string
	now         time.Time
	completedAt time.Time
}

// saveCompletedBatch stores a completed batch whose CompletedAt is
// spec.completedAt and returns its charged metadata size.
func saveCompletedBatch(t *testing.T, spec batchSaveSpec) int64 {
	t.Helper()
	job := newTestBatchJob(spec.id, spec.now)
	job.Status = StatusCompleted
	job.CompletedAt = spec.completedAt.Unix()
	if err := spec.store.SaveBatch(job); err != nil {
		t.Fatalf("SaveBatch(%s): %v", spec.id, err)
	}
	return batchMetadataFileSize(t, spec.store, spec.id)
}

// saveActiveBatch stores a non-terminal batch expiring 10h after now and
// returns its charged metadata size.
func saveActiveBatch(t *testing.T, store *Store, id string, now time.Time) int64 {
	t.Helper()
	job := newTestBatchJob(id, now)
	job.ExpiresAt = now.Add(10 * time.Hour).Unix()
	if err := store.SaveBatch(job); err != nil {
		t.Fatalf("SaveBatch(%s): %v", id, err)
	}
	return batchMetadataFileSize(t, store, id)
}

// writeStrayVectorWAL leaves an orphan WAL record on disk for batchID, as after
// a crash between the terminal transition and WAL removal.
func writeStrayVectorWAL(t *testing.T, store *Store, batchID string) {
	t.Helper()
	strayWAL := []byte(`{"digest":"d1","embedding":""}` + "\n")
	if err := os.WriteFile(store.batchVectorsPath(batchID), strayWAL, filePerm); err != nil {
		t.Fatalf("write stray WAL %s: %v", batchID, err)
	}
}

type reloadPruneWant struct {
	store       *Store
	batchID     string
	wantUsed    int64
	wantBatches int
}

// assertReloadPrunedTerminalMetadata verifies a restarted store dropped the
// terminal batch's record and file: only w.wantUsed bytes and w.wantBatches
// records remain.
func assertReloadPrunedTerminalMetadata(t *testing.T, w reloadPruneWant) {
	t.Helper()
	assertUsedStorage(t, w.store, w.wantUsed, "after grace reload")
	if _, err := w.store.GetBatch(w.batchID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch %s after grace reload err = %v, want ErrNotFound", w.batchID, err)
	}
	assertStoredPathAbsent(t, w.store.batchMetaPath(w.batchID), "terminal metadata after grace reload")
	if batches := w.store.ListBatches(); len(batches) != w.wantBatches {
		t.Fatalf("ListBatches after grace reload = %+v, want %d batches", batches, w.wantBatches)
	}
}

func TestStoreReloadKeepsTerminalMetadataInsideGrace(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	store := mustOpenQuotaStore(t, dir, 1<<20, now)
	const terminalID, activeID = "batch_00000000000000b1", "batch_00000000000000b2"
	terminalMeta := saveCompletedBatch(t, batchSaveSpec{store: store, id: terminalID, now: now, completedAt: now})
	activeMeta := saveActiveBatch(t, store, activeID, now)

	// Inside the grace window a restart keeps the terminal record and its charge.
	within, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("reload inside grace: %v", err)
	}
	if _, err := within.GetBatch(terminalID); err != nil {
		t.Fatalf("GetBatch fresh after reload inside grace: %v", err)
	}
	assertUsedStorage(t, within, terminalMeta+activeMeta, "inside grace")
}

func TestStoreReloadPrunesTerminalMetadataPastGrace(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	store := mustOpenQuotaStore(t, dir, 1<<20, now)
	const staleID, activeID = "batch_00000000000000b1", "batch_00000000000000b2"
	// Age the terminal timestamp past the grace window and leave a stray WAL.
	saveCompletedBatch(t, batchSaveSpec{store: store, id: staleID, now: now, completedAt: now.Add(-2 * time.Hour)})
	activeMeta := saveActiveBatch(t, store, activeID, now)
	writeStrayVectorWAL(t, store, staleID)

	// A clean restart prunes the stale terminal metadata and its stray WAL, so
	// accounting exactly matches the files that remain.
	pruned, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("reload after grace: %v", err)
	}
	assertReloadPrunedTerminalMetadata(t, reloadPruneWant{store: pruned, batchID: staleID, wantUsed: activeMeta, wantBatches: 1})
	assertStoredPathAbsent(t, pruned.batchVectorsPath(staleID), "stray WAL after grace reload")
	if _, err := pruned.GetBatch(activeID); err != nil {
		t.Fatalf("GetBatch active after grace reload: %v", err)
	}
	if got := totalBatchMetadataFileBytes(t, pruned); got != activeMeta {
		t.Fatalf("metadata files on disk = %d, want %d", got, activeMeta)
	}
}

func TestStoreReloadKeepsTerminalMetadataChargedWhenUnlinkFails(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	store := mustOpenQuotaStore(t, dir, 1<<20, now)
	const stuckID, activeID = "batch_00000000000000b3", "batch_00000000000000b2"
	activeMeta := saveActiveBatch(t, store, activeID, now)
	saveCompletedBatch(t, batchSaveSpec{store: store, id: stuckID, now: now, completedAt: now.Add(-2 * time.Hour)})
	writeStrayVectorWAL(t, store, stuckID)

	// A failed metadata unlink during reload still reaps the stray WAL but keeps
	// the record loaded and charged for its metadata so the next sweep retries.
	restore := failStoragePathRemoval(t, store.batchMetaPath(stuckID))
	failed, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	restore()
	if err != nil {
		t.Fatalf("reload with failed unlink: %v", err)
	}
	if _, err := failed.GetBatch(stuckID); err != nil {
		t.Fatalf("GetBatch stuck after failed unlink reload: %v", err)
	}
	assertStoredPathAbsent(t, failed.batchVectorsPath(stuckID), "stray WAL after failed unlink reload")
	assertUsedStorage(t, failed, activeMeta+batchMetadataFileSize(t, failed, stuckID), "after failed unlink reload")
	assertSweepRetryReclaimsTerminalMetadata(t, sweepRetryWant{store: failed, batchID: stuckID, sweepAt: now.Add(3 * time.Hour), wantUsed: activeMeta})
}

type walUnlinkFailureWant struct {
	store    *Store
	batchID  string
	walBytes int64
	phase    string
}

// assertWALFailureKeepsTerminalBatchAndWAL checks that while the WAL unlink
// fails the terminal record, its metadata, and its stray WAL all stay on disk
// and charged.
func assertWALFailureKeepsTerminalBatchAndWAL(t *testing.T, w walUnlinkFailureWant) {
	t.Helper()
	job, err := w.store.GetBatch(w.batchID)
	if err != nil {
		t.Fatalf("GetBatch %s: %v", w.phase, err)
	}
	if !job.Status.IsTerminal() {
		t.Fatalf("batch status %s = %v, want terminal", w.phase, job.Status)
	}
	assertStoredPathExists(t, w.store.batchVectorsPath(w.batchID), "stray WAL "+w.phase)
	assertStoredPathExists(t, w.store.batchMetaPath(w.batchID), "terminal metadata "+w.phase)
	metaBytes := batchMetadataFileSize(t, w.store, w.batchID)
	assertUsedStorage(t, w.store, metaBytes+w.walBytes, w.phase)
	walSize, err := w.store.VectorWALSize(w.batchID)
	if err != nil {
		t.Fatalf("VectorWALSize %s err = %v, want %d > 0", w.phase, err, w.walBytes)
	}
	if walSize != w.walBytes {
		t.Fatalf("VectorWALSize %s = %d, want %d", w.phase, walSize, w.walBytes)
	}
	if walSize <= 0 {
		t.Fatalf("VectorWALSize %s = %d, want > 0", w.phase, walSize)
	}
}

// TestStoreSweepExpiredWALUnlinkFailureKeepsWALAccounted: a terminal batch past
// grace whose stray WAL cannot be unlinked keeps both files charged, a reload
// still charges the WAL, and a retry sweep reclaims both once unlink succeeds.
func TestStoreSweepExpiredWALUnlinkFailureKeepsWALAccounted(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	store := mustOpenQuotaStore(t, dir, 1<<20, now)
	const batchID = "batch_00000000000000e1"
	walBytes := seedTerminalBatchWithStrayWAL(t, store, batchID, now, StatusFailed,
		func(b *Job, _ int64) { b.FailedAt = now.Add(-2 * time.Hour).Unix() })
	walPath := store.batchVectorsPath(batchID)
	restore := failStoragePathRemoval(t, walPath)

	// First sweep while the WAL unlink fails: the metadata must survive so the
	// WAL stays accounted.
	if expired, removed := store.SweepExpired(now); expired != 0 || removed != 0 {
		t.Fatalf("SweepExpired with WAL unlink failure = (%d, %d), want (0, 0)", expired, removed)
	}
	assertWALFailureKeepsTerminalBatchAndWAL(t, walUnlinkFailureWant{
		store: store, batchID: batchID, walBytes: walBytes, phase: "after failed WAL unlink",
	})

	// Reload while the WAL unlink still fails: the terminal metadata loads
	// together with the stray WAL, so the orphan WAL is not dropped from
	// accounting.
	reloaded, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("reload with failed WAL unlink: %v", err)
	}
	assertWALFailureKeepsTerminalBatchAndWAL(t, walUnlinkFailureWant{
		store: reloaded, batchID: batchID, walBytes: walBytes, phase: "after reload with failed WAL unlink",
	})

	// Once the unlink succeeds the next sweep reclaims the WAL and metadata.
	restore()
	if expired, removed := reloaded.SweepExpired(time.Now()); expired != 0 || removed != 0 {
		t.Fatalf("SweepExpired retry = (%d, %d), want (0, 0)", expired, removed)
	}
	if _, err := reloaded.GetBatch(batchID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBatch after WAL unlink retry err = %v, want ErrNotFound", err)
	}
	assertStoredPathAbsent(t, reloaded.batchVectorsPath(batchID), "stray WAL after retry")
	assertStoredPathAbsent(t, reloaded.batchMetaPath(batchID), "terminal metadata after retry")
	assertUsedStorage(t, reloaded, 0, "after WAL unlink retry")
}

// TestStoreReloadPrunesSweptExpiredBatchAfterGrace: a batch SweepExpired marked
// expired keeps its metadata charged inside the grace window, but a restart
// once the grace has elapsed prunes it so accounting matches the directory.
func TestStoreReloadPrunesSweptExpiredBatchAfterGrace(t *testing.T) {
	now := time.Unix(1700000000, 0)
	dir := t.TempDir()
	store := mustOpenQuotaStore(t, dir, 1<<20, now)
	const batchID = "batch_00000000000000d1"
	if err := store.SaveBatch(newTestBatchJob(batchID, now)); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}
	if err := store.AppendVectors(batchID, []VectorCheckpoint{base64VectorCheckpoint("swept-expired")}); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	// Sweeping past ExpiresAt expires the batch and reclaims its WAL while the
	// expired metadata stays charged inside the retention grace window.
	if expired, _ := store.SweepExpired(now.Add(2 * time.Hour)); expired != 1 {
		t.Fatalf("SweepExpired = %d, want 1", expired)
	}
	assertUsedStorage(t, store, batchMetadataFileSize(t, store, batchID), "after SweepExpired")

	// A restart years after ExpiredAt is past the 1h grace: loadBatches prunes
	// the expired metadata so restart accounting matches the empty directory.
	swept, err := NewStoreWithQuota(dir, time.Hour, 1<<20)
	if err != nil {
		t.Fatalf("reload after SweepExpired: %v", err)
	}
	assertReloadPrunedTerminalMetadata(t, reloadPruneWant{store: swept, batchID: batchID})
}

func TestStoreTerminalMetadataChurnDoesNotGrowQuota(t *testing.T) {
	now := time.Unix(1700000000, 0)
	probe := newTestBatchJob("batch_00000000000000c1", now)
	probe.Status = StatusFailed
	probe.FailedAt = now.Unix()
	probeMeta := int64(len(mustBatchMetadataPayload(t, probe)))
	// Quota fits three terminal records: without reclamation the fourth churn
	// iteration would be rejected and usage would ratchet up with every batch.
	store := mustOpenQuotaStore(t, t.TempDir(), probeMeta*3, now)
	const churn = 12
	for i := range churn {
		assertChurnedTerminalBatchReclaimed(t, store, now, i)
	}
	assertUsedStorage(t, store, 0, "after churn")
	if got := totalBatchMetadataFileBytes(t, store); got != 0 {
		t.Fatalf("metadata files on disk after churn = %d, want 0", got)
	}
}

// assertChurnedTerminalBatchReclaimed saves the i-th failed batch and sweeps
// past its grace: the record, its file, and its charge are all gone.
func assertChurnedTerminalBatchReclaimed(t *testing.T, store *Store, now time.Time, i int) {
	t.Helper()
	job := newTestBatchJob(fmt.Sprintf("batch_%016x", 0x100+i), now)
	job.Status = StatusFailed
	job.FailedAt = now.Unix()
	if err := store.SaveBatch(job); err != nil {
		t.Fatalf("SaveBatch iteration %d: %v", i, err)
	}
	if expired, _ := store.SweepExpired(now.Add(2 * time.Hour)); expired != 0 {
		t.Fatalf("SweepExpired iteration %d = %d, want 0", i, expired)
	}
	assertUsedStorage(t, store, 0, fmt.Sprintf("after sweep iteration %d", i))
	if batches := store.ListBatches(); len(batches) != 0 {
		t.Fatalf("ListBatches after sweep iteration %d = %+v, want empty", i, batches)
	}
}

type walReloadWant struct {
	dir     string
	batchID string
	walUsed int64
	want    []float32
}

// assertWALReloadKeepsUsageAndDecodes reopens w.dir and checks the WAL and
// metadata charges survive the restart and the lazy reader decodes the first
// element of w.want from checkpoint d1.
func assertWALReloadKeepsUsageAndDecodes(t *testing.T, w walReloadWant) {
	t.Helper()
	reloaded, err := NewStoreWithQuota(w.dir, time.Hour, 10000)
	if err != nil {
		t.Fatalf("reload walStore: %v", err)
	}
	if got := reloaded.UsedStorageBytes(); got != w.walUsed {
		t.Fatalf("reloaded UsedStorageBytes = %d, want %d", got, w.walUsed)
	}
	reader, err := reloaded.OpenVectorWALReader(w.batchID)
	if err != nil {
		t.Fatalf("OpenVectorWALReader: %v", err)
	}
	defer func() { _ = reader.Close() }()
	got, ok := reader.Get("d1")
	if !ok {
		t.Fatalf("reader.Get(d1) missing")
	}
	if len(got) != CanonicalDim {
		t.Fatalf("reader.Get(d1) len = %d, want %d", len(got), CanonicalDim)
	}
	if got[0] != w.want[0] {
		t.Fatalf("reader.Get(d1)[0] = %v, want %v", got[0], w.want[0])
	}
}

// assertSweepReclaimsWALAndKeepsGraceMetadata reopens dir and sweeps the batch
// expired: the WAL is deleted and its bytes reclaimed while the expired batch
// metadata stays charged inside the retention grace window. It returns the
// swept store for follow-up assertions.
func assertSweepReclaimsWALAndKeepsGraceMetadata(t *testing.T, dir, batchID string, now time.Time) *Store {
	t.Helper()
	reloaded, err := NewStoreWithQuota(dir, time.Hour, 10000)
	if err != nil {
		t.Fatalf("reload for sweep: %v", err)
	}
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
	return reloaded
}

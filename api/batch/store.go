package batch

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	fileIDPrefix  = "file_"
	batchIDPrefix = "batch_"
	idRandomBytes = 8 // 16 lowercase hex chars

	dirPerm  = 0o700
	filePerm = 0o600
)

// Store provides crash-safe, disk-backed Claim-Check persistence for batch
// files, batch job metadata, and per-digest vector checkpoints using atomic
// POSIX temp+fsync+rename writes (zero CGO, zero external dependencies).
type Store struct {
	rootDir         string
	filesDir        string
	batchesDir      string
	retention       time.Duration
	maxStorageBytes int64
	now             func() time.Time

	mu             sync.RWMutex
	files          map[string]*FileObject
	batches        map[string]*Job
	walBytes       map[string]int64
	batchMetaBytes map[string]int64
	usedBytes      int64
}

// NewStore opens or initializes a persistent batch store under rootDir with
// DefaultMaxStorageBytes global quota, cleans stray temp files, and loads
// existing file and batch metadata.
func NewStore(rootDir string, retention time.Duration) (*Store, error) {
	return NewStoreWithQuota(rootDir, retention, DefaultMaxStorageBytes)
}

// NewStoreWithQuota opens or initializes a persistent batch store under rootDir
// enforcing maxStorageBytes across stored files and vector WALs (<=0 uses
// DefaultMaxStorageBytes).
func NewStoreWithQuota(rootDir string, retention time.Duration, maxStorageBytes int64) (*Store, error) {
	cleanRoot := filepath.Clean(strings.TrimSpace(rootDir))
	if cleanRoot == "" || cleanRoot == "." {
		return nil, fmt.Errorf("batch storage directory is required")
	}
	if retention <= 0 {
		retention = DefaultRetention
	}
	if maxStorageBytes <= 0 {
		maxStorageBytes = DefaultMaxStorageBytes
	}
	filesDir := filepath.Join(cleanRoot, "files")
	batchesDir := filepath.Join(cleanRoot, "batches")
	for _, dir := range []string{cleanRoot, filesDir, batchesDir} {
		if err := os.MkdirAll(dir, dirPerm); err != nil {
			return nil, fmt.Errorf("create batch dir %s: %w", dir, err)
		}
	}

	s := &Store{
		rootDir:         cleanRoot,
		filesDir:        filesDir,
		batchesDir:      batchesDir,
		retention:       retention,
		maxStorageBytes: maxStorageBytes,
		now:             time.Now,
		files:           make(map[string]*FileObject),
		batches:         make(map[string]*Job),
		walBytes:        make(map[string]int64),
		batchMetaBytes:  make(map[string]int64),
	}
	if err := s.loadAll(); err != nil {
		return nil, err
	}
	return s, nil
}

// UsedStorageBytes returns the tracked byte footprint of stored files, vector
// WALs, and batch metadata. Terminal batch metadata stops being charged once
// its retention grace has elapsed and SweepExpired or a reload reclaims it.
func (s *Store) UsedStorageBytes() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.usedBytes
}

// MaxStorageBytes returns the configured global storage quota in bytes.
func (s *Store) MaxStorageBytes() int64 {
	return s.maxStorageBytes
}

func (s *Store) remainingQuotaLocked() int64 {
	if s.maxStorageBytes <= 0 {
		return 0
	}
	return max(s.maxStorageBytes-s.usedBytes, 0)
}

// RemainingVectorWALBytes returns the bytes available for new vector WAL
// records under the global storage quota, without crediting any batch's
// existing WAL bytes. Returns 0 when no quota is set.
func (s *Store) RemainingVectorWALBytes() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.remainingQuotaLocked()
}

// ReserveStorageBytes atomically charges n bytes against the global storage
// quota for a temporary buffer that is not tracked as a stored file, such as
// an in-flight ingest spool. It returns ErrStorageQuotaExceeded when the
// reservation would exceed the quota; callers must release the charge via
// ReleaseStorageBytes when the buffer is removed.
func (s *Store) ReserveStorageBytes(n int64) error {
	if n <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.maxStorageBytes > 0 {
		if available := max(s.maxStorageBytes-s.usedBytes, 0); n > available {
			return fmt.Errorf("%w: %d bytes requested, %d available", ErrStorageQuotaExceeded, n, available)
		}
	}
	s.usedBytes += n
	return nil
}

// ReleaseStorageBytes returns bytes previously charged by ReserveStorageBytes.
func (s *Store) ReleaseStorageBytes(n int64) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usedBytes = max(s.usedBytes-n, 0)
}

// RemainingStorageForBatch returns the byte budget available for materializing
// output/error files for batchID, crediting back batchID's WAL bytes because
// the WAL is deleted immediately upon completion. Returns 0 when no quota is set.
func (s *Store) RemainingStorageForBatch(batchID string) int64 {
	if s.maxStorageBytes <= 0 {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	credit := s.walBytes[batchID]
	usedAfterWAL := max(s.usedBytes-credit, 0)
	return max(s.maxStorageBytes-usedAfterWAL, 0)
}

// GenerateID creates a cryptographically random resource ID with the given prefix.
func GenerateID(prefix string) (string, error) {
	var raw [idRandomBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate %s id: %w", prefix, err)
	}
	return prefix + hex.EncodeToString(raw[:]), nil
}

// ValidateID checks that id matches prefix + 16 lowercase hex characters,
// eliminating any path-traversal risk before joining with storage directories.
func ValidateID(prefix, id string) bool {
	if !strings.HasPrefix(id, prefix) {
		return false
	}
	rest := id[len(prefix):]
	if len(rest) != idRandomBytes*2 {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		isDigit := c >= '0' && c <= '9'
		isHexLower := c >= 'a' && c <= 'f'
		if !isDigit && !isHexLower {
			return false
		}
	}
	return true
}

func (s *Store) fileMetaPath(id string) string {
	return filepath.Join(s.filesDir, id+".meta.json")
}

func (s *Store) fileContentPath(id string) string {
	return filepath.Join(s.filesDir, id+".jsonl")
}

func (s *Store) batchMetaPath(id string) string {
	return filepath.Join(s.batchesDir, id+".json")
}

func (s *Store) batchVectorsPath(id string) string {
	return filepath.Join(s.batchesDir, id+".vectors.jsonl")
}

// SaveFile streams r to disk under a new file_<hex> ID without buffering the
// whole file in memory, enforces maxBytes, and commits metadata atomically.
func (s *Store) SaveFile(filename, purpose string, r io.Reader, maxBytes int64) (*FileObject, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: empty reader", ErrInvalidBatchFile)
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxFileBytes
	}
	if strings.TrimSpace(purpose) == "" {
		purpose = FilePurposeBatch
	}
	cleanName := filepath.Base(strings.TrimSpace(filename))
	if cleanName == "" || cleanName == "." || cleanName == string(filepath.Separator) {
		cleanName = "batch.jsonl"
	}

	id, err := GenerateID(fileIDPrefix)
	if err != nil {
		return nil, err
	}

	effectiveLimit := maxBytes
	limitErr := ErrFileTooLarge
	if s.maxStorageBytes > 0 {
		s.mu.RLock()
		rem := s.remainingQuotaLocked()
		used := s.usedBytes
		s.mu.RUnlock()
		if rem <= 0 {
			return nil, fmt.Errorf("%w: %d / %d bytes used", ErrStorageQuotaExceeded, used, s.maxStorageBytes)
		}
		if rem < effectiveLimit {
			effectiveLimit = rem
			limitErr = ErrStorageQuotaExceeded
		}
	}

	contentPath := s.fileContentPath(id)
	quotaWriter := &quotaReservationWriter{store: s, limit: effectiveLimit, limitErr: limitErr}
	written, err := streamToFileAtomic(contentPath, r, effectiveLimit, limitErr, func(dst io.Writer) io.Writer {
		quotaWriter.dst = dst
		return quotaWriter
	})
	if err != nil {
		quotaWriter.release()
		return nil, err
	}

	now := s.now()
	obj := &FileObject{
		ID:        id,
		Object:    ObjectFile,
		Bytes:     written,
		CreatedAt: now.Unix(),
		ExpiresAt: now.Add(s.retention).Unix(),
		Filename:  cleanName,
		Purpose:   purpose,
		Status:    "processed",
	}

	reserved := quotaWriter.reserved
	s.mu.Lock()
	if err := writeJSONAtomic(s.fileMetaPath(id), obj); err != nil {
		s.usedBytes = max(s.usedBytes-reserved, 0)
		s.mu.Unlock()
		_ = os.Remove(contentPath)
		return nil, err
	}
	s.files[id] = cloneFileObject(obj)
	s.usedBytes = max(s.usedBytes-reserved, 0) + written
	s.mu.Unlock()
	return obj, nil
}

// quotaReservationWriter reserves bytes against the store quota as an upload
// streams to its temp file, then leaves them charged until SaveFile commits or
// releases them on failure. This bounds total on-disk exposure across
// concurrent uploads to the configured quota while preserving per-file limit
// error classification.
type quotaReservationWriter struct {
	dst      io.Writer
	store    *Store
	limit    int64
	limitErr error
	written  int64
	reserved int64
}

func (w *quotaReservationWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n := int64(len(p))
	if n > w.limit-w.written {
		return 0, fmt.Errorf("%w: limit %d bytes", w.limitErr, w.limit)
	}
	if err := w.store.ReserveStorageBytes(n); err != nil {
		return 0, err
	}
	w.reserved += n
	written, err := w.dst.Write(p)
	w.written += int64(written)
	if int64(written) < n {
		unused := n - int64(written)
		w.store.ReleaseStorageBytes(unused)
		w.reserved -= unused
		if err == nil {
			err = io.ErrShortWrite
		}
	}
	return written, err
}

func (w *quotaReservationWriter) release() {
	if w.reserved > 0 {
		w.store.ReleaseStorageBytes(w.reserved)
		w.reserved = 0
	}
}

// CreateGeneratedFile commits an already-prepared local temp file (such as a
// batch output or error JSONL) into the file store with optional custom TTL.
func (s *Store) CreateGeneratedFile(filename, purpose, tempPath string, ttl time.Duration) (*FileObject, error) {
	return s.CreateGeneratedFileForBatch("", filename, purpose, tempPath, ttl)
}

// CreateGeneratedFileForBatch commits a generated file while enforcing the
// global storage quota (crediting back batchID's WAL bytes which are removed
// immediately upon batch completion).
func (s *Store) CreateGeneratedFileForBatch(batchID, filename, purpose, tempPath string, ttl time.Duration) (*FileObject, error) {
	info, err := os.Stat(tempPath)
	if err != nil {
		return nil, fmt.Errorf("stat generated file: %w", err)
	}
	id, err := GenerateID(fileIDPrefix)
	if err != nil {
		return nil, err
	}
	if ttl <= 0 {
		ttl = s.retention
	}
	now := s.now()
	obj := &FileObject{
		ID:        id,
		Object:    ObjectFile,
		Bytes:     info.Size(),
		CreatedAt: now.Unix(),
		ExpiresAt: now.Add(ttl).Unix(),
		Filename:  filepath.Base(filename),
		Purpose:   purpose,
		Status:    "processed",
	}
	contentPath := s.fileContentPath(id)

	s.mu.Lock()
	if s.maxStorageBytes > 0 {
		credit := int64(0)
		if batchID != "" {
			credit = s.walBytes[batchID]
		}
		avail := max(s.maxStorageBytes-max(s.usedBytes-credit, 0), 0)
		if info.Size() > avail {
			used := s.usedBytes
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: generated file %d bytes exceeds remaining quota (used=%d, limit=%d)", ErrStorageQuotaExceeded, info.Size(), used, s.maxStorageBytes)
		}
	}
	if err := os.Rename(tempPath, contentPath); err != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("commit generated file: %w", err)
	}
	if err := syncDirectory(s.filesDir); err != nil {
		s.mu.Unlock()
		_ = os.Remove(contentPath)
		return nil, fmt.Errorf("sync generated file directory: %w", err)
	}
	if err := writeJSONAtomic(s.fileMetaPath(id), obj); err != nil {
		s.mu.Unlock()
		_ = os.Remove(contentPath)
		return nil, err
	}
	s.files[id] = cloneFileObject(obj)
	s.usedBytes += info.Size()
	s.mu.Unlock()
	return obj, nil
}

// TempFile creates a writable temporary file inside the files directory so it
// resides on the same filesystem for atomic os.Rename commits.
func (s *Store) TempFile(pattern string) (*os.File, error) {
	return os.CreateTemp(s.filesDir, pattern+"-*.tmp")
}

// GetFile returns metadata for a stored file.
func (s *Store) GetFile(id string) (*FileObject, error) {
	if !ValidateID(fileIDPrefix, id) {
		return nil, ErrInvalidID
	}
	s.mu.RLock()
	f, ok := s.files[id]
	s.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	return cloneFileObject(f), nil
}

// ListFiles returns all stored files ordered newest-first.
func (s *Store) ListFiles() []*FileObject {
	s.mu.RLock()
	out := make([]*FileObject, 0, len(s.files))
	for _, f := range s.files {
		out = append(out, cloneFileObject(f))
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].ID > out[j].ID
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

// OpenFile opens the stored JSONL content for streaming reads.
func (s *Store) OpenFile(id string) (*os.File, *FileObject, error) {
	meta, err := s.GetFile(id)
	if err != nil {
		return nil, nil, err
	}
	//nolint:gosec // G304: id validated strictly by ValidateID(fileIDPrefix, id) above
	f, err := os.Open(s.fileContentPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, fmt.Errorf("open file %s: %w", id, err)
	}
	return f, meta, nil
}

// removeStoragePath removes a quota-accounted stored path. Tests replace it to
// inject deterministic unlink failures.
var removeStoragePath = os.Remove

// removeStoredFileLocked removes the metadata and content for id while s.mu is
// held and s.files[id] exists. The metadata path is removed first; on a
// non-ErrNotExist failure no map or quota state may be changed by the caller.
func (s *Store) removeStoredFileLocked(id string) error {
	fObj := s.files[id]
	metaPath := s.fileMetaPath(id)
	metaRemoved := false
	if err := removeStoragePath(metaPath); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove file metadata %s: %w", id, err)
		}
	} else {
		metaRemoved = true
	}
	if err := removeStoragePath(s.fileContentPath(id)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		contentErr := fmt.Errorf("remove file content %s: %w", id, err)
		if !metaRemoved {
			return contentErr
		}
		if restoreErr := writeJSONAtomic(metaPath, fObj); restoreErr != nil {
			return errors.Join(contentErr, fmt.Errorf("restore file metadata %s: %w", id, restoreErr))
		}
		return contentErr
	}
	return nil
}

// DeleteFile removes a file from disk unless it is referenced by a non-terminal batch.
func (s *Store) DeleteFile(id string) error {
	if !ValidateID(fileIDPrefix, id) {
		return ErrInvalidID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fObj, ok := s.files[id]
	if !ok {
		return ErrNotFound
	}
	for _, b := range s.batches {
		if !b.Status.IsTerminal() && (b.InputFileID == id || b.OutputFileID == id || b.ErrorFileID == id) {
			return ErrFileInUse
		}
	}
	if err := s.removeStoredFileLocked(id); err != nil {
		return err
	}
	delete(s.files, id)
	s.usedBytes = max(s.usedBytes-fObj.Bytes, 0)
	return nil
}

// SaveBatch persists a new or updated Job atomically under the store lock so
// disk writes and in-memory state cannot interleave with concurrent UpdateBatch.
func (s *Store) SaveBatch(b *Job) error {
	if b == nil || !ValidateID(batchIDPrefix, b.ID) {
		return ErrInvalidID
	}
	cp := cloneJob(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeBatchMetadataLocked(cp); err != nil {
		return err
	}
	s.batches[cp.ID] = cp
	return nil
}

// CreateBatchEntry atomically verifies that b.InputFileID exists in the store
// and persists b (in StatusValidating) under s.mu so DeleteFile or SweepExpired
// cannot remove the input file while validation/cache lookup is running.
func (s *Store) CreateBatchEntry(b *Job) error {
	if b == nil || !ValidateID(batchIDPrefix, b.ID) {
		return ErrInvalidID
	}
	if !ValidateID(fileIDPrefix, b.InputFileID) {
		return ErrInvalidID
	}
	cp := cloneJob(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[cp.InputFileID]; !ok {
		return ErrNotFound
	}
	if err := s.writeBatchMetadataLocked(cp); err != nil {
		return err
	}
	s.batches[cp.ID] = cp
	return nil
}

// DeleteBatchIfValidating removes an uncommitted validating batch record when
// CreateBatch aborts early with a client error (e.g. ErrTooManyRequests).
func (s *Store) DeleteBatchIfValidating(id string) error {
	if !ValidateID(batchIDPrefix, id) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.batches[id]
	if !ok || cur.Status != StatusValidating {
		return nil
	}
	return s.removeBatchMetadataLocked(id)
}

// removeBatchMetadataLocked unlinks the metadata file for id while s.mu is
// held, then drops the in-memory record and releases its charged bytes. On a
// non-ErrNotExist unlink failure nothing is mutated so a later sweep can retry
// and quota accounting keeps matching the file still on disk.
func (s *Store) removeBatchMetadataLocked(id string) error {
	if err := removeStoragePath(s.batchMetaPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove batch metadata %s: %w", id, err)
	}
	delete(s.batches, id)
	prev := s.batchMetaBytes[id]
	delete(s.batchMetaBytes, id)
	s.usedBytes = max(s.usedBytes-prev, 0)
	return nil
}

// batchTerminalAt returns the terminal-state timestamp of b in unix seconds
// (the latest of completed/failed/expired/cancelled), or 0 when b carries none.
func batchTerminalAt(b *Job) int64 {
	return max(b.CompletedAt, b.FailedAt, b.ExpiredAt, b.CancelledAt)
}

// terminalMetadataPastGrace reports whether b is terminal and its
// terminal timestamp is older than the retention grace window.
func (s *Store) terminalMetadataPastGrace(b *Job, unixNow int64) bool {
	if !b.Status.IsTerminal() {
		return false
	}
	terminalAt := batchTerminalAt(b)
	return terminalAt > 0 && unixNow >= time.Unix(terminalAt, 0).Add(s.retention).Unix()
}

// UpdateBatch atomically mutates a batch under the store lock and persists it.
func (s *Store) UpdateBatch(id string, fn func(*Job) error) (*Job, error) {
	if !ValidateID(batchIDPrefix, id) {
		return nil, ErrInvalidID
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cur, ok := s.batches[id]
	if !ok {
		return nil, ErrNotFound
	}
	next := cloneJob(cur)
	if err := fn(next); err != nil {
		return nil, err
	}
	if err := s.writeBatchMetadataLocked(next); err != nil {
		return nil, err
	}
	s.batches[id] = next
	return cloneJob(next), nil
}

// GetBatch returns a copy of the batch metadata for id.
func (s *Store) GetBatch(id string) (*Job, error) {
	if !ValidateID(batchIDPrefix, id) {
		return nil, ErrInvalidID
	}
	s.mu.RLock()
	b, ok := s.batches[id]
	s.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	return cloneJob(b), nil
}

// ListBatches returns all batches ordered newest-first.
func (s *Store) ListBatches() []*Job {
	s.mu.RLock()
	out := make([]*Job, 0, len(s.batches))
	for _, b := range s.batches {
		out = append(out, cloneJob(b))
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].ID > out[j].ID
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

// ActiveBatchCount returns the number of non-terminal batches in the store.
func (s *Store) ActiveBatchCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, b := range s.batches {
		if !b.Status.IsTerminal() {
			n++
		}
	}
	return n
}

// vectorWALRecordOverhead is the per-record JSON envelope allowance used when
// estimating a WAL append against the storage quota.
const vectorWALRecordOverhead = 32

// VectorCheckpoint is one durable line in batches/<id>.vectors.jsonl.
type VectorCheckpoint struct {
	Digest    string `json:"digest"`
	Embedding string `json:"embedding"`
}

// AppendVectors appends computed or ingested digest->base64 vectors to the
// batch's durable checkpoint WAL and syncs to disk so restarts resume cleanly.
// If an unclean crash left a torn trailing line without a newline, a separator
// newline is written first so the next record is never corrupted.
func (s *Store) AppendVectors(batchID string, records []VectorCheckpoint) error {
	if !ValidateID(batchIDPrefix, batchID) {
		return ErrInvalidID
	}
	if len(records) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if b, ok := s.batches[batchID]; ok && b.Status.IsTerminal() {
		return fmt.Errorf("%w: batch is already %s", ErrInvalidState, b.Status)
	}
	if s.maxStorageBytes > 0 {
		avail := max(s.maxStorageBytes-s.usedBytes, 0)
		var estBytes int64
		for _, rec := range records {
			recSize := int64(len(rec.Digest)+len(rec.Embedding)) + vectorWALRecordOverhead
			if recSize > avail-estBytes {
				return fmt.Errorf("%w: wal append exceeds %d byte quota (used=%d)", ErrStorageQuotaExceeded, s.maxStorageBytes, s.usedBytes)
			}
			estBytes += recSize
		}
	}

	//nolint:gosec // G304: batchID validated strictly by ValidateID above
	f, err := os.OpenFile(s.batchVectorsPath(batchID), os.O_CREATE|os.O_RDWR, filePerm)
	if err != nil {
		return fmt.Errorf("open vector wal for %s: %w", batchID, err)
	}
	defer func() { _ = f.Close() }()

	if err := seekWALEndWithNewline(f); err != nil {
		return fmt.Errorf("prepare vector wal for %s: %w", batchID, err)
	}

	bw := bufio.NewWriter(f)
	enc := json.NewEncoder(bw)
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			return fmt.Errorf("encode vector wal record: %w", err)
		}
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush vector wal: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync vector wal: %w", err)
	}
	if info, statErr := f.Stat(); statErr == nil {
		prev := s.walBytes[batchID]
		s.walBytes[batchID] = info.Size()
		s.usedBytes = max(s.usedBytes-prev+info.Size(), 0)
	}
	return nil
}

// VectorWALSize returns the current byte size of batchID's checkpoint WAL.
func (s *Store) VectorWALSize(batchID string) (int64, error) {
	if !ValidateID(batchIDPrefix, batchID) {
		return 0, ErrInvalidID
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, err := os.Stat(s.batchVectorsPath(batchID))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("stat vector wal for %s: %w", batchID, err)
	}
	return info.Size(), nil
}

// TruncateVectorWAL restores batchID's checkpoint WAL to size bytes after a
// failed multi-window append and keeps the quota accounting in sync.
func (s *Store) TruncateVectorWAL(batchID string, size int64) error {
	if !ValidateID(batchIDPrefix, batchID) {
		return ErrInvalidID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	//nolint:gosec // G304: batchID validated strictly by ValidateID above
	f, err := os.OpenFile(s.batchVectorsPath(batchID), os.O_RDWR, filePerm)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open vector wal for %s: %w", batchID, err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Truncate(size); err != nil {
		return fmt.Errorf("truncate vector wal for %s: %w", batchID, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync vector wal for %s: %w", batchID, err)
	}
	prev := s.walBytes[batchID]
	s.walBytes[batchID] = size
	s.usedBytes = max(s.usedBytes-prev+size, 0)
	return nil
}

func seekWALEndWithNewline(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if size == 0 {
		return nil
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return err
	}
	if last[0] != '\n' {
		if _, err := f.Write([]byte{'\n'}); err != nil {
			return err
		}
	}
	return nil
}

type walIndexRecord struct {
	Digest    string          `json:"digest"`
	Embedding json.RawMessage `json:"embedding"`
}

func (r walIndexRecord) hasNonEmptyEmbedding() bool {
	// Valid base64 embedding is a JSON string longer than `""` (2 bytes).
	return len(r.Embedding) > 2 && r.Embedding[0] == '"'
}

// LoadVectorDigests streams the batch checkpoint WAL and returns only the set
// of checkpointed digests without retaining or unescaping base64 payloads in
// memory. A partial trailing line from an abrupt crash is ignored safely.
func (s *Store) LoadVectorDigests(batchID string) (map[string]struct{}, error) {
	if !ValidateID(batchIDPrefix, batchID) {
		return nil, ErrInvalidID
	}
	out := make(map[string]struct{})
	s.mu.RLock()
	//nolint:gosec // G304: batchID validated strictly by ValidateID above
	f, err := os.Open(s.batchVectorsPath(batchID))
	s.mu.RUnlock()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, fmt.Errorf("open vector wal for %s: %w", batchID, err)
	}
	defer func() { _ = f.Close() }()

	br := bufio.NewReaderSize(f, 64<<10)
	for {
		raw, _, oversized, readErr := readBoundedLine(br, maxIngestLineBytes)
		if len(raw) > 0 && !oversized {
			trimmed := strings.TrimSpace(string(raw))
			if trimmed != "" {
				var rec walIndexRecord
				if json.Unmarshal([]byte(trimmed), &rec) == nil && rec.Digest != "" && rec.hasNonEmptyEmbedding() {
					out[rec.Digest] = struct{}{}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, fmt.Errorf("scan vector wal for %s: %w", batchID, readErr)
		}
	}
	return out, nil
}

type walSpan struct {
	offset int64
	length int32
}

// VectorWALReader provides O(1) random-access lazy decoding of checkpointed
// vectors from a batch's WAL file using only an in-memory digest->offset index.
type VectorWALReader struct {
	f       *os.File
	offsets map[string]walSpan
}

// OpenVectorWALReader indexes digest byte offsets in batchID's WAL without
// retaining embedding payloads in RAM. Call Close when finished.
func (s *Store) OpenVectorWALReader(batchID string) (*VectorWALReader, error) {
	if !ValidateID(batchIDPrefix, batchID) {
		return nil, ErrInvalidID
	}
	s.mu.RLock()
	//nolint:gosec // G304: batchID validated strictly by ValidateID above
	f, err := os.Open(s.batchVectorsPath(batchID))
	s.mu.RUnlock()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &VectorWALReader{}, nil
		}
		return nil, fmt.Errorf("open vector wal for %s: %w", batchID, err)
	}

	offsets := make(map[string]walSpan)
	br := bufio.NewReaderSize(f, 64<<10)
	var offset int64
	for {
		raw, totalBytes, oversized, readErr := readBoundedLine(br, maxIngestLineBytes)
		if len(raw) > 0 && !oversized {
			trimmed := strings.TrimSpace(string(raw))
			if trimmed != "" {
				var rec walIndexRecord
				if json.Unmarshal([]byte(trimmed), &rec) == nil && rec.Digest != "" && rec.hasNonEmptyEmbedding() {
					offsets[rec.Digest] = walSpan{
						offset: offset,
						length: int32(len(raw)), //nolint:gosec // G115: bounded by maxIngestLineBytes (1 MiB)
					}
				}
			}
		}
		offset += totalBytes
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			_ = f.Close()
			return nil, fmt.Errorf("index vector wal for %s: %w", batchID, readErr)
		}
	}
	return &VectorWALReader{f: f, offsets: offsets}, nil
}

// readBoundedLine reads one '\n'-delimited line without ever buffering more
// than maxLen bytes in memory. If a corrupted line exceeds maxLen, oversized is
// true, raw is nil, and totalBytes still equals the exact on-disk byte span so
// subsequent offsets remain accurate.
func readBoundedLine(br *bufio.Reader, maxLen int) (raw []byte, totalBytes int64, oversized bool, err error) {
	for {
		frag, readErr := br.ReadSlice('\n')
		totalBytes += int64(len(frag))
		if !oversized {
			if len(raw)+len(frag) > maxLen {
				oversized = true
				raw = nil
			} else if len(frag) > 0 {
				raw = append(raw, frag...)
			}
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		return raw, totalBytes, oversized, readErr
	}
}

// readRecord lazily reads the stored checkpoint record for digest from disk.
func (r *VectorWALReader) readRecord(digest string) (VectorCheckpoint, bool) {
	if r == nil || r.f == nil {
		return VectorCheckpoint{}, false
	}
	span, ok := r.offsets[digest]
	if !ok || span.length <= 0 {
		return VectorCheckpoint{}, false
	}
	buf := make([]byte, span.length)
	n, err := r.f.ReadAt(buf, span.offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return VectorCheckpoint{}, false
	}
	var rec VectorCheckpoint
	if err := json.Unmarshal(buf[:n], &rec); err != nil {
		return VectorCheckpoint{}, false
	}
	return rec, true
}

// Get lazily reads and decodes the canonical 1024-d vector for digest from disk.
func (r *VectorWALReader) Get(digest string) ([]float32, bool) {
	rec, ok := r.readRecord(digest)
	if !ok {
		return nil, false
	}
	vec, err := DecodeBase64Vector(rec.Embedding)
	if err != nil {
		return nil, false
	}
	return vec, true
}

// GetEmbedding returns the stored base64 embedding string for digest without
// decoding the vector, so callers can compare canonical payloads cheaply.
func (r *VectorWALReader) GetEmbedding(digest string) (string, bool) {
	rec, ok := r.readRecord(digest)
	if !ok {
		return "", false
	}
	return rec.Embedding, true
}

// Close releases the underlying WAL file handle.
func (r *VectorWALReader) Close() error {
	if r == nil || r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// RemoveVectorWAL deletes the checkpoint WAL once a batch reaches a terminal state.
func (s *Store) RemoveVectorWAL(batchID string) error {
	if !ValidateID(batchIDPrefix, batchID) {
		return ErrInvalidID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeVectorWALLocked(batchID)
}

func (s *Store) removeVectorWALLocked(batchID string) error {
	if err := removeStoragePath(s.batchVectorsPath(batchID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove vector wal for %s: %w", batchID, err)
	}
	prev := s.walBytes[batchID]
	delete(s.walBytes, batchID)
	s.usedBytes = max(s.usedBytes-prev, 0)
	return nil
}

// SweepExpired deletes expired files that are not referenced by active batches,
// marks active batches past ExpiresAt as expired, reaps stray WALs on terminal
// batches, and reclaims terminal batch metadata (file, in-memory record, and
// charged bytes) once retention has elapsed since the batch's terminal
// timestamp. Terminal metadata deletion is gated on successful WAL removal so
// an on-disk WAL stays accounted for until it can be unlinked. Returns
// (expiredBatches, removedFiles).
func (s *Store) SweepExpired(now time.Time) (expiredBatches, removedFiles int) {
	unixNow := now.Unix()
	s.mu.Lock()
	defer s.mu.Unlock()

	inUse := make(map[string]bool)
	for _, b := range s.batches {
		if b.Status.IsTerminal() {
			// Fail closed: if the WAL cannot be unlinked, keep the metadata
			// and its quota charge so the WAL remains accounted on disk and
			// the next sweep retries.
			if err := s.removeVectorWALLocked(b.ID); err != nil {
				continue
			}
			if s.terminalMetadataPastGrace(b, unixNow) {
				// Fail closed: an unlink error keeps the record and its quota
				// charge so the next sweep retries.
				_ = s.removeBatchMetadataLocked(b.ID)
			}
			continue
		}
		if b.ExpiresAt > 0 && unixNow >= b.ExpiresAt {
			next := cloneJob(b)
			next.Status = StatusExpired
			next.ExpiredAt = unixNow
			if err := s.writeBatchMetadataLocked(next); err == nil {
				s.batches[b.ID] = next
				_ = s.removeVectorWALLocked(b.ID)
				expiredBatches++
				continue
			}
		}
		inUse[b.InputFileID] = true
		if b.OutputFileID != "" {
			inUse[b.OutputFileID] = true
		}
		if b.ErrorFileID != "" {
			inUse[b.ErrorFileID] = true
		}
	}

	for id, f := range s.files {
		if inUse[id] || f.ExpiresAt == 0 || unixNow < f.ExpiresAt {
			continue
		}
		if err := s.removeStoredFileLocked(id); err != nil {
			continue
		}
		delete(s.files, id)
		s.usedBytes = max(s.usedBytes-f.Bytes, 0)
		removedFiles++
	}
	return expiredBatches, removedFiles
}

func (s *Store) loadAll() error {
	cleanupTempFiles(s.filesDir)
	cleanupTempFiles(s.batchesDir)

	if err := s.loadFiles(); err != nil {
		return err
	}
	return s.loadBatches()
}

func (s *Store) loadFiles() error {
	entries, err := os.ReadDir(s.filesDir)
	if err != nil {
		return fmt.Errorf("read files dir: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".meta.json") {
			continue
		}
		id := strings.TrimSuffix(name, ".meta.json")
		if !ValidateID(fileIDPrefix, id) {
			continue
		}
		//nolint:gosec // G304: id validated strictly by ValidateID above
		raw, err := os.ReadFile(s.fileMetaPath(id))
		if err != nil {
			return fmt.Errorf("read file metadata %s: %w", id, err)
		}
		var obj FileObject
		if err := json.Unmarshal(raw, &obj); err != nil {
			return fmt.Errorf("decode file metadata %s: %w", id, err)
		}
		if obj.ID == id {
			s.files[id] = &obj
			s.usedBytes += obj.Bytes
		}
	}
	return nil
}

func (s *Store) loadBatches() error {
	entries, err := os.ReadDir(s.batchesDir)
	if err != nil {
		return fmt.Errorf("read batches dir: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if !ValidateID(batchIDPrefix, id) {
			continue
		}
		//nolint:gosec // G304: id validated strictly by ValidateID above
		raw, err := os.ReadFile(s.batchMetaPath(id))
		if err != nil {
			return fmt.Errorf("read batch metadata %s: %w", id, err)
		}
		var obj Job
		if err := json.Unmarshal(raw, &obj); err != nil {
			return fmt.Errorf("decode batch metadata %s: %w", id, err)
		}
		if obj.ID != id {
			continue
		}
		// Terminal metadata past its grace is pruned at restart so accounting
		// matches what is on disk. If the unlink fails the record is still
		// loaded and charged, and SweepExpired retries the removal.
		if s.terminalMetadataPastGrace(&obj, s.now().Unix()) && s.removeTerminalBatchFiles(id) {
			continue
		}
		s.batches[id] = &obj
		metaBytes := int64(len(raw))
		s.batchMetaBytes[id] = metaBytes
		s.usedBytes += metaBytes
		if info, statErr := os.Stat(s.batchVectorsPath(id)); statErr == nil {
			s.walBytes[id] = info.Size()
			s.usedBytes += info.Size()
		}
	}
	return nil
}

// removeTerminalBatchFiles unlinks a terminal batch's stray WAL and then its
// metadata file without holding s.mu (loadBatches runs before the store is
// published). It reports whether both are gone; the WAL goes first so a failed
// metadata unlink never leaves an unaccounted orphan WAL behind.
func (s *Store) removeTerminalBatchFiles(id string) bool {
	if err := removeStoragePath(s.batchVectorsPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err := removeStoragePath(s.batchMetaPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return true
}

func cleanupTempFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".tmp") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func streamToFileAtomic(destPath string, r io.Reader, maxBytes int64, limitErr error, wrap func(io.Writer) io.Writer) (int64, error) {
	if limitErr == nil {
		limitErr = ErrFileTooLarge
	}
	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, "upload-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("create upload temp file: %w", err)
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	readLimit := maxBytes
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	out := io.Writer(tmp)
	if wrap != nil {
		out = wrap(tmp)
	}
	limited := io.LimitReader(r, readLimit)
	written, err := io.Copy(out, limited)
	if err != nil {
		if errors.Is(err, ErrFileTooLarge) || errors.Is(err, ErrStorageQuotaExceeded) {
			return 0, err
		}
		return 0, fmt.Errorf("write upload file: %w", err)
	}
	if written == 0 {
		return 0, fmt.Errorf("%w: empty file", ErrInvalidBatchFile)
	}
	if written > maxBytes {
		return 0, fmt.Errorf("%w: limit %d bytes", limitErr, maxBytes)
	}
	committed, err := commitUploadFile(tmp, tmpPath, destPath, dir)
	success = committed
	if err != nil {
		return 0, err
	}
	return written, nil
}

func commitUploadFile(tmp *os.File, tmpPath, destPath, dir string) (committed bool, err error) {
	if err := tmp.Sync(); err != nil {
		return false, fmt.Errorf("sync upload file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return false, fmt.Errorf("close upload file: %w", err)
	}
	if err := os.Chmod(tmpPath, filePerm); err != nil {
		return false, fmt.Errorf("chmod upload file: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return false, fmt.Errorf("commit upload file: %w", err)
	}
	if err := syncDirectory(dir); err != nil {
		_ = os.Remove(destPath)
		return true, fmt.Errorf("sync upload directory: %w", err)
	}
	return true, nil
}

func writeJSONAtomic(destPath string, value any) error {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", filepath.Base(destPath), err)
	}
	return writeJSONAtomicPayload(destPath, payload)
}

// writeBatchMetadataLocked persists batch metadata while s.mu is held and
// charges its exact JSON size against the storage quota. On any failure,
// on-disk and in-memory accounting remain unchanged.
func (s *Store) writeBatchMetadataLocked(b *Job) error {
	destPath := s.batchMetaPath(b.ID)
	payload, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", filepath.Base(destPath), err)
	}
	prev := s.batchMetaBytes[b.ID]
	size := int64(len(payload))
	delta := size - prev
	if s.maxStorageBytes > 0 && delta > 0 {
		available := max(s.maxStorageBytes-s.usedBytes, 0)
		if delta > available {
			return fmt.Errorf("%w: batch metadata update requires %d additional bytes, %d available", ErrStorageQuotaExceeded, delta, available)
		}
	}
	if err := writeJSONAtomicPayload(destPath, payload); err != nil {
		return err
	}
	s.batchMetaBytes[b.ID] = size
	s.usedBytes = max(s.usedBytes-prev+size, 0)
	return nil
}

func writeJSONAtomicPayload(destPath string, payload []byte) error {
	dir := filepath.Dir(destPath)
	tmpPath, err := writeTempMetadataFile(dir, payload)
	if err != nil {
		return err
	}
	renamed := false
	backupPath := ""
	keepBackup := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
		if backupPath != "" && !keepBackup {
			_ = os.Remove(backupPath)
		}
	}()
	var existed bool
	backupPath, existed, err = createHardLinkBackup(destPath, dir)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("commit metadata file: %w", err)
	}
	renamed = true
	if err := syncDirectory(dir); err != nil {
		syncErr := fmt.Errorf("sync metadata directory: %w", err)
		var rollbackErr error
		keepBackup, rollbackErr = rollbackMetadataRename(destPath, backupPath, dir, existed)
		if existed && !keepBackup {
			backupPath = ""
		}
		if rollbackErr != nil {
			return errors.Join(syncErr, rollbackErr)
		}
		return syncErr
	}
	return nil
}

func writeTempMetadataFile(dir string, payload []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, "meta-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp metadata file: %w", err)
	}
	tmpPath := tmp.Name()
	ready := false
	defer func() {
		if !ready {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(payload); err != nil {
		return "", fmt.Errorf("write temp metadata file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("sync temp metadata file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp metadata file: %w", err)
	}
	if err := os.Chmod(tmpPath, filePerm); err != nil {
		return "", fmt.Errorf("chmod temp metadata file: %w", err)
	}
	ready = true
	return tmpPath, nil
}

func rollbackMetadataRename(destPath, backupPath, dir string, existed bool) (keepBackup bool, err error) {
	if existed {
		if rerr := os.Rename(backupPath, destPath); rerr != nil {
			_ = syncDirectory(dir)
			return true, fmt.Errorf("restore metadata backup: %w", rerr)
		}
	} else if rerr := os.Remove(destPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		_ = syncDirectory(dir)
		return false, fmt.Errorf("remove uncommitted metadata file: %w", rerr)
	}
	_ = syncDirectory(dir)
	return false, nil
}

func createHardLinkBackup(destPath, dir string) (backupPath string, existed bool, err error) {
	if _, statErr := os.Lstat(destPath); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("stat existing metadata file: %w", statErr)
	}
	bf, err := os.CreateTemp(dir, "meta-backup-*.tmp")
	if err != nil {
		return "", false, fmt.Errorf("create metadata backup file: %w", err)
	}
	backupPath = bf.Name()
	if err := bf.Close(); err != nil {
		_ = os.Remove(backupPath)
		return "", false, fmt.Errorf("close metadata backup placeholder: %w", err)
	}
	if err := os.Remove(backupPath); err != nil {
		return "", false, fmt.Errorf("remove metadata backup placeholder: %w", err)
	}
	if err := os.Link(destPath, backupPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("link existing metadata file: %w", err)
	}
	return backupPath, true, nil
}

var syncDirectory = syncDir

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: dir is derived from validated store paths
	if err != nil {
		return fmt.Errorf("open directory for sync: %w", err)
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return fmt.Errorf("sync directory: %w", err)
	}
	if err := d.Close(); err != nil {
		return fmt.Errorf("close directory after sync: %w", err)
	}
	return nil
}

func cloneFileObject(f *FileObject) *FileObject {
	if f == nil {
		return nil
	}
	cp := *f
	return &cp
}

func cloneJob(b *Job) *Job {
	if b == nil {
		return nil
	}
	cp := *b
	if b.Errors != nil {
		errs := make([]ItemError, len(b.Errors.Data))
		copy(errs, b.Errors.Data)
		cp.Errors = &ErrorList{
			Object:      b.Errors.Object,
			Data:        errs,
			TotalErrors: b.Errors.TotalErrors,
			Truncated:   b.Errors.Truncated,
		}
	}
	if b.Metadata != nil {
		cp.Metadata = make(map[string]string, len(b.Metadata))
		for k, v := range b.Metadata {
			cp.Metadata[k] = v
		}
	}
	if b.FDEstimate != nil {
		est := *b.FDEstimate
		cp.FDEstimate = &est
	}
	return &cp
}

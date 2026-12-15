package batch

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	rootDir    string
	filesDir   string
	batchesDir string
	retention  time.Duration
	now        func() time.Time

	mu      sync.RWMutex
	files   map[string]*FileObject
	batches map[string]*Job
}

// NewStore opens or initializes a persistent batch store under rootDir,
// cleans stray temp files, and loads existing file and batch metadata.
func NewStore(rootDir string, retention time.Duration) (*Store, error) {
	cleanRoot := filepath.Clean(strings.TrimSpace(rootDir))
	if cleanRoot == "" || cleanRoot == "." {
		return nil, fmt.Errorf("batch storage directory is required")
	}
	if retention <= 0 {
		retention = DefaultRetention
	}
	filesDir := filepath.Join(cleanRoot, "files")
	batchesDir := filepath.Join(cleanRoot, "batches")
	for _, dir := range []string{cleanRoot, filesDir, batchesDir} {
		if err := os.MkdirAll(dir, dirPerm); err != nil {
			return nil, fmt.Errorf("create batch dir %s: %w", dir, err)
		}
	}

	s := &Store{
		rootDir:    cleanRoot,
		filesDir:   filesDir,
		batchesDir: batchesDir,
		retention:  retention,
		now:        time.Now,
		files:      make(map[string]*FileObject),
		batches:    make(map[string]*Job),
	}
	if err := s.loadAll(); err != nil {
		return nil, err
	}
	return s, nil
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

	contentPath := s.fileContentPath(id)
	written, err := streamToFileAtomic(contentPath, r, maxBytes)
	if err != nil {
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
	if err := writeJSONAtomic(s.fileMetaPath(id), obj); err != nil {
		_ = os.Remove(contentPath)
		return nil, err
	}

	s.mu.Lock()
	s.files[id] = cloneFileObject(obj)
	s.mu.Unlock()
	return obj, nil
}

// CreateGeneratedFile commits an already-prepared local temp file (such as a
// batch output or error JSONL) into the file store with optional custom TTL.
func (s *Store) CreateGeneratedFile(filename, purpose, tempPath string, ttl time.Duration) (*FileObject, error) {
	info, err := os.Stat(tempPath)
	if err != nil {
		return nil, fmt.Errorf("stat generated file: %w", err)
	}
	id, err := GenerateID(fileIDPrefix)
	if err != nil {
		return nil, err
	}
	contentPath := s.fileContentPath(id)
	if err := os.Rename(tempPath, contentPath); err != nil {
		return nil, fmt.Errorf("commit generated file: %w", err)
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
	if err := writeJSONAtomic(s.fileMetaPath(id), obj); err != nil {
		_ = os.Remove(contentPath)
		return nil, err
	}
	s.mu.Lock()
	s.files[id] = cloneFileObject(obj)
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

// DeleteFile removes a file from disk unless it is referenced by a non-terminal batch.
func (s *Store) DeleteFile(id string) error {
	if !ValidateID(fileIDPrefix, id) {
		return ErrInvalidID
	}
	s.mu.Lock()
	if _, ok := s.files[id]; !ok {
		s.mu.Unlock()
		return ErrNotFound
	}
	for _, b := range s.batches {
		if !b.Status.IsTerminal() && (b.InputFileID == id || b.OutputFileID == id || b.ErrorFileID == id) {
			s.mu.Unlock()
			return ErrFileInUse
		}
	}
	delete(s.files, id)
	s.mu.Unlock()

	_ = os.Remove(s.fileMetaPath(id))
	_ = os.Remove(s.fileContentPath(id))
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
	if err := writeJSONAtomic(s.batchMetaPath(cp.ID), cp); err != nil {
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
	if err := writeJSONAtomic(s.batchMetaPath(cp.ID), cp); err != nil {
		return err
	}
	s.batches[cp.ID] = cp
	return nil
}

// DeleteBatchIfValidating removes an uncommitted validating batch record when
// CreateBatch aborts early with a client error (e.g. ErrTooManyRequests).
func (s *Store) DeleteBatchIfValidating(id string) {
	if !ValidateID(batchIDPrefix, id) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.batches[id]
	if !ok || cur.Status != StatusValidating {
		return
	}
	delete(s.batches, id)
	_ = os.Remove(s.batchMetaPath(id))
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
	if err := writeJSONAtomic(s.batchMetaPath(id), next); err != nil {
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

// LoadVectors reads all previously checkpointed digest->base64 vectors for batchID.
// A partial trailing line from an abrupt crash is ignored safely.
func (s *Store) LoadVectors(batchID string) (map[string]string, error) {
	if !ValidateID(batchIDPrefix, batchID) {
		return nil, ErrInvalidID
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make(map[string]string)
	//nolint:gosec // G304: batchID validated strictly by ValidateID above
	f, err := os.Open(s.batchVectorsPath(batchID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, fmt.Errorf("open vector wal for %s: %w", batchID, err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec VectorCheckpoint
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			// Tolerate an incomplete trailing record from an unclean crash.
			continue
		}
		if rec.Digest != "" && rec.Embedding != "" {
			out[rec.Digest] = rec.Embedding
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan vector wal for %s: %w", batchID, err)
	}
	return out, nil
}

// RemoveVectorWAL deletes the checkpoint WAL once a batch reaches a terminal state.
func (s *Store) RemoveVectorWAL(batchID string) {
	if !ValidateID(batchIDPrefix, batchID) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = os.Remove(s.batchVectorsPath(batchID))
}

// SweepExpired deletes expired files that are not referenced by active batches,
// marks active batches past ExpiresAt as expired, and reaps stray WALs on
// terminal batches. Returns (expiredBatches, removedFiles).
func (s *Store) SweepExpired(now time.Time) (expiredBatches, removedFiles int) {
	unixNow := now.Unix()
	s.mu.Lock()
	defer s.mu.Unlock()

	inUse := make(map[string]bool)
	for _, b := range s.batches {
		if b.Status.IsTerminal() {
			_ = os.Remove(s.batchVectorsPath(b.ID))
			continue
		}
		if b.ExpiresAt > 0 && unixNow >= b.ExpiresAt {
			next := cloneJob(b)
			next.Status = StatusExpired
			next.ExpiredAt = unixNow
			if err := writeJSONAtomic(s.batchMetaPath(b.ID), next); err == nil {
				s.batches[b.ID] = next
				_ = os.Remove(s.batchVectorsPath(b.ID))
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
		delete(s.files, id)
		_ = os.Remove(s.fileMetaPath(id))
		_ = os.Remove(s.fileContentPath(id))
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
		if obj.ID == id {
			s.batches[id] = &obj
		}
	}
	return nil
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

func streamToFileAtomic(destPath string, r io.Reader, maxBytes int64) (int64, error) {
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

	limited := io.LimitReader(r, maxBytes+1)
	written, err := io.Copy(tmp, limited)
	if err != nil {
		return 0, fmt.Errorf("write upload file: %w", err)
	}
	if written == 0 {
		return 0, fmt.Errorf("%w: empty file", ErrInvalidBatchFile)
	}
	if written > maxBytes {
		return 0, fmt.Errorf("%w: limit %d bytes", ErrFileTooLarge, maxBytes)
	}
	if err := tmp.Sync(); err != nil {
		return 0, fmt.Errorf("sync upload file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("close upload file: %w", err)
	}
	if err := os.Chmod(tmpPath, filePerm); err != nil {
		return 0, fmt.Errorf("chmod upload file: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return 0, fmt.Errorf("commit upload file: %w", err)
	}
	success = true
	return written, nil
}

func writeJSONAtomic(destPath string, value any) error {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", filepath.Base(destPath), err)
	}
	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, "meta-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp metadata file: %w", err)
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(payload); err != nil {
		return fmt.Errorf("write temp metadata file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp metadata file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp metadata file: %w", err)
	}
	if err := os.Chmod(tmpPath, filePerm); err != nil {
		return fmt.Errorf("chmod temp metadata file: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("commit metadata file: %w", err)
	}
	success = true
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
		cp.Errors = &ErrorList{Object: b.Errors.Object, Data: errs}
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

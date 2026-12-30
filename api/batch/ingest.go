package batch

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
)

// ingestWindowSize bounds how many spooled vectors are decoded, cached, and
// appended to the checkpoint WAL at once while replaying an ingest stream, so a
// large burst ingest never materializes its whole vector set in memory.
const ingestWindowSize = 128

// ingestSpool buffers validated ingest records on disk. It preserves the
// parity-gate contract (nothing is persisted before every canary passes)
// without retaining the request window's vectors in memory.
type ingestSpool struct {
	f        *os.File
	bw       *bufio.Writer
	store    *Store
	n        int
	est      int64 // bytes Store.AppendVectors will charge for the spooled records
	reserved int64 // bytes currently reserved against the global storage quota
}

func newIngestSpool(store *Store) (*ingestSpool, error) {
	f, err := store.TempFile("ingest-spool")
	if err != nil {
		return nil, fmt.Errorf("create ingest spool: %w", err)
	}
	spool := &ingestSpool{f: f, bw: bufio.NewWriterSize(f, 64<<10), store: store}
	return spool, nil
}

// vectorWALRecordSize estimates the quota bytes a checkpoint record occupies.
func vectorWALRecordSize(rec VectorCheckpoint) int64 {
	return int64(len(rec.Digest)+len(rec.Embedding)) + vectorWALRecordOverhead
}

func (s *ingestSpool) append(rec VectorCheckpoint) error {
	return s.appendCanonical(rec.Digest, []byte(rec.Embedding))
}

// appendCanonical spools one already-validated digest and canonical base64
// embedding without materializing an intermediate string or struct.
func (s *ingestSpool) appendCanonical(digest string, embedding []byte) error {
	recEst := int64(len(digest)+len(embedding)) + vectorWALRecordOverhead
	if err := s.store.ReserveStorageBytes(recEst); err != nil {
		return fmt.Errorf("ingest spool: %w", err)
	}
	if err := s.writeRecord(digest, embedding); err != nil {
		s.store.ReleaseStorageBytes(recEst)
		return fmt.Errorf("spool ingest record: %w", err)
	}
	s.n++
	s.est += recEst
	s.reserved += recEst
	return nil
}

func (s *ingestSpool) writeRecord(digest string, embedding []byte) error {
	if _, err := s.bw.WriteString(`{"digest":"`); err != nil {
		return err
	}
	if _, err := s.bw.WriteString(digest); err != nil {
		return err
	}
	if _, err := s.bw.WriteString(`","embedding":"`); err != nil {
		return err
	}
	if _, err := s.bw.Write(embedding); err != nil {
		return err
	}
	_, err := s.bw.WriteString("\"}\n")
	return err
}

const (
	spoolDigestPrefix = `{"digest":"`
	spoolEmbeddingMid = `","embedding":"`
	spoolRecordSuffix = `"}`
)

// rewind flushes the spool and returns a decoder positioned at its first record.
func (s *ingestSpool) rewind() (*json.Decoder, error) {
	if err := s.reset(); err != nil {
		return nil, err
	}
	return json.NewDecoder(bufio.NewReaderSize(s.f, 64<<10)), nil
}

func (s *ingestSpool) reset() error {
	if err := s.bw.Flush(); err != nil {
		return fmt.Errorf("flush ingest spool: %w", err)
	}
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind ingest spool: %w", err)
	}
	return nil
}

// scan streams the spool records through fn without decoding JSON strings
// into temporary structs. digest and embedding are only valid during fn.
func (s *ingestSpool) scan(fn func(digest, embedding []byte) error) error {
	if err := s.reset(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(s.f)
	scanner.Buffer(make([]byte, 0, 64<<10), maxIngestLineBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		digest, embedding, err := parseSpoolLine(line)
		if err != nil {
			return err
		}
		if err := fn(digest, embedding); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("%w: read ingest spool: %w", ErrInvalidBatchFile, err)
	}
	return nil
}

func parseSpoolLine(line []byte) (digest, embedding []byte, err error) {
	if !bytes.HasPrefix(line, []byte(spoolDigestPrefix)) {
		return nil, nil, fmt.Errorf("%w: malformed ingest spool record", ErrInvalidBatchFile)
	}
	rest := line[len(spoolDigestPrefix):]
	mid := bytes.Index(rest, []byte(spoolEmbeddingMid))
	if mid < 0 {
		return nil, nil, fmt.Errorf("%w: malformed ingest spool record", ErrInvalidBatchFile)
	}
	digest = rest[:mid]
	rest = rest[mid+len(spoolEmbeddingMid):]
	if !bytes.HasSuffix(rest, []byte(spoolRecordSuffix)) {
		return nil, nil, fmt.Errorf("%w: malformed ingest spool record", ErrInvalidBatchFile)
	}
	embedding = rest[:len(rest)-len(spoolRecordSuffix)]
	return digest, embedding, nil
}

// cleanup removes the spool file. It is idempotent so callers can release the
// disk before materialization and still keep it as a deferred safety net.
func (s *ingestSpool) cleanup() {
	if s.f == nil {
		return
	}
	name := s.f.Name()
	_ = s.f.Close()
	_ = os.Remove(name)
	s.f = nil
	if s.reserved > 0 {
		s.store.ReleaseStorageBytes(s.reserved)
		s.reserved = 0
	}
}

// decodeIngestToSpool validates every JSONL record, collects the canary vectors
// for the parity gate, and spools accepted miss embeddings in canonical base64.
// Only the fixed canary set and this request's digest set stay in memory; each
// miss vector is decoded for validation and then dropped. Duplicate records are
// compared by their decoded raw-byte fingerprint, so non-canonical base64 forms
// of the same vector collapse cleanly while conflicting payloads are rejected.
func decodeIngestToSpool(r io.Reader, allowedTexts map[string]string, spool *ingestSpool) (map[string][]float32, error) {
	allowedCanaries := allowedCanaryDigestSet()
	canaries := make(map[string][]float32, len(allowedCanaries))
	seenCanaries := make(map[string][sha256.Size]byte, len(allowedCanaries))
	seen := make(map[string][sha256.Size]byte, ingestWindowSize)

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), maxIngestLineBytes)
	scratch := &base64VectorScratch{}
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		var rec IngestLine
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, fmt.Errorf("%w: malformed JSONL at line %d", ErrInvalidBatchFile, lineNo)
		}
		vec, canonicalB64, fingerprint, err := scratch.decodeCanonical(rec.Embedding, rec.Type == MissRecordCanary)
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrInvalidBatchFile, lineNo, err)
		}
		switch rec.Type {
		case MissRecordCanary:
			if _, ok := allowedCanaries[rec.Digest]; !ok {
				continue
			}
			if prev, dup := seenCanaries[rec.Digest]; dup {
				if prev != fingerprint {
					return nil, fmt.Errorf("%w: conflicting duplicate canary embedding for digest %s at line %d", ErrInvalidBatchFile, rec.Digest, lineNo)
				}
				continue
			}
			seenCanaries[rec.Digest] = fingerprint
			canaries[rec.Digest] = vec
		case MissRecordMiss, "":
			if _, ok := allowedTexts[rec.Digest]; !ok {
				continue
			}
			if prev, dup := seen[rec.Digest]; dup {
				if prev != fingerprint {
					return nil, fmt.Errorf("%w: conflicting duplicate embedding for digest %s at line %d", ErrInvalidBatchFile, rec.Digest, lineNo)
				}
				continue
			}
			seen[rec.Digest] = fingerprint
			if err := spool.appendCanonical(rec.Digest, canonicalB64); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%w: unknown record type %q at line %d", ErrInvalidBatchFile, rec.Type, lineNo)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, classifyIngestScanError(err)
	}
	return canaries, nil
}

// ingestAppender appends validated ingest vectors to the durable checkpoint WAL.
type ingestAppender func(batchID string, records []VectorCheckpoint) error

// replayIngestSpool appends the spooled vectors to the durable WAL and
// backfills the tiered cache in bounded windows. A quota preflight rejects a
// stream that cannot fit before any record is written, and a failed window
// rolls the WAL back to its pre-replay size. Cache entries from earlier windows
// are already validated and may remain.
func (m *Manager) replayIngestSpool(
	ctx context.Context,
	batchID string,
	uniqueTexts map[string]string,
	spool *ingestSpool,
	appendVectors ingestAppender,
) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if spool.n == 0 {
		return 0, nil
	}
	baseline, err := m.store.VectorWALSize(batchID)
	if err != nil {
		return 0, err
	}
	var existing *VectorWALReader
	if baseline > 0 {
		existing, err = m.store.OpenVectorWALReader(batchID)
		if err != nil {
			return 0, err
		}
		defer func() { _ = existing.Close() }()
	}
	needed := spool.est
	var present map[string]struct{}
	if existing != nil {
		needed, present, err = ingestWALBytesNeeded(ctx, spool, existing)
		if err != nil {
			return 0, err
		}
		if needed == 0 {
			return 0, nil
		}
	}
	if m.store.MaxStorageBytes() > 0 {
		if available := m.store.RemainingVectorWALBytes(); needed > available {
			return 0, fmt.Errorf("%w: ingest needs %d bytes, %d available", ErrStorageQuotaExceeded, needed, available)
		}
	}
	return m.replayIngestWindows(ctx, spool, batchID, uniqueTexts, baseline, present, appendVectors)
}

// checkExistingSpoolRecord reports whether digest is already checkpointed in
// existing and rejects a spooled vector whose payload disagrees. Canonical
// payload equality avoids decoding both vectors on the common retry path.
func checkExistingSpoolRecord(existing *VectorWALReader, digest string, embedding []byte) (bool, error) {
	if existing == nil {
		return false, nil
	}
	existingB64, ok := existing.GetEmbedding(digest)
	if !ok {
		return false, nil
	}
	if equalStringBytes(existingB64, embedding) {
		return true, nil
	}
	existingVec, err := DecodeBase64Vector(existingB64)
	if err != nil {
		return false, nil
	}
	spooledVec, err := DecodeBase64Vector(string(embedding))
	if err != nil {
		return false, fmt.Errorf("%w: spooled ingest record: %w", ErrInvalidBatchFile, err)
	}
	if !slices.Equal(existingVec, spooledVec) {
		return false, fmt.Errorf("%w: conflicting duplicate embedding for digest %s", ErrInvalidBatchFile, digest)
	}
	return true, nil
}

func equalStringBytes(s string, b []byte) bool {
	if len(s) != len(b) {
		return false
	}
	for i := range b {
		if s[i] != b[i] {
			return false
		}
	}
	return true
}

// ingestWALBytesNeeded sums the spooled records not yet checkpointed, rejects
// a spooled record that conflicts with an existing WAL embedding, and returns
// the digests already present so replay skips re-reading the WAL.
func ingestWALBytesNeeded(ctx context.Context, spool *ingestSpool, existing *VectorWALReader) (needed int64, presentSet map[string]struct{}, err error) {
	presentSet = make(map[string]struct{})
	err = spool.scan(func(digest, embedding []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		present, err := checkExistingSpoolRecord(existing, string(digest), embedding)
		if err != nil {
			return err
		}
		if present {
			presentSet[string(digest)] = struct{}{}
			return nil
		}
		needed += int64(len(digest)+len(embedding)) + vectorWALRecordOverhead
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	return needed, presentSet, nil
}

// replayIngestWindows decodes the spooled records and flushes them in bounded
// windows, rolling the WAL back to baseline if any window or decode fails.
// Preflight already validated conflicts and computed present WAL digests.
func (m *Manager) replayIngestWindows(
	ctx context.Context,
	spool *ingestSpool,
	batchID string,
	uniqueTexts map[string]string,
	baseline int64,
	present map[string]struct{},
	appendVectors ingestAppender,
) (int, error) {
	recs := make([]VectorCheckpoint, 0, ingestWindowSize)
	texts := make([]string, 0, ingestWindowSize)
	vecs := make([][]float32, 0, ingestWindowSize)
	appended := 0
	flush := func() error {
		n := len(recs)
		if err := m.flushIngestWindow(ctx, batchID, baseline, recs, texts, vecs, appendVectors); err != nil {
			return err
		}
		appended += n
		recs = recs[:0]
		texts = texts[:0]
		vecs = vecs[:0]
		return nil
	}
	if err := ctx.Err(); err != nil {
		return 0, m.rollbackIngestWAL(batchID, baseline, err)
	}
	var flushErr error
	scanErr := spool.scan(func(digest, embedding []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := present[string(digest)]; ok {
			return nil
		}
		rec := VectorCheckpoint{Digest: string(digest), Embedding: string(embedding)}
		recs = append(recs, rec)
		if m.cache != nil {
			vec, err := DecodeBase64Vector(rec.Embedding)
			if err != nil {
				return fmt.Errorf("%w: spooled ingest record: %w", ErrInvalidBatchFile, err)
			}
			texts = append(texts, uniqueTexts[rec.Digest])
			vecs = append(vecs, vec)
		}
		if len(recs) == ingestWindowSize {
			if err := flush(); err != nil {
				flushErr = err
				return err
			}
		}
		return nil
	})
	if flushErr != nil {
		return 0, flushErr
	}
	if scanErr != nil {
		return 0, m.rollbackIngestWAL(batchID, baseline, scanErr)
	}
	if err := flush(); err != nil {
		return 0, err
	}
	return appended, nil
}

func (m *Manager) flushIngestWindow(
	ctx context.Context,
	batchID string,
	baseline int64,
	recs []VectorCheckpoint,
	texts []string,
	vecs [][]float32,
	appendVectors ingestAppender,
) error {
	if len(recs) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return m.rollbackIngestWAL(batchID, baseline, err)
	}
	if err := appendVectors(batchID, recs); err != nil {
		return m.rollbackIngestWAL(batchID, baseline, err)
	}
	if m.cache != nil {
		m.cache.SetMany(ctx, texts, CanonicalDim, vecs)
	}
	if err := ctx.Err(); err != nil {
		return m.rollbackIngestWAL(batchID, baseline, err)
	}
	return nil
}

// rollbackIngestWAL restores the checkpoint WAL to its pre-replay size so a
// failed multi-window replay does not leave a partially persisted ingest. It
// emits the canonical batch_wal_rollback event at WARN, adding rollback_error
// when the truncation itself failed.
func (m *Manager) rollbackIngestWAL(batchID string, baseline int64, cause error) error {
	attrs := []any{
		slog.String("event", eventBatchWALRollback),
		slog.String("batch_id", batchID),
		slog.Int64("baseline_bytes", baseline),
		slog.String("cause", cause.Error()),
	}
	if err := m.store.TruncateVectorWAL(batchID, baseline); err != nil {
		m.logger.Warn("batch wal rollback failed", append(attrs, slog.String("rollback_error", err.Error()))...)
		return fmt.Errorf("%w; wal rollback failed: %w", cause, err)
	}
	m.logger.Warn("batch wal rollback", attrs...)
	return cause
}

func classifyIngestScanError(err error) error {
	switch {
	case errors.Is(err, ErrFileTooLarge):
		return err
	case errors.Is(err, bufio.ErrTooLong):
		return fmt.Errorf("%w: ingest JSONL line exceeds %d bytes", ErrFileTooLarge, maxIngestLineBytes)
	case errors.Is(err, gzip.ErrChecksum), errors.Is(err, gzip.ErrHeader), errors.Is(err, io.ErrUnexpectedEOF):
		return fmt.Errorf("%w: corrupt compressed stream", ErrInvalidBatchFile)
	default:
		var corrupt flate.CorruptInputError
		if errors.As(err, &corrupt) {
			return fmt.Errorf("%w: corrupt compressed stream", ErrInvalidBatchFile)
		}
		return fmt.Errorf("read ingest stream: %w", err)
	}
}

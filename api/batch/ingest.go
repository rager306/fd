package batch

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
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
	enc      *json.Encoder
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
	spool.enc = json.NewEncoder(spool.bw)
	return spool, nil
}

// vectorWALRecordSize estimates the quota bytes a checkpoint record occupies.
func vectorWALRecordSize(rec VectorCheckpoint) int64 {
	return int64(len(rec.Digest)+len(rec.Embedding)) + vectorWALRecordOverhead
}

func (s *ingestSpool) append(rec VectorCheckpoint) error {
	recEst := vectorWALRecordSize(rec)
	if err := s.store.ReserveStorageBytes(recEst); err != nil {
		return fmt.Errorf("ingest spool: %w", err)
	}
	if err := s.enc.Encode(rec); err != nil {
		s.store.ReleaseStorageBytes(recEst)
		return fmt.Errorf("spool ingest record: %w", err)
	}
	s.n++
	s.est += recEst
	s.reserved += recEst
	return nil
}

// rewind flushes the spool and returns a decoder positioned at its first record.
func (s *ingestSpool) rewind() (*json.Decoder, error) {
	if err := s.bw.Flush(); err != nil {
		return nil, fmt.Errorf("flush ingest spool: %w", err)
	}
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind ingest spool: %w", err)
	}
	return json.NewDecoder(bufio.NewReaderSize(s.f, 64<<10)), nil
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
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}
		var rec IngestLine
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return nil, fmt.Errorf("%w: malformed JSONL at line %d", ErrInvalidBatchFile, lineNo)
		}
		vec, canonicalB64, fingerprint, err := decodeBase64VectorCanonical(rec.Embedding)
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
			if err := spool.append(VectorCheckpoint{Digest: rec.Digest, Embedding: canonicalB64}); err != nil {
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
	if m.store.MaxStorageBytes() > 0 {
		needed := spool.est
		if existing != nil {
			dec, err := spool.rewind()
			if err != nil {
				return 0, err
			}
			needed, err = ingestWALBytesNeeded(ctx, dec, existing)
			if err != nil {
				return 0, err
			}
			if needed == 0 {
				return 0, nil
			}
		}
		if available := m.store.RemainingVectorWALBytes(); needed > available {
			return 0, fmt.Errorf("%w: ingest needs %d bytes, %d available", ErrStorageQuotaExceeded, needed, available)
		}
	}
	dec, err := spool.rewind()
	if err != nil {
		return 0, err
	}
	return m.replayIngestWindows(ctx, dec, batchID, uniqueTexts, baseline, existing, appendVectors)
}

// checkExistingWALRecord reports whether rec.Digest is already checkpointed in
// existing and rejects a spooled vector whose decoded floats disagree.
func checkExistingWALRecord(existing *VectorWALReader, rec VectorCheckpoint) (bool, error) {
	if existing == nil {
		return false, nil
	}
	existingVec, ok := existing.Get(rec.Digest)
	if !ok {
		return false, nil
	}
	spooledVec, err := DecodeBase64Vector(rec.Embedding)
	if err != nil {
		return false, fmt.Errorf("%w: spooled ingest record: %w", ErrInvalidBatchFile, err)
	}
	if !slices.Equal(existingVec, spooledVec) {
		return false, fmt.Errorf("%w: conflicting duplicate embedding for digest %s", ErrInvalidBatchFile, rec.Digest)
	}
	return true, nil
}

// ingestWALBytesNeeded sums the spooled records not yet checkpointed and
// rejects a spooled record that conflicts with an existing WAL embedding.
func ingestWALBytesNeeded(ctx context.Context, dec *json.Decoder, existing *VectorWALReader) (int64, error) {
	var needed int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var rec VectorCheckpoint
		err := dec.Decode(&rec)
		if errors.Is(err, io.EOF) {
			return needed, nil
		}
		if err != nil {
			return 0, fmt.Errorf("%w: read ingest spool: %w", ErrInvalidBatchFile, err)
		}
		present, err := checkExistingWALRecord(existing, rec)
		if err != nil {
			return 0, err
		}
		if present {
			continue
		}
		needed += vectorWALRecordSize(rec)
	}
}

// replayIngestWindows decodes the spooled records and flushes them in bounded
// windows, rolling the WAL back to baseline if any window or decode fails.
func (m *Manager) replayIngestWindows(
	ctx context.Context,
	dec *json.Decoder,
	batchID string,
	uniqueTexts map[string]string,
	baseline int64,
	existing *VectorWALReader,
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
	for {
		if err := ctx.Err(); err != nil {
			return 0, m.rollbackIngestWAL(batchID, baseline, err)
		}
		var rec VectorCheckpoint
		err := dec.Decode(&rec)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, m.rollbackIngestWAL(batchID, baseline, fmt.Errorf("%w: read ingest spool: %w", ErrInvalidBatchFile, err))
		}
		present, err := checkExistingWALRecord(existing, rec)
		if err != nil {
			return 0, m.rollbackIngestWAL(batchID, baseline, err)
		}
		if present {
			continue
		}
		recs = append(recs, rec)
		// Pass 1 already validated every embedding; only the cache needs the
		// decoded vector again, so a nil cache skips the second decode.
		if m.cache != nil {
			vec, err := DecodeBase64Vector(rec.Embedding)
			if err != nil {
				return 0, m.rollbackIngestWAL(batchID, baseline, fmt.Errorf("%w: spooled ingest record: %w", ErrInvalidBatchFile, err))
			}
			texts = append(texts, uniqueTexts[rec.Digest])
			vecs = append(vecs, vec)
		}
		if len(recs) == ingestWindowSize {
			if err := flush(); err != nil {
				return 0, err
			}
		}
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
// failed multi-window replay does not leave a partially persisted ingest.
func (m *Manager) rollbackIngestWAL(batchID string, baseline int64, cause error) error {
	if err := m.store.TruncateVectorWAL(batchID, baseline); err != nil {
		return fmt.Errorf("%w; wal rollback failed: %w", cause, err)
	}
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

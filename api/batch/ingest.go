package batch

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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

func (s *ingestSpool) append(rec VectorCheckpoint) error {
	recEst := int64(len(rec.Digest)+len(rec.Embedding)) + vectorWALRecordOverhead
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
// for the parity gate, and spools accepted miss embeddings verbatim. Only the
// fixed canary set and this request's digest set stay in memory; each miss
// vector is decoded for validation and then dropped.
func decodeIngestToSpool(r io.Reader, allowedTexts map[string]string, spool *ingestSpool) (map[string][]float32, error) {
	allowedCanaries := allowedCanaryDigestSet()
	canaries := make(map[string][]float32, len(allowedCanaries))
	seen := make(map[string]struct{}, ingestWindowSize)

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
		// base64.StdEncoding ignores CR/LF, but JSON escapes each as two bytes;
		// strip them so the spool reservation matches the serialized record size.
		embedding := normalizeBase64Embedding(rec.Embedding)
		vec, err := DecodeBase64Vector(embedding)
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrInvalidBatchFile, lineNo, err)
		}
		switch rec.Type {
		case MissRecordCanary:
			if _, ok := allowedCanaries[rec.Digest]; ok {
				canaries[rec.Digest] = vec
			}
		case MissRecordMiss, "":
			if _, ok := allowedTexts[rec.Digest]; !ok {
				continue
			}
			if _, dup := seen[rec.Digest]; dup {
				continue
			}
			seen[rec.Digest] = struct{}{}
			if err := spool.append(VectorCheckpoint{Digest: rec.Digest, Embedding: embedding}); err != nil {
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

// normalizeBase64Embedding removes the CR/LF bytes that base64.StdEncoding
// accepts and ignores, keeping spooled embeddings canonical for exact size
// accounting.
func normalizeBase64Embedding(b64 string) string {
	if !strings.ContainsAny(b64, "\r\n") {
		return b64
	}
	return strings.NewReplacer("\r", "", "\n", "").Replace(b64)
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
) error {
	if spool.n == 0 {
		return nil
	}
	if m.store.MaxStorageBytes() > 0 {
		if available := m.store.RemainingVectorWALBytes(); spool.est > available {
			return fmt.Errorf("%w: ingest needs %d bytes, %d available", ErrStorageQuotaExceeded, spool.est, available)
		}
	}
	baseline, err := m.store.VectorWALSize(batchID)
	if err != nil {
		return err
	}
	dec, err := spool.rewind()
	if err != nil {
		return err
	}
	return m.replayIngestWindows(ctx, dec, batchID, uniqueTexts, baseline, appendVectors)
}

// replayIngestWindows decodes the spooled records and flushes them in bounded
// windows, rolling the WAL back to baseline if any window or decode fails.
func (m *Manager) replayIngestWindows(
	ctx context.Context,
	dec *json.Decoder,
	batchID string,
	uniqueTexts map[string]string,
	baseline int64,
	appendVectors ingestAppender,
) error {
	recs := make([]VectorCheckpoint, 0, ingestWindowSize)
	texts := make([]string, 0, ingestWindowSize)
	vecs := make([][]float32, 0, ingestWindowSize)
	flush := func() error {
		if len(recs) == 0 {
			return nil
		}
		if err := appendVectors(batchID, recs); err != nil {
			return m.rollbackIngestWAL(batchID, baseline, err)
		}
		if m.cache != nil {
			m.cache.SetMany(ctx, texts, CanonicalDim, vecs)
		}
		recs = recs[:0]
		texts = texts[:0]
		vecs = vecs[:0]
		return nil
	}
	for {
		var rec VectorCheckpoint
		err := dec.Decode(&rec)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return m.rollbackIngestWAL(batchID, baseline, fmt.Errorf("%w: read ingest spool: %w", ErrInvalidBatchFile, err))
		}
		recs = append(recs, rec)
		// Pass 1 already validated every embedding; only the cache needs the
		// decoded vector again, so a nil cache skips the second decode.
		if m.cache != nil {
			vec, err := DecodeBase64Vector(rec.Embedding)
			if err != nil {
				return m.rollbackIngestWAL(batchID, baseline, fmt.Errorf("%w: spooled ingest record: %w", ErrInvalidBatchFile, err))
			}
			texts = append(texts, uniqueTexts[rec.Digest])
			vecs = append(vecs, vec)
		}
		if len(recs) == ingestWindowSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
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
		return fmt.Errorf("read ingest stream: %w", err)
	}
}

package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"fd-api/cache"
	"fd-api/embed"
)

const (
	benchIngestMisses    = 128
	benchIngestExisting  = 32
	benchIngestBatchSize = 32 + benchIngestMisses
)

// benchIngestFixture builds an ingest payload whose misses are all allowed for
// the batch, plus the checkpoint records and text map used to seed an existing
// WAL for replay benchmarks.
func benchIngestFixture(b *testing.B) (payload []byte, records []VectorCheckpoint, texts map[string]string) {
	b.Helper()
	emb := newDeterministicEmbedder()
	texts = make(map[string]string, benchIngestMisses)
	records = make([]VectorCheckpoint, 0, benchIngestBatchSize)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, c := range CanaryTexts() {
		b64 := embed.EncodeEmbedding(emb.vectorFor(c.Text), embed.EncodingFormatBase64)
		if err := enc.Encode(IngestLine{Type: MissRecordCanary, Digest: c.Digest, Embedding: b64}); err != nil {
			b.Fatalf("encode canary: %v", err)
		}
		records = append(records, VectorCheckpoint{Digest: c.Digest, Embedding: b64})
	}
	for i := range benchIngestMisses {
		text := fmt.Sprintf("bench-ingest-item-%d", i)
		digest := DigestHex(text)
		texts[digest] = text
		b64 := embed.EncodeEmbedding(emb.vectorFor(text), embed.EncodingFormatBase64)
		if err := enc.Encode(IngestLine{Type: MissRecordMiss, Digest: digest, Embedding: b64}); err != nil {
			b.Fatalf("encode miss: %v", err)
		}
		records = append(records, VectorCheckpoint{Digest: digest, Embedding: b64})
	}
	return buf.Bytes(), records, texts
}

func BenchmarkDecodeIngestToSpool(b *testing.B) {
	store, err := NewStoreWithQuota(b.TempDir(), time.Hour, 1<<30)
	if err != nil {
		b.Fatalf("NewStoreWithQuota: %v", err)
	}
	payload, _, texts := benchIngestFixture(b)

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		spool, err := newIngestSpool(store)
		if err != nil {
			b.Fatalf("newIngestSpool: %v", err)
		}
		canaries, err := decodeIngestToSpool(bytes.NewReader(payload), texts, spool)
		spool.cleanup()
		if err != nil {
			b.Fatalf("decodeIngestToSpool: %v", err)
		}
		if len(canaries) != len(canaryCorpus) {
			b.Fatalf("decoded canaries = %d, want %d", len(canaries), len(canaryCorpus))
		}
	}
}

func BenchmarkReplayIngestSpool(b *testing.B) {
	dir := b.TempDir()
	store, err := NewStoreWithQuota(dir, time.Hour, 1<<30)
	if err != nil {
		b.Fatalf("NewStoreWithQuota: %v", err)
	}
	payload, records, texts := benchIngestFixture(b)
	batchID, err := GenerateID(batchIDPrefix)
	if err != nil {
		b.Fatalf("GenerateID: %v", err)
	}
	if err := store.AppendVectors(batchID, records[:benchIngestExisting]); err != nil {
		b.Fatalf("seed AppendVectors: %v", err)
	}
	spool, err := newIngestSpool(store)
	if err != nil {
		b.Fatalf("newIngestSpool: %v", err)
	}
	for _, rec := range records {
		if err := spool.append(rec); err != nil {
			b.Fatalf("spool append: %v", err)
		}
	}
	local := cache.NewLocalCacheWithBudget(benchIngestBatchSize, 16<<20, time.Minute)
	defer func() { _ = local.Close() }()
	tiered := cache.NewTieredCache(local, nil, time.Minute)
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: false}, store, nil, tiered, nil, nil, nil, MetricsHooks{})
	defer func() { _ = mgr.Close() }()
	defer spool.cleanup()
	ctx := context.Background()
	noopAppend := func(string, []VectorCheckpoint) error { return nil }

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		appended, err := mgr.replayIngestSpool(ctx, batchID, texts, spool, noopAppend)
		if err != nil {
			b.Fatalf("replayIngestSpool: %v", err)
		}
		if appended != benchIngestMisses {
			b.Fatalf("appended = %d, want %d", appended, benchIngestMisses)
		}
	}
}

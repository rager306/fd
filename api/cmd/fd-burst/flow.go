package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

type vectorProvider interface {
	EmbedRecords(ctx context.Context, records []missRecord, chunkSize, concurrency int) ([]ingestRecord, error)
}

type providerRun struct {
	ctx           context.Context
	providerCtx   context.Context
	cfg           config
	client        *fdClient
	spool         *spooledMisses
	provider      vectorProvider
	out           io.Writer
	started       time.Time
	canaries      []ingestRecord
	lastSummary   *ingestSummary
	totalIngested int
}

func (r *providerRun) run() error {
	if len(r.spool.Canaries) == 0 {
		return errors.New("misses stream returned zero golden canaries")
	}
	canaries, err := r.embedCanaries()
	if err != nil {
		return err
	}
	r.canaries = canaries
	if err := r.ingestAll(); err != nil {
		return err
	}
	if err := verifyCompleted(r.lastSummary); err != nil {
		return err
	}
	return r.printCompleted()
}

func (r *providerRun) embedCanaries() ([]ingestRecord, error) {
	canaryChunk := min(clampInt(r.cfg.chunkSize, 64), 32)
	vectors, err := r.provider.EmbedRecords(r.providerCtx, r.spool.Canaries, canaryChunk, 1)
	if err != nil {
		return nil, err
	}
	if err := validateProviderRecords(vectors, r.spool.Canaries); err != nil {
		return nil, err
	}
	return vectors, nil
}

func (r *providerRun) ingestAll() error {
	if r.spool.Misses == 0 {
		return r.ingest(nil)
	}
	return forEachMissWindow(r.spool.Path, r.cfg.ingestEvery, r.ingestWindow)
}

func (r *providerRun) ingestWindow(window []missRecord) (bool, error) {
	vectors, err := r.provider.EmbedRecords(r.providerCtx, window, r.cfg.chunkSize, r.cfg.concurrency)
	if err != nil {
		return false, err
	}
	if err := validateProviderRecords(vectors, window); err != nil {
		return false, err
	}
	if err := r.ingest(vectors); err != nil {
		return false, err
	}
	return r.completed(), nil
}

func (r *providerRun) ingest(misses []ingestRecord) error {
	summary, err := r.client.postIngest(r.ctx, r.cfg.batchID, ingestPayload{
		Canaries: r.canaries,
		Misses:   misses,
		UseGzip:  !r.cfg.noGzip,
	})
	if err != nil {
		return err
	}
	r.lastSummary = summary
	r.totalIngested += summary.VectorsIngested
	return r.printProgress()
}

func (r *providerRun) completed() bool {
	if r.lastSummary == nil {
		return false
	}
	return r.lastSummary.Status == statusCompleted
}

func (r *providerRun) printProgress() error {
	rate := textsPerSecond(r.totalIngested, r.started)
	_, err := fmt.Fprintf(r.out,
		"[fd-burst] progress=%d/%d rate=%.1f texts/s parity_min_cos=%.6f parity_max_l2_diff=%.6f remaining=%d status=%s\n",
		r.totalIngested, r.spool.Misses, rate,
		r.lastSummary.Parity.MinCosine, r.lastSummary.Parity.MaxL2Diff,
		r.lastSummary.RemainingMisses, r.lastSummary.Status,
	)
	return err
}

func (r *providerRun) printCompleted() error {
	rate := textsPerSecond(r.totalIngested, r.started)
	_, err := fmt.Fprintf(r.out,
		"[fd-burst] completed batch=%s status=%s output_file_id=%s min_cosine=%.6f max_l2_diff=%.6f texts/s=%.1f\n",
		r.cfg.batchID, r.lastSummary.Status, r.lastSummary.OutputFileID,
		r.lastSummary.Parity.MinCosine, r.lastSummary.Parity.MaxL2Diff, rate,
	)
	return err
}

func textsPerSecond(total int, started time.Time) float64 {
	elapsed := time.Since(started).Seconds()
	if elapsed <= 0 {
		return 0
	}
	return float64(total) / elapsed
}

func validateProviderRecords(got []ingestRecord, want []missRecord) error {
	if len(got) != len(want) {
		return fmt.Errorf("provider returned %d records for %d inputs", len(got), len(want))
	}
	for i := range got {
		if err := validateProviderRecord(got[i], want[i], i); err != nil {
			return err
		}
	}
	return nil
}

func validateProviderRecord(rec ingestRecord, want missRecord, index int) error {
	expectedType := want.Type
	if expectedType == "" {
		expectedType = recordMiss
	}
	if rec.Type != expectedType {
		return fmt.Errorf("provider record %d type=%q, want %q", index, rec.Type, expectedType)
	}
	if rec.Digest != want.Digest {
		return fmt.Errorf("provider record %d digest=%q, want %q", index, rec.Digest, want.Digest)
	}
	if rec.Embedding == "" {
		return fmt.Errorf("provider record %d missing embedding", index)
	}
	return nil
}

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

func validateProviderRecords(got []ingestRecord, want []missRecord) error {
	if len(got) != len(want) {
		return fmt.Errorf("provider returned %d records for %d inputs", len(got), len(want))
	}
	for i, rec := range got {
		expected := want[i]
		expectedType := expected.Type
		if expectedType == "" {
			expectedType = recordMiss
		}
		if rec.Type != expectedType {
			return fmt.Errorf("provider record %d type=%q, want %q", i, rec.Type, expectedType)
		}
		if rec.Digest != expected.Digest {
			return fmt.Errorf("provider record %d digest=%q, want %q", i, rec.Digest, expected.Digest)
		}
		if rec.Embedding == "" {
			return fmt.Errorf("provider record %d missing embedding", i)
		}
	}
	return nil
}

//nolint:gocyclo // checkpoint flow keeps canary, window, completion, and progress handling in one audited path.
func runProviderFlow(ctx, providerCtx context.Context, cfg config, client *fdClient, spool *spooledMisses, provider vectorProvider, out io.Writer, started time.Time) error {
	if len(spool.Canaries) == 0 {
		return errors.New("misses stream returned zero golden canaries")
	}
	canaryChunk := min(clampInt(cfg.chunkSize, 64), 32)
	canaryVecs, err := provider.EmbedRecords(providerCtx, spool.Canaries, canaryChunk, 1)
	if err != nil {
		return err
	}
	if err := validateProviderRecords(canaryVecs, spool.Canaries); err != nil {
		return err
	}

	var lastSummary *ingestSummary
	totalIngested := 0
	ingestChunk := func(missVecs []ingestRecord) error {
		summary, err := postIngest(ctx, client, cfg.batchID, canaryVecs, missVecs, !cfg.noGzip)
		if err != nil {
			return err
		}
		lastSummary = summary
		totalIngested += summary.VectorsIngested
		elapsedSeconds := time.Since(started).Seconds()
		rate := 0.0
		if elapsedSeconds > 0 {
			rate = float64(totalIngested) / elapsedSeconds
		}
		if _, err := fmt.Fprintf(out,
			"[fd-burst] progress=%d/%d rate=%.1f texts/s parity_min_cos=%.6f parity_max_l2_diff=%.6f remaining=%d status=%s\n",
			totalIngested, spool.Misses, rate,
			summary.Parity.MinCosine, summary.Parity.MaxL2Diff,
			summary.RemainingMisses, summary.Status,
		); err != nil {
			return err
		}
		return nil
	}

	if spool.Misses == 0 {
		if err := ingestChunk(nil); err != nil {
			return err
		}
	} else {
		err = forEachMissWindow(spool.Path, cfg.ingestEvery, func(window []missRecord) (bool, error) {
			missVecs, err := provider.EmbedRecords(providerCtx, window, cfg.chunkSize, cfg.concurrency)
			if err != nil {
				return false, err
			}
			if err := validateProviderRecords(missVecs, window); err != nil {
				return false, err
			}
			if err := ingestChunk(missVecs); err != nil {
				return false, err
			}
			if lastSummary != nil && lastSummary.Status == statusCompleted {
				return true, nil
			}
			return false, nil
		})
		if err != nil {
			return err
		}
	}
	if err := verifyCompleted(lastSummary); err != nil {
		return err
	}
	elapsed := time.Since(started)
	rate := 0.0
	if elapsed > 0 {
		rate = float64(totalIngested) / elapsed.Seconds()
	}
	if _, err := fmt.Fprintf(out,
		"[fd-burst] completed batch=%s status=%s output_file_id=%s min_cosine=%.6f max_l2_diff=%.6f texts/s=%.1f\n",
		cfg.batchID, lastSummary.Status, lastSummary.OutputFileID,
		lastSummary.Parity.MinCosine, lastSummary.Parity.MaxL2Diff, rate,
	); err != nil {
		return err
	}
	return nil
}

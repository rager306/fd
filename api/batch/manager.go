package batch

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"fd-api/cache"
	"fd-api/embed"
)

const (
	defaultWorkerChunkSize  = 4
	onlineYieldBaseDelay    = 150 * time.Millisecond
	gcSweepInterval         = 5 * time.Minute
	maxIngestLineBytes      = 1 << 20 // 1 MiB per vector JSONL record
	defaultLocalBurstCap    = 32
	ewmaSmoothingAlpha      = 0.25
	maxChunkEmbedRetryCount = 2
)

// MetricsHooks receives production batch lifecycle events for Prometheus.
// Any nil callback is a no-op.
type MetricsHooks struct {
	OnJobState    func(status string)
	OnChunk       func(runner, result string)
	OnCacheSaved  func(count int)
	OnParityCheck func(result string)
}

// Manager coordinates file uploads, batch validation/estimation, idle-aware
// local CPU background execution, restart recovery, and external GPU burst
// export/ingest with golden-vector parity gating.
type Manager struct {
	cfg            Config
	store          *Store
	embedder       embed.Embedder
	cache          *cache.TieredCache
	inFlightFn     func() int64
	subBatchSizeFn func() int
	logger         *slog.Logger
	hooks          MetricsHooks
	now            func() time.Time

	notifyCh chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	stopOnce sync.Once

	perfMu         sync.Mutex
	cpuSecsPerText float64

	canaryMu  sync.Mutex
	canaryRef map[string][]float32
}

// NewManager constructs a batch Manager. Call Start to launch background
// recovery/worker/GC goroutines, and Close during graceful shutdown.
func NewManager(
	cfg Config,
	store *Store,
	embedder embed.Embedder,
	tieredCache *cache.TieredCache,
	inFlightFn func() int64,
	subBatchSizeFn func() int,
	logger *slog.Logger,
	hooks MetricsHooks,
) *Manager {
	cfg = cfg.Normalized()
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		cfg:            cfg,
		store:          store,
		embedder:       embedder,
		cache:          tieredCache,
		inFlightFn:     inFlightFn,
		subBatchSizeFn: subBatchSizeFn,
		logger:         logger.With("component", "batch_manager"),
		hooks:          hooks,
		now:            time.Now,
		notifyCh:       make(chan struct{}, 1),
		ctx:            ctx,
		cancel:         cancel,
		cpuSecsPerText: defaultCPUSecsPerText,
	}
}

// Start launches the idle-aware local batch worker (if enabled) and the TTL GC loop.
func (m *Manager) Start() {
	if m.cfg.LocalWorkerEnabled {
		m.wg.Add(1)
		go m.workerLoop()
		m.wakeWorker()
	}
	m.wg.Add(1)
	go m.gcLoop()
}

// Close cancels background loops and waits for them to exit cleanly.
func (m *Manager) Close() error {
	m.stopOnce.Do(func() {
		m.cancel()
		m.wg.Wait()
	})
	return nil
}

// Store exposes the underlying file/batch store for read operations.
func (m *Manager) Store() *Store {
	return m.store
}

// Config returns the normalized batch configuration.
func (m *Manager) Config() Config {
	return m.cfg
}

// ActiveBatchCount returns the number of non-terminal batches.
func (m *Manager) ActiveBatchCount() int {
	return m.store.ActiveBatchCount()
}

// UploadFile validates purpose and streams an uploaded JSONL file to disk.
func (m *Manager) UploadFile(filename, purpose string, r io.Reader) (*FileObject, error) {
	if purpose == "" {
		purpose = FilePurposeBatch
	}
	if purpose != FilePurposeBatch {
		return nil, fmt.Errorf("%w: purpose must be %q", ErrInvalidBatchFile, FilePurposeBatch)
	}
	return m.store.SaveFile(filename, purpose, r, m.cfg.MaxFileBytes)
}

// CreateBatch validates input_file_id, deduplicates against the shared L1/L2
// cache, computes FDEstimate, and either completes immediately (100% cache hit),
// schedules on the local worker, or waits for an external GPU burst runner.
func (m *Manager) CreateBatch(ctx context.Context, req CreateBatchRequest) (*Job, error) {
	if strings.TrimSpace(req.Endpoint) != EndpointEmbeddings {
		return nil, fmt.Errorf("%w: only endpoint %q is supported", ErrInvalidBatchFile, EndpointEmbeddings)
	}
	execMode, err := parseExecutionMode(req.FDOptions)
	if err != nil {
		return nil, err
	}
	f, _, err := m.store.OpenFile(req.InputFileID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	parsed, valErrs, err := ParseInputFile(f, m.cfg.MaxRequestsPerBatch)
	if err != nil {
		return nil, err
	}
	b, ttl, err := m.newBatchJob(req)
	if err != nil {
		return nil, err
	}
	if len(valErrs) > 0 {
		return m.saveValidationFailure(b, valErrs)
	}
	return m.scheduleValidatedBatch(ctx, b, parsed, execMode, ttl)
}

func parseExecutionMode(opts *FDCreateOptions) (ExecutionMode, error) {
	mode := ExecutionAuto
	if opts != nil && opts.ExecutionMode != "" {
		mode = opts.ExecutionMode
	}
	switch mode {
	case ExecutionAuto, ExecutionLocal, ExecutionExternal:
		return mode, nil
	default:
		return "", fmt.Errorf("%w: execution_mode must be auto, local, or external", ErrInvalidBatchFile)
	}
}

func (m *Manager) newBatchJob(req CreateBatchRequest) (*Job, time.Duration, error) {
	batchID, err := GenerateID(batchIDPrefix)
	if err != nil {
		return nil, 0, err
	}
	now := m.now()
	ttl := m.resolveTTL(req.FDOptions)
	window := strings.TrimSpace(req.CompletionWindow)
	if window == "" {
		window = DefaultCompletionWindow
	}
	return &Job{
		ID:               batchID,
		Object:           ObjectBatch,
		Endpoint:         EndpointEmbeddings,
		InputFileID:      req.InputFileID,
		CompletionWindow: window,
		CreatedAt:        now.Unix(),
		ExpiresAt:        now.Add(ttl).Unix(),
		Metadata:         req.Metadata,
	}, ttl, nil
}

func (m *Manager) saveValidationFailure(b *Job, valErrs []ItemError) (*Job, error) {
	b.Status = StatusFailed
	b.FailedAt = m.now().Unix()
	b.Errors = &ErrorList{Object: ObjectList, Data: valErrs}
	if err := m.store.SaveBatch(b); err != nil {
		return nil, err
	}
	m.observeJobState(string(StatusFailed))
	return b, nil
}

func (m *Manager) scheduleValidatedBatch(ctx context.Context, b *Job, parsed *ParsedBatch, execMode ExecutionMode, ttl time.Duration) (*Job, error) {
	cached := m.lookupCachedDigests(ctx, parsed)
	hits := len(cached)
	misses := len(parsed.UniqueOrder) - hits
	if hits > 0 {
		m.observeCacheSaved(hits)
	}

	runner := m.chooseRunner(execMode, misses)
	b.RequestCounts = RequestCounts{Total: len(parsed.Requests)}
	b.FDEstimate = &FDEstimate{
		TotalTexts:         parsed.TotalTexts,
		UniqueTexts:        len(parsed.UniqueOrder),
		CacheHits:          hits,
		CacheMisses:        misses,
		EstimatedTokens:    parsed.EstimatedTokens,
		EstLocalCPUSeconds: math.Round(float64(misses)*m.currentCPUSecsPerText()*10) / 10,
		ExecutionMode:      execMode,
		ActiveRunner:       runner,
	}
	if misses == 0 {
		return m.completeFromVectors(b, parsed, cached, ttl)
	}

	b.Status = StatusInProgress
	b.InProgressAt = m.now().Unix()
	if err := m.store.SaveBatch(b); err != nil {
		return nil, err
	}
	m.observeJobState(string(StatusInProgress))
	if runner == RunnerLocal {
		m.wakeWorker()
	}
	return b, nil
}

// CancelBatch requests cancellation of a non-terminal batch.
func (m *Manager) CancelBatch(id string) (*Job, error) {
	now := m.now().Unix()
	updated, err := m.store.UpdateBatch(id, func(b *Job) error {
		if b.Status.IsTerminal() {
			return fmt.Errorf("%w: batch is already %s", ErrInvalidState, b.Status)
		}
		if b.FDEstimate != nil && b.FDEstimate.ActiveRunner == RunnerExternal {
			b.Status = StatusCancelled
			b.CancelledAt = now
			return nil
		}
		b.Status = StatusCancelling
		b.CancellingAt = now
		return nil
	})
	if err != nil {
		return nil, err
	}
	if updated.Status == StatusCancelled {
		m.store.RemoveVectorWAL(id)
		m.observeJobState(string(StatusCancelled))
	} else {
		m.wakeWorker()
	}
	return updated, nil
}

// ExportMisses streams the golden canary records followed by all still-uncached
// unique texts for batchID in JSONL format for an external GPU burst runner.
func (m *Manager) ExportMisses(ctx context.Context, batchID string, w io.Writer) error {
	b, err := m.store.GetBatch(batchID)
	if err != nil {
		return err
	}
	if b.Status.IsTerminal() {
		return fmt.Errorf("%w: batch is %s", ErrInvalidState, b.Status)
	}
	parsed, err := m.parseStoredInput(b.InputFileID)
	if err != nil {
		return err
	}
	known, err := m.loadKnownDigests(ctx, batchID, parsed)
	if err != nil {
		return err
	}

	bw := bufio.NewWriterSize(w, 64<<10)
	enc := json.NewEncoder(bw)
	for _, c := range CanaryTexts() {
		if err := enc.Encode(MissLine{Type: MissRecordCanary, Digest: c.Digest, Text: c.Text}); err != nil {
			return err
		}
	}
	for _, dig := range parsed.UniqueOrder {
		if _, ok := known[dig]; ok {
			continue
		}
		if err := enc.Encode(MissLine{Type: MissRecordMiss, Digest: dig, Text: parsed.UniqueTexts[dig]}); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// IngestVectors validates golden-vector parity against local TEI before
// accepting external GPU vectors into Valkey L2 and the batch's durable WAL.
// Supports both full single-shot and partial chunked ingests.
func (m *Manager) IngestVectors(ctx context.Context, batchID string, r io.Reader) (*IngestSummary, error) {
	b, err := m.store.GetBatch(batchID)
	if err != nil {
		return nil, err
	}
	if b.Status != StatusInProgress {
		return nil, fmt.Errorf("%w: batch status is %s, want in_progress", ErrInvalidState, b.Status)
	}
	parsed, err := m.parseStoredInput(b.InputFileID)
	if err != nil {
		return nil, err
	}

	candCanary, candMiss, rawMissB64, err := decodeIngestStream(r, parsed.UniqueTexts)
	if err != nil {
		return nil, err
	}

	refCanary, err := m.getCanaryReference(ctx)
	if err != nil {
		return nil, fmt.Errorf("compute local parity reference: %w", err)
	}
	parityReport, parityErr := VerifyParity(refCanary, candCanary, m.cfg.ParityMinCosine, m.cfg.ParityMaxL2Diff)
	if parityErr != nil {
		m.observeParity("failed")
		return &IngestSummary{BatchID: batchID, Status: b.Status, Parity: parityReport}, parityErr
	}
	m.observeParity("passed")

	if err := m.persistIngestedVectors(ctx, batchID, parsed, candMiss, rawMissB64); err != nil {
		return nil, err
	}
	return m.finalizeIngestProgress(ctx, b, parsed, parityReport, len(candMiss))
}

func (m *Manager) persistIngestedVectors(
	ctx context.Context,
	batchID string,
	parsed *ParsedBatch,
	candMiss map[string][]float32,
	rawMissB64 map[string]string,
) error {
	walRecs := make([]VectorCheckpoint, 0, len(candMiss))
	cacheTexts := make([]string, 0, len(candMiss))
	cacheVecs := make([][]float32, 0, len(candMiss))
	for dig, vec := range candMiss {
		walRecs = append(walRecs, VectorCheckpoint{Digest: dig, Embedding: rawMissB64[dig]})
		cacheTexts = append(cacheTexts, parsed.UniqueTexts[dig])
		cacheVecs = append(cacheVecs, vec)
	}
	if err := m.store.AppendVectors(batchID, walRecs); err != nil {
		return err
	}
	if m.cache != nil && len(cacheTexts) > 0 {
		m.cache.SetMany(ctx, cacheTexts, CanonicalDim, cacheVecs)
	}
	m.observeChunk(RunnerExternal, "success")
	return nil
}

func (m *Manager) finalizeIngestProgress(
	ctx context.Context,
	b *Job,
	parsed *ParsedBatch,
	parityReport ParityReport,
	ingestedCount int,
) (*IngestSummary, error) {
	known, err := m.loadKnownVectors(ctx, b.ID, parsed)
	if err != nil {
		return nil, err
	}
	remaining := max(len(parsed.UniqueOrder)-len(known), 0)
	summary := &IngestSummary{
		BatchID:         b.ID,
		Status:          b.Status,
		Parity:          parityReport,
		VectorsIngested: ingestedCount,
		RemainingMisses: remaining,
	}
	if remaining == 0 {
		completedBatch, err := m.completeFromVectors(b, parsed, known, m.remainingTTL(b))
		if err != nil {
			return nil, err
		}
		summary.Status = completedBatch.Status
		summary.OutputFileID = completedBatch.OutputFileID
		summary.CompletedAt = completedBatch.CompletedAt
		return summary, nil
	}
	_, _ = m.store.UpdateBatch(b.ID, func(cur *Job) error {
		if cur.FDEstimate != nil {
			cur.FDEstimate.IngestedVectors += ingestedCount
		}
		cur.RequestCounts.Completed = countCoveredRequests(parsed, known)
		return nil
	})
	return summary, nil
}

func decodeIngestStream(r io.Reader, allowedTexts map[string]string) (
	canaries map[string][]float32,
	misses map[string][]float32,
	missB64 map[string]string,
	err error,
) {
	canaries = make(map[string][]float32, len(canaryCorpus))
	misses = make(map[string][]float32)
	missB64 = make(map[string]string)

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
			return nil, nil, nil, fmt.Errorf("%w: malformed JSONL at line %d", ErrInvalidBatchFile, lineNo)
		}
		vec, err := DecodeBase64Vector(rec.Embedding)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%w: line %d: %w", ErrInvalidBatchFile, lineNo, err)
		}
		switch rec.Type {
		case MissRecordCanary:
			canaries[rec.Digest] = vec
		case MissRecordMiss, "":
			if _, ok := allowedTexts[rec.Digest]; ok {
				misses[rec.Digest] = vec
				missB64[rec.Digest] = rec.Embedding
			}
		default:
			return nil, nil, nil, fmt.Errorf("%w: unknown record type %q at line %d", ErrInvalidBatchFile, rec.Type, lineNo)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("read ingest stream: %w", err)
	}
	return canaries, misses, missB64, nil
}

func (m *Manager) workerLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		if m.ctx.Err() != nil {
			return
		}
		if processed := m.processNextLocalBatch(); processed {
			continue
		}
		select {
		case <-m.ctx.Done():
			return
		case <-m.notifyCh:
		case <-ticker.C:
		}
	}
}

func (m *Manager) processNextLocalBatch() bool {
	next := m.findNextLocalBatch()
	if next == nil {
		return false
	}
	if next.Status == StatusCancelling {
		m.finalizeCancelled(next.ID)
		return true
	}
	m.runLocalBatch(next)
	return true
}

func (m *Manager) findNextLocalBatch() *Job {
	batches := m.store.ListBatches()
	// FIFO: oldest pending local batch first.
	for i := len(batches) - 1; i >= 0; i-- {
		b := batches[i]
		if b.Status == StatusCancelling {
			return b
		}
		if b.Status == StatusInProgress && (b.FDEstimate == nil || b.FDEstimate.ActiveRunner == RunnerLocal) {
			return b
		}
	}
	return nil
}

func (m *Manager) runLocalBatch(b *Job) {
	parsed, err := m.parseStoredInput(b.InputFileID)
	if err != nil {
		m.failBatch(b.ID, "input_read_error", err.Error())
		return
	}
	known, err := m.loadKnownVectors(m.ctx, b.ID, parsed)
	if err != nil {
		m.failBatch(b.ID, "checkpoint_read_error", err.Error())
		return
	}
	if !m.drainMissingChunks(b.ID, parsed, known) {
		return
	}
	if _, err := m.completeFromVectors(b, parsed, known, m.remainingTTL(b)); err != nil {
		m.failBatch(b.ID, "materialize_error", err.Error())
	}
}

func (m *Manager) drainMissingChunks(batchID string, parsed *ParsedBatch, known map[string][]float32) bool {
	missing := collectMissingDigests(parsed.UniqueOrder, known)
	for offset := 0; offset < len(missing); {
		if !m.canContinueLocalBatch(batchID) || !m.waitUntilOnlineIdle() {
			return false
		}
		end := min(offset+m.effectiveChunkSize(), len(missing))
		if err := m.embedAndCheckpointChunk(batchID, missing[offset:end], parsed.UniqueTexts, known); err != nil {
			if m.ctx.Err() == nil {
				m.observeChunk(RunnerLocal, "error")
				m.failBatch(batchID, "backend_error", err.Error())
			}
			return false
		}
		m.observeChunk(RunnerLocal, "success")
		offset = end
		_, _ = m.store.UpdateBatch(batchID, func(cur *Job) error {
			cur.RequestCounts.Completed = countCoveredRequests(parsed, known)
			return nil
		})
	}
	return true
}

func (m *Manager) canContinueLocalBatch(batchID string) bool {
	if m.ctx.Err() != nil {
		return false
	}
	cur, err := m.store.GetBatch(batchID)
	if err != nil || cur.Status.IsTerminal() {
		return false
	}
	if cur.Status == StatusCancelling {
		m.finalizeCancelled(batchID)
		return false
	}
	return true
}

func collectMissingDigests(order []string, known map[string][]float32) []string {
	missing := make([]string, 0, len(order))
	for _, dig := range order {
		if _, ok := known[dig]; !ok {
			missing = append(missing, dig)
		}
	}
	return missing
}

func (m *Manager) remainingTTL(b *Job) time.Duration {
	if ttl := time.Until(time.Unix(b.ExpiresAt, 0)); ttl > 0 {
		return ttl
	}
	return m.cfg.Retention
}

func (m *Manager) embedAndCheckpointChunk(
	batchID string,
	chunkDigests []string,
	uniqueTexts map[string]string,
	known map[string][]float32,
) error {
	texts := make([]string, len(chunkDigests))
	for i, dig := range chunkDigests {
		texts[i] = uniqueTexts[dig]
	}
	started := m.now()
	vecs, err := m.embedder.Embed(m.ctx, texts)
	if err != nil {
		return err
	}
	if len(vecs) != len(texts) {
		return fmt.Errorf("embedder returned %d vectors, want %d", len(vecs), len(texts))
	}
	elapsed := m.now().Sub(started).Seconds()
	if elapsed > 0 && len(texts) > 0 {
		m.updateCPUSecsPerText(elapsed / float64(len(texts)))
	}

	walRecs := make([]VectorCheckpoint, len(chunkDigests))
	for i, dig := range chunkDigests {
		if len(vecs[i]) != CanonicalDim {
			return fmt.Errorf("embedder returned dim %d, want %d", len(vecs[i]), CanonicalDim)
		}
		known[dig] = vecs[i]
		walRecs[i] = VectorCheckpoint{
			Digest:    dig,
			Embedding: embed.EncodeEmbedding(vecs[i], embed.EncodingFormatBase64),
		}
	}
	if err := m.store.AppendVectors(batchID, walRecs); err != nil {
		return err
	}
	if m.cache != nil {
		m.cache.SetMany(m.ctx, texts, CanonicalDim, vecs)
	}
	return nil
}

func (m *Manager) waitUntilOnlineIdle() bool {
	if m.inFlightFn == nil {
		return true
	}
	for m.inFlightFn() > 0 {
		jitter := time.Duration(rand.Int64N(int64(onlineYieldBaseDelay))) //nolint:gosec // G404: non-security backoff jitter
		timer := time.NewTimer(onlineYieldBaseDelay + jitter)
		select {
		case <-m.ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return true
}

func (m *Manager) completeFromVectors(b *Job, parsed *ParsedBatch, known map[string][]float32, ttl time.Duration) (*Job, error) {
	now := m.now().Unix()
	outFile, errFile, completed, failed, err := MaterializeOutput(
		m.store,
		b.ID,
		parsed,
		func(digest string) ([]float32, bool) {
			v, ok := known[digest]
			return v, ok
		},
		m.cfg.ModelID,
		ttl,
	)
	if err != nil {
		return nil, err
	}

	b.Status = StatusCompleted
	b.FinalizingAt = now
	b.CompletedAt = now
	b.RequestCounts = RequestCounts{
		Total:     len(parsed.Requests),
		Completed: completed,
		Failed:    failed,
	}
	if outFile != nil {
		b.OutputFileID = outFile.ID
	}
	if errFile != nil {
		b.ErrorFileID = errFile.ID
	}
	if err := m.store.SaveBatch(b); err != nil {
		return nil, err
	}
	m.store.RemoveVectorWAL(b.ID)
	m.observeJobState(string(StatusCompleted))
	return b, nil
}

func (m *Manager) finalizeCancelled(batchID string) {
	now := m.now().Unix()
	_, _ = m.store.UpdateBatch(batchID, func(b *Job) error {
		b.Status = StatusCancelled
		b.CancelledAt = now
		return nil
	})
	m.store.RemoveVectorWAL(batchID)
	m.observeJobState(string(StatusCancelled))
}

func (m *Manager) failBatch(batchID, code, msg string) {
	now := m.now().Unix()
	_, _ = m.store.UpdateBatch(batchID, func(b *Job) error {
		b.Status = StatusFailed
		b.FailedAt = now
		b.Errors = &ErrorList{
			Object: ObjectList,
			Data:   []ItemError{{Code: code, Message: msg}},
		}
		return nil
	})
	m.observeJobState(string(StatusFailed))
}

func (m *Manager) gcLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(gcSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			if removed := m.store.SweepExpired(m.now()); removed > 0 {
				m.logger.Info("expired batch files reaped", "removed", removed)
			}
		}
	}
}

func (m *Manager) parseStoredInput(fileID string) (*ParsedBatch, error) {
	f, _, err := m.store.OpenFile(fileID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	parsed, valErrs, err := ParseInputFile(f, m.cfg.MaxRequestsPerBatch)
	if err != nil {
		return nil, err
	}
	if len(valErrs) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrInvalidBatchFile, valErrs[0].Message)
	}
	return parsed, nil
}

func (m *Manager) lookupCachedDigests(ctx context.Context, parsed *ParsedBatch) map[string][]float32 {
	out := make(map[string][]float32)
	if m.cache == nil || len(parsed.UniqueOrder) == 0 {
		return out
	}
	for start := 0; start < len(parsed.UniqueOrder); start += defaultCacheLookupSize {
		end := min(start+defaultCacheLookupSize, len(parsed.UniqueOrder))
		sliceDigests := parsed.UniqueOrder[start:end]
		sliceTexts := make([]string, len(sliceDigests))
		for i, dig := range sliceDigests {
			sliceTexts[i] = parsed.UniqueTexts[dig]
		}
		hits := m.cache.GetManyIfPresent(ctx, sliceTexts, CanonicalDim)
		for idx, vec := range hits {
			if len(vec) == CanonicalDim {
				out[sliceDigests[idx]] = vec
			}
		}
	}
	return out
}

func (m *Manager) loadKnownDigests(ctx context.Context, batchID string, parsed *ParsedBatch) (map[string]struct{}, error) {
	known := make(map[string]struct{})
	for dig := range m.lookupCachedDigests(ctx, parsed) {
		known[dig] = struct{}{}
	}
	wal, err := m.store.LoadVectors(batchID)
	if err != nil {
		return nil, err
	}
	for dig := range wal {
		known[dig] = struct{}{}
	}
	return known, nil
}

func (m *Manager) loadKnownVectors(ctx context.Context, batchID string, parsed *ParsedBatch) (map[string][]float32, error) {
	known := m.lookupCachedDigests(ctx, parsed)
	wal, err := m.store.LoadVectors(batchID)
	if err != nil {
		return nil, err
	}
	for dig, b64 := range wal {
		if _, exists := known[dig]; exists {
			continue
		}
		vec, err := DecodeBase64Vector(b64)
		if err != nil {
			continue
		}
		known[dig] = vec
	}
	return known, nil
}

func (m *Manager) getCanaryReference(ctx context.Context) (map[string][]float32, error) {
	m.canaryMu.Lock()
	defer m.canaryMu.Unlock()
	if m.canaryRef != nil {
		return m.canaryRef, nil
	}
	canaries := CanaryTexts()
	ref := make(map[string][]float32, len(canaries))
	chunkSize := m.effectiveChunkSize()
	for start := 0; start < len(canaries); start += chunkSize {
		end := min(start+chunkSize, len(canaries))
		texts := make([]string, end-start)
		for i := start; i < end; i++ {
			texts[i-start] = canaries[i].Text
		}
		vecs, err := m.embedder.Embed(ctx, texts)
		if err != nil {
			return nil, err
		}
		if len(vecs) != len(texts) {
			return nil, fmt.Errorf("local canary embed returned %d vectors, want %d", len(vecs), len(texts))
		}
		for i := start; i < end; i++ {
			ref[canaries[i].Digest] = vecs[i-start]
		}
	}
	m.canaryRef = ref
	return ref, nil
}

func (m *Manager) chooseRunner(mode ExecutionMode, misses int) string {
	if misses == 0 {
		return RunnerCache
	}
	if mode == ExecutionExternal {
		return RunnerExternal
	}
	if mode == ExecutionLocal {
		return RunnerLocal
	}
	if !m.cfg.LocalWorkerEnabled || misses > m.cfg.LocalAutoMaxTexts {
		return RunnerExternal
	}
	return RunnerLocal
}

func (m *Manager) resolveTTL(opts *FDCreateOptions) time.Duration {
	if opts != nil && opts.OutputTTLSec > 0 {
		d := time.Duration(opts.OutputTTLSec) * time.Second
		if d > 30*24*time.Hour {
			return 30 * 24 * time.Hour
		}
		return d
	}
	return m.cfg.Retention
}

func (m *Manager) effectiveChunkSize() int {
	if m.subBatchSizeFn != nil {
		if n := m.subBatchSizeFn(); n > 0 && n <= defaultLocalBurstCap {
			return n
		}
	}
	return defaultWorkerChunkSize
}

func (m *Manager) wakeWorker() {
	select {
	case m.notifyCh <- struct{}{}:
	default:
	}
}

func (m *Manager) currentCPUSecsPerText() float64 {
	m.perfMu.Lock()
	defer m.perfMu.Unlock()
	return m.cpuSecsPerText
}

func (m *Manager) updateCPUSecsPerText(sample float64) {
	m.perfMu.Lock()
	defer m.perfMu.Unlock()
	m.cpuSecsPerText = (1-ewmaSmoothingAlpha)*m.cpuSecsPerText + ewmaSmoothingAlpha*sample
}

func (m *Manager) observeJobState(status string) {
	if m.hooks.OnJobState != nil {
		m.hooks.OnJobState(status)
	}
}

func (m *Manager) observeChunk(runner, result string) {
	if m.hooks.OnChunk != nil {
		m.hooks.OnChunk(runner, result)
	}
}

func (m *Manager) observeCacheSaved(count int) {
	if m.hooks.OnCacheSaved != nil && count > 0 {
		m.hooks.OnCacheSaved(count)
	}
}

func (m *Manager) observeParity(result string) {
	if m.hooks.OnParityCheck != nil {
		m.hooks.OnParityCheck(result)
	}
}

func countCoveredRequests(parsed *ParsedBatch, known map[string][]float32) int {
	n := 0
	for _, req := range parsed.Requests {
		all := true
		for _, dig := range req.Digests {
			if _, ok := known[dig]; !ok {
				all = false
				break
			}
		}
		if all {
			n++
		}
	}
	return n
}

package batch

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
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
	chunkRetryBaseDelay     = 250 * time.Millisecond
	gcSweepInterval         = 5 * time.Minute
	maxIngestLineBytes      = 1 << 20 // 1 MiB per vector JSONL record
	defaultLocalBurstCap    = 32
	ewmaSmoothingAlpha      = 0.25
	maxChunkEmbedRetryCount = 2
	metricResultSuccess     = "success"
	metricResultError       = "error"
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
	isReadyFn      func() bool
	subBatchSizeFn func() int
	logger         *slog.Logger
	hooks          MetricsHooks
	now            func() time.Time

	notifyCh chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	stopOnce sync.Once

	batchLocksMu sync.Mutex
	batchLocks   map[string]*sync.Mutex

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
		batchLocks:     make(map[string]*sync.Mutex),
		cpuSecsPerText: defaultCPUSecsPerText,
	}
}

// SetReadyChecker configures a readiness predicate (e.g. lifecycle.State.IsReady)
// so the local batch worker waits for TEI warmup before dispatching chunks.
func (m *Manager) SetReadyChecker(fn func() bool) {
	m.isReadyFn = fn
}

func (m *Manager) lockBatch(batchID string) func() {
	m.batchLocksMu.Lock()
	mu, ok := m.batchLocks[batchID]
	if !ok {
		mu = &sync.Mutex{}
		m.batchLocks[batchID] = mu
	}
	m.batchLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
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
	if execMode == ExecutionLocal && !m.cfg.LocalWorkerEnabled {
		return nil, fmt.Errorf("%w: execution_mode=local requires FD_BATCH_LOCAL_WORKER_ENABLED=true", ErrInvalidBatchFile)
	}

	b, ttl, err := m.newBatchJob(req)
	if err != nil {
		return nil, err
	}
	// Publish StatusValidating under the store lock before opening/parsing
	// so DeleteFile or SweepExpired cannot remove InputFileID mid-validation.
	if err := m.store.CreateBatchEntry(b); err != nil {
		return nil, err
	}

	f, _, err := m.store.OpenFile(req.InputFileID)
	if err != nil {
		m.store.DeleteBatchIfValidating(b.ID)
		return nil, err
	}
	defer func() { _ = f.Close() }()

	parsed, valErrs, err := ParseInputFile(f, m.cfg.MaxRequestsPerBatch)
	if err != nil {
		m.store.DeleteBatchIfValidating(b.ID)
		return nil, err
	}
	if len(valErrs) > 0 {
		return m.saveValidationFailure(b, valErrs)
	}
	job, err := m.scheduleValidatedBatch(ctx, b, parsed, execMode, ttl)
	if err != nil {
		m.store.DeleteBatchIfValidating(b.ID)
		return nil, err
	}
	return job, nil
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
		Status:           StatusValidating,
		CreatedAt:        now.Unix(),
		ExpiresAt:        now.Add(ttl).Unix(),
		Metadata:         req.Metadata,
	}, ttl, nil
}

func (m *Manager) saveValidationFailure(b *Job, valErrs []ItemError) (*Job, error) {
	now := m.now().Unix()
	updated, err := m.store.UpdateBatch(b.ID, func(cur *Job) error {
		cur.Status = StatusFailed
		cur.FailedAt = now
		cur.Errors = &ErrorList{Object: ObjectList, Data: valErrs}
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.observeJobState(string(StatusFailed))
	return updated, nil
}

func (m *Manager) scheduleValidatedBatch(ctx context.Context, b *Job, parsed *ParsedBatch, execMode ExecutionMode, ttl time.Duration) (*Job, error) {
	cached := m.lookupCachedDigestSet(ctx, parsed)
	hits := len(cached)
	misses := len(parsed.UniqueOrder) - hits
	if hits > 0 {
		m.observeCacheSaved(hits)
	}

	runner := m.chooseRunner(execMode, misses)
	est := &FDEstimate{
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
		b.FDEstimate = est
		completedJob, err := m.completeLazy(ctx, b, StatusValidating, parsed, ttl, 0, true)
		if err == nil {
			return completedJob, nil
		}
		if !errors.Is(err, errMissingVector) {
			return nil, err
		}
		// Cache entries evicted between digest check and materialization: recompute
		// live miss count and schedule normally as in_progress instead of failing.
		cached = m.lookupCachedDigestSet(ctx, parsed)
		hits = len(cached)
		misses = max(len(parsed.UniqueOrder)-hits, 1)
		runner = m.chooseRunner(execMode, misses)
		est.CacheHits = hits
		est.CacheMisses = misses
		est.EstLocalCPUSeconds = math.Round(float64(misses)*m.currentCPUSecsPerText()*10) / 10
		est.ActiveRunner = runner
	}

	now := m.now().Unix()
	updated, err := m.store.UpdateBatch(b.ID, func(cur *Job) error {
		if cur.Status != StatusValidating {
			return fmt.Errorf("%w: batch changed to %s during validation", ErrInvalidState, cur.Status)
		}
		cur.RequestCounts = RequestCounts{Total: len(parsed.Requests)}
		cur.FDEstimate = est
		cur.Status = StatusInProgress
		cur.InProgressAt = now
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.observeJobState(string(StatusInProgress))
	if runner == RunnerLocal {
		m.wakeWorker()
	}
	return updated, nil
}

// CancelBatch requests cancellation of a non-terminal batch.
func (m *Manager) CancelBatch(id string) (*Job, error) {
	now := m.now().Unix()
	updated, err := m.store.UpdateBatch(id, func(b *Job) error {
		if b.Status.IsTerminal() {
			return fmt.Errorf("%w: batch is already %s", ErrInvalidState, b.Status)
		}
		if !m.cfg.LocalWorkerEnabled || (b.FDEstimate != nil && b.FDEstimate.ActiveRunner == RunnerExternal) {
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
	unlock := m.lockBatch(batchID)
	defer unlock()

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
		m.observeChunk(RunnerExternal, metricResultError)
		return nil, err
	}

	refCanary, err := m.getCanaryReference(ctx)
	if err != nil {
		m.observeChunk(RunnerExternal, metricResultError)
		return nil, fmt.Errorf("compute local parity reference: %w", err)
	}
	parityReport, parityErr := VerifyParity(refCanary, candCanary, m.cfg.ParityMinCosine, m.cfg.ParityMaxL2Diff)
	if parityErr != nil {
		m.observeParity("failed")
		m.observeChunk(RunnerExternal, metricResultError)
		return &IngestSummary{BatchID: batchID, Status: b.Status, Parity: parityReport}, parityErr
	}
	m.observeParity("passed")

	// Re-verify batch is still in_progress before writing WAL or Valkey in case
	// CancelBatch or SweepExpired ran while the stream was being decoded.
	cur, err := m.store.GetBatch(batchID)
	if err != nil {
		return nil, err
	}
	if cur.Status != StatusInProgress {
		return nil, fmt.Errorf("%w: batch status changed to %s during ingest", ErrInvalidState, cur.Status)
	}

	if err := m.persistIngestedVectors(ctx, batchID, parsed, candMiss, rawMissB64); err != nil {
		return nil, err
	}
	return m.finalizeIngestProgress(ctx, cur, parsed, parityReport, len(candMiss))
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
		for start := 0; start < len(cacheTexts); start += defaultCacheLookupSize {
			end := min(start+defaultCacheLookupSize, len(cacheTexts))
			m.cache.SetMany(ctx, cacheTexts[start:end], CanonicalDim, cacheVecs[start:end])
		}
	}
	m.observeChunk(RunnerExternal, metricResultSuccess)
	return nil
}

func (m *Manager) finalizeIngestProgress(
	ctx context.Context,
	b *Job,
	parsed *ParsedBatch,
	parityReport ParityReport,
	ingestedCount int,
) (*IngestSummary, error) {
	known, err := m.loadKnownDigests(ctx, b.ID, parsed)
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
		completedBatch, err := m.completeLazy(ctx, b, StatusInProgress, parsed, m.remainingTTL(b), ingestedCount, true)
		if err == nil {
			summary.Status = completedBatch.Status
			summary.OutputFileID = completedBatch.OutputFileID
			summary.CompletedAt = completedBatch.CompletedAt
			return summary, nil
		}
		if !errors.Is(err, errMissingVector) {
			return nil, err
		}
		// Previously cached entries expired/evicted before finalization; keep batch
		// in_progress with refreshed remaining_misses so burst worker can backfill them.
		known, err = m.loadKnownDigests(ctx, b.ID, parsed)
		if err != nil {
			return nil, err
		}
		remaining = max(len(parsed.UniqueOrder)-len(known), 1)
		summary.RemainingMisses = remaining
	}
	updated, err := m.store.UpdateBatch(b.ID, func(cur *Job) error {
		if cur.Status != StatusInProgress {
			return fmt.Errorf("%w: batch status is %s", ErrInvalidState, cur.Status)
		}
		if cur.FDEstimate != nil {
			cur.FDEstimate.IngestedVectors += ingestedCount
		}
		cur.RequestCounts.Completed = countCoveredRequests(parsed, known)
		return nil
	})
	if err != nil {
		return nil, err
	}
	summary.Status = updated.Status
	return summary, nil
}

func allowedCanaryDigestSet() map[string]struct{} {
	canaries := CanaryTexts()
	allowed := make(map[string]struct{}, len(canaries))
	for _, c := range canaries {
		allowed[c.Digest] = struct{}{}
	}
	return allowed
}

func decodeIngestStream(r io.Reader, allowedTexts map[string]string) (
	canaries map[string][]float32,
	misses map[string][]float32,
	missB64 map[string]string,
	err error,
) {
	allowedCanaries := allowedCanaryDigestSet()
	canaries = make(map[string][]float32, len(allowedCanaries))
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
		if err := recordIngestLine(rec, vec, lineNo, allowedCanaries, allowedTexts, canaries, misses, missB64); err != nil {
			return nil, nil, nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, nil, classifyIngestScanError(err)
	}
	return canaries, misses, missB64, nil
}

func recordIngestLine(
	rec IngestLine,
	vec []float32,
	lineNo int,
	allowedCanaries map[string]struct{},
	allowedTexts map[string]string,
	canaries map[string][]float32,
	misses map[string][]float32,
	missB64 map[string]string,
) error {
	switch rec.Type {
	case MissRecordCanary:
		if _, ok := allowedCanaries[rec.Digest]; ok {
			canaries[rec.Digest] = vec
		}
		return nil
	case MissRecordMiss, "":
		if _, ok := allowedTexts[rec.Digest]; ok {
			misses[rec.Digest] = vec
			missB64[rec.Digest] = rec.Embedding
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown record type %q at line %d", ErrInvalidBatchFile, rec.Type, lineNo)
	}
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
	const maxEvictionRecoveryPasses = 3
	for pass := 0; pass < maxEvictionRecoveryPasses; pass++ {
		known, err := m.loadKnownDigests(m.ctx, b.ID, parsed)
		if err != nil {
			m.failBatch(b.ID, "checkpoint_read_error", err.Error())
			return
		}
		if !m.drainMissingChunks(b.ID, parsed, known) {
			return
		}
		done, retry := m.tryCompleteLocalBatch(b, parsed)
		if done || !retry {
			return
		}
	}
	m.failBatch(b.ID, "materialize_error", errMissingVector.Error())
}

func (m *Manager) tryCompleteLocalBatch(b *Job, parsed *ParsedBatch) (done, retry bool) {
	unlock := m.lockBatch(b.ID)
	defer unlock()
	if !m.canContinueLocalBatch(b.ID) {
		return true, false
	}
	_, err := m.completeLazy(m.ctx, b, StatusInProgress, parsed, m.remainingTTL(b), 0, true)
	if err == nil || errors.Is(err, ErrInvalidState) {
		return true, false
	}
	if errors.Is(err, errMissingVector) {
		// Cache entries present at pass start expired or were evicted during CPU work;
		// re-run drainMissingChunks to embed only the missing digests into WAL + cache.
		return false, true
	}
	m.failBatch(b.ID, "materialize_error", err.Error())
	return true, false
}

func (m *Manager) drainMissingChunks(batchID string, parsed *ParsedBatch, known map[string]struct{}) bool {
	missing := collectMissingDigests(parsed.UniqueOrder, known)
	for offset := 0; offset < len(missing); {
		if !m.canContinueLocalBatch(batchID) || !m.waitUntilReadyAndIdle() {
			return false
		}
		end := min(offset+m.effectiveChunkSize(), len(missing))
		if err := m.embedAndCheckpointChunk(batchID, missing[offset:end], parsed.UniqueTexts, known); err != nil {
			if m.ctx.Err() == nil {
				m.observeChunk(RunnerLocal, metricResultError)
				m.failBatch(batchID, "backend_error", err.Error())
			}
			return false
		}
		m.observeChunk(RunnerLocal, metricResultSuccess)
		offset = end
		_, _ = m.store.UpdateBatch(batchID, func(cur *Job) error {
			if cur.Status != StatusInProgress {
				return nil
			}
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

func collectMissingDigests(order []string, known map[string]struct{}) []string {
	missing := make([]string, 0, len(order))
	for _, dig := range order {
		if _, ok := known[dig]; !ok {
			missing = append(missing, dig)
		}
	}
	return missing
}

func (m *Manager) remainingTTL(b *Job) time.Duration {
	if ttl := time.Unix(b.ExpiresAt, 0).Sub(m.now()); ttl > 0 {
		return ttl
	}
	return m.cfg.Retention
}

func (m *Manager) embedChunkWithRetry(texts []string) ([][]float32, error) {
	var lastErr error
	for attempt := 0; attempt <= maxChunkEmbedRetryCount; attempt++ {
		if attempt > 0 {
			jitter := time.Duration(rand.Int64N(int64(chunkRetryBaseDelay))) //nolint:gosec // G404: non-security backoff jitter
			delay := time.Duration(attempt)*chunkRetryBaseDelay + jitter
			timer := time.NewTimer(delay)
			select {
			case <-m.ctx.Done():
				timer.Stop()
				return nil, m.ctx.Err()
			case <-timer.C:
			}
		}
		vecs, err := m.embedder.Embed(m.ctx, texts)
		if err == nil {
			return vecs, nil
		}
		if m.ctx.Err() != nil {
			return nil, m.ctx.Err()
		}
		lastErr = err
	}
	return nil, lastErr
}

func (m *Manager) embedAndCheckpointChunk(
	batchID string,
	chunkDigests []string,
	uniqueTexts map[string]string,
	known map[string]struct{},
) error {
	texts := make([]string, len(chunkDigests))
	for i, dig := range chunkDigests {
		texts[i] = uniqueTexts[dig]
	}
	started := m.now()
	vecs, err := m.embedChunkWithRetry(texts)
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
	for _, dig := range chunkDigests {
		known[dig] = struct{}{}
	}
	return nil
}

func (m *Manager) waitUntilReadyAndIdle() bool {
	for (m.isReadyFn != nil && !m.isReadyFn()) || (m.inFlightFn != nil && m.inFlightFn() > 0) {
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

func (m *Manager) completeLazy(
	ctx context.Context,
	b *Job,
	expectedStatus Status,
	parsed *ParsedBatch,
	ttl time.Duration,
	ingestedDelta int,
	strict bool,
) (*Job, error) {
	walReader, err := m.store.OpenVectorWALReader(b.ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = walReader.Close() }()

	now := m.now().Unix()
	outFile, errFile, completed, failed, err := MaterializeOutputBatched(
		m.store,
		b.ID,
		parsed,
		m.resolveBatchVectorWindow(ctx, parsed, walReader),
		m.cfg.ModelID,
		ttl,
		strict,
	)
	_ = walReader.Close()
	if err != nil {
		m.cleanupOrphanFiles(outFile, errFile)
		return nil, err
	}

	var observedStatus Status
	updated, err := m.store.UpdateBatch(b.ID, func(cur *Job) error {
		observedStatus = cur.Status
		return applyBatchCompletion(cur, b, expectedStatus, len(parsed.Requests), completed, failed, ingestedDelta, outFile, errFile, now)
	})
	if err != nil {
		m.cleanupOrphanFiles(outFile, errFile)
		if observedStatus == StatusCancelling {
			m.finalizeCancelled(b.ID)
		}
		return nil, err
	}
	m.store.RemoveVectorWAL(b.ID)
	m.observeJobState(string(StatusCompleted))
	return updated, nil
}

func (m *Manager) resolveBatchVectorWindow(
	ctx context.Context,
	parsed *ParsedBatch,
	walReader *VectorWALReader,
) func([]string) map[string][]float32 {
	return func(digests []string) map[string][]float32 {
		res := make(map[string][]float32, len(digests))
		m.fillCachedVectors(ctx, parsed.UniqueTexts, digests, res)
		for _, dig := range digests {
			if _, ok := res[dig]; ok {
				continue
			}
			if vec, ok := walReader.Get(dig); ok {
				res[dig] = vec
			}
		}
		return res
	}
}

func (m *Manager) fillCachedVectors(
	ctx context.Context,
	uniqueTexts map[string]string,
	digests []string,
	dst map[string][]float32,
) {
	if m.cache == nil || len(digests) == 0 {
		return
	}
	texts := make([]string, 0, len(digests))
	order := make([]string, 0, len(digests))
	for _, dig := range digests {
		if text, ok := uniqueTexts[dig]; ok {
			texts = append(texts, text)
			order = append(order, dig)
		}
	}
	if len(texts) == 0 {
		return
	}
	hits := m.cache.GetManyIfPresent(ctx, texts, CanonicalDim)
	for idx, vec := range hits {
		if len(vec) == CanonicalDim {
			dst[order[idx]] = vec
		}
	}
}

func applyBatchCompletion(
	cur, b *Job,
	expectedStatus Status,
	total, completed, failed, ingestedDelta int,
	outFile, errFile *FileObject,
	now int64,
) error {
	if cur.Status != expectedStatus {
		return fmt.Errorf("%w: batch status is %s, expected %s", ErrInvalidState, cur.Status, expectedStatus)
	}
	cur.Status = StatusCompleted
	cur.FinalizingAt = now
	cur.CompletedAt = now
	cur.RequestCounts = RequestCounts{
		Total:     total,
		Completed: completed,
		Failed:    failed,
	}
	if b.FDEstimate != nil && cur.FDEstimate == nil {
		est := *b.FDEstimate
		cur.FDEstimate = &est
	}
	if cur.FDEstimate != nil && ingestedDelta > 0 {
		cur.FDEstimate.IngestedVectors += ingestedDelta
	}
	if outFile != nil {
		cur.OutputFileID = outFile.ID
	}
	if errFile != nil {
		cur.ErrorFileID = errFile.ID
	}
	return nil
}

func (m *Manager) cleanupOrphanFiles(files ...*FileObject) {
	for _, f := range files {
		if f != nil {
			_ = m.store.DeleteFile(f.ID)
		}
	}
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
		if b.Status.IsTerminal() {
			return nil
		}
		b.Status = StatusFailed
		b.FailedAt = now
		b.Errors = &ErrorList{
			Object: ObjectList,
			Data:   []ItemError{{Code: code, Message: msg}},
		}
		return nil
	})
	m.store.RemoveVectorWAL(batchID)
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
			expired, removed := m.store.SweepExpired(m.now())
			for range expired {
				m.observeJobState(string(StatusExpired))
			}
			if expired > 0 || removed > 0 {
				m.logger.Info("expired batch sweep completed", "expired_batches", expired, "removed_files", removed)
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

func (m *Manager) lookupCachedDigestSet(ctx context.Context, parsed *ParsedBatch) map[string]struct{} {
	out := make(map[string]struct{})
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
				out[sliceDigests[idx]] = struct{}{}
			}
		}
	}
	return out
}

func (m *Manager) loadKnownDigests(ctx context.Context, batchID string, parsed *ParsedBatch) (map[string]struct{}, error) {
	known := m.lookupCachedDigestSet(ctx, parsed)
	walDigests, err := m.store.LoadVectorDigests(batchID)
	if err != nil {
		return nil, err
	}
	for dig := range walDigests {
		known[dig] = struct{}{}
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

func countCoveredRequests(parsed *ParsedBatch, known map[string]struct{}) int {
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

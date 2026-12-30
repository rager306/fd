package batch

import (
	"bufio"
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
	"fd-api/internal/embedkit"

	"golang.org/x/sync/singleflight"
)

const (
	defaultWorkerChunkSize = 4
	onlineYieldBaseDelay   = 150 * time.Millisecond
	gcSweepInterval        = 5 * time.Minute
	maxIngestLineBytes     = 1 << 20 // 1 MiB per vector JSONL record
	defaultLocalBurstCap   = 32
	ewmaSmoothingAlpha     = 0.25
	metricResultSuccess    = "success"
	metricResultError      = "error"
	maxOutputTTLSeconds    = 30 * 24 * 60 * 60
)

// Canonical structured slog event names emitted by the batch lifecycle. Every
// batch-scoped event carries batch_id.
const (
	eventBatchTransition        = "batch_transition"
	eventBatchParity            = "batch_parity"
	eventBatchWALRollback       = "batch_wal_rollback"
	eventManagerShutdownTimeout = "batch_manager_shutdown_timeout"
)

// defaultShutdownTimeout bounds how long Close waits for background loops to
// exit after cancellation before returning ErrShutdownTimeout.
const defaultShutdownTimeout = 5 * time.Second

// ErrShutdownTimeout is returned by Manager.Close when a background loop is
// still running shutdownTimeout after cancellation.
var ErrShutdownTimeout = errors.New("batch manager shutdown timed out waiting for background loops")

var errLocalDrainStopped = errors.New("local drain stopped")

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

	notifyCh        chan struct{}
	ctx             context.Context
	cancel          context.CancelFunc
	wg              sync.WaitGroup
	stopOnce        sync.Once
	shutdownTimeout time.Duration // bounded Close wait; overridable in tests
	closeErr        error         // computed once inside stopOnce and returned by every Close call

	batchLocksMu sync.Mutex
	batchLocks   map[string]*batchLockEntry

	perfMu         sync.Mutex
	cpuSecsPerText float64

	canaryMu    sync.Mutex
	canaryCache *canaryReferenceCache
	canaryGroup singleflight.Group
}

type canaryReferenceCache struct {
	model string
	ref   map[string][]float32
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
		cfg:             cfg,
		store:           store,
		embedder:        embedder,
		cache:           tieredCache,
		inFlightFn:      inFlightFn,
		subBatchSizeFn:  subBatchSizeFn,
		logger:          logger.With("component", "batch_manager"),
		hooks:           hooks,
		now:             time.Now,
		notifyCh:        make(chan struct{}, 1),
		ctx:             ctx,
		cancel:          cancel,
		batchLocks:      make(map[string]*batchLockEntry),
		cpuSecsPerText:  defaultCPUSecsPerText,
		shutdownTimeout: defaultShutdownTimeout,
	}
}

// SetReadyChecker configures a readiness predicate (e.g. lifecycle.State.IsReady)
// so the local batch worker waits for TEI warmup before dispatching chunks.
func (m *Manager) SetReadyChecker(fn func() bool) {
	m.isReadyFn = fn
}

type batchLockEntry struct {
	sem  chan struct{}
	refs int
}

func (m *Manager) lockBatch(ctx context.Context, batchID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.batchLocksMu.Lock()
	entry, ok := m.batchLocks[batchID]
	if !ok {
		entry = &batchLockEntry{sem: make(chan struct{}, 1)}
		m.batchLocks[batchID] = entry
	}
	entry.refs++
	m.batchLocksMu.Unlock()

	select {
	case entry.sem <- struct{}{}:
		return func() {
			<-entry.sem
			m.releaseBatchLockRef(batchID, entry)
		}, nil
	case <-ctx.Done():
		m.releaseBatchLockRef(batchID, entry)
		return nil, ctx.Err()
	}
}

func (m *Manager) releaseBatchLockRef(batchID string, entry *batchLockEntry) {
	m.batchLocksMu.Lock()
	entry.refs--
	if entry.refs == 0 {
		delete(m.batchLocks, batchID)
	}
	m.batchLocksMu.Unlock()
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

// Close cancels background loops and waits up to shutdownTimeout for them to
// exit. A loop that outlives the deadline (e.g. blocked on a backend call that
// ignores context) produces a WARN timeout event and a wrapped
// ErrShutdownTimeout instead of hanging graceful shutdown. Every call returns
// the same result.
func (m *Manager) Close() error {
	m.stopOnce.Do(func() {
		m.cancel()
		loopsDone := make(chan struct{})
		go func() {
			m.wg.Wait()
			close(loopsDone)
		}()
		timer := time.NewTimer(m.shutdownTimeout)
		defer timer.Stop()
		select {
		case <-loopsDone:
		case <-timer.C:
			m.closeErr = fmt.Errorf("%w after %s", ErrShutdownTimeout, m.shutdownTimeout)
			m.logger.Warn("batch manager close timed out",
				slog.String("event", eventManagerShutdownTimeout),
				slog.Any("error", m.closeErr),
				slog.String("timeout", m.shutdownTimeout.String()),
			)
		}
	})
	return m.closeErr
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
		return nil, m.discardValidatingBatch(b.ID, err)
	}
	defer func() { _ = f.Close() }()

	parsed, valErrs, err := ParseInputFile(f, m.cfg.MaxRequestsPerBatch)
	if err != nil {
		return nil, m.discardValidatingBatch(b.ID, err)
	}
	if len(valErrs) > 0 {
		failed, err := m.saveValidationFailure(b, valErrs, parsed.ValidationErrorCount)
		if err != nil {
			return nil, m.discardValidatingBatch(b.ID, err)
		}
		return failed, nil
	}
	job, err := m.scheduleValidatedBatch(ctx, b, parsed, execMode, ttl)
	if err != nil {
		return nil, m.discardValidatingBatch(b.ID, err)
	}
	return job, nil
}

// discardValidatingBatch removes an uncommitted validating batch and joins
// any cleanup failure with the original cause.
func (m *Manager) discardValidatingBatch(batchID string, cause error) error {
	if cleanupErr := m.store.DeleteBatchIfValidating(batchID); cleanupErr != nil {
		return errors.Join(cause, cleanupErr)
	}
	return cause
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
	ttl, err := m.resolveTTL(req.FDOptions)
	if err != nil {
		return nil, 0, err
	}
	batchID, err := GenerateID(batchIDPrefix)
	if err != nil {
		return nil, 0, err
	}
	now := m.now()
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

func (m *Manager) saveValidationFailure(b *Job, valErrs []ItemError, totalErrors int) (*Job, error) {
	now := m.now().Unix()
	from := StatusValidating
	updated, err := m.store.UpdateBatch(b.ID, func(cur *Job) error {
		from = cur.Status
		cur.Status = StatusFailed
		cur.FailedAt = now
		cur.Errors = &ErrorList{
			Object:      ObjectList,
			Data:        valErrs,
			TotalErrors: totalErrors,
			Truncated:   totalErrors > len(valErrs),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The first item error is the most useful operator-facing summary; the full
	// list stays persisted on the batch.
	errorCode, errorMsg := "validation_failed", fmt.Sprintf("%d validation errors", totalErrors)
	if len(valErrs) > 0 {
		if valErrs[0].Code != "" {
			errorCode = valErrs[0].Code
		}
		if valErrs[0].Message != "" {
			errorMsg = valErrs[0].Message
		}
	}
	m.logBatchTransition(b.ID, from, StatusFailed, errorCode, errorMsg)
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
		completedJob, err := m.completeLazy(ctx, b, StatusValidating, parsed, ttl, true)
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
	from := StatusValidating
	updated, err := m.store.UpdateBatch(b.ID, func(cur *Job) error {
		if cur.Status != StatusValidating {
			return fmt.Errorf("%w: batch changed to %s during validation", ErrInvalidState, cur.Status)
		}
		from = cur.Status
		cur.RequestCounts = RequestCounts{Total: len(parsed.Requests)}
		cur.FDEstimate = est
		cur.Status = StatusInProgress
		cur.InProgressAt = now
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.logBatchTransition(b.ID, from, StatusInProgress, "", "")
	m.observeJobState(string(StatusInProgress))
	if runner == RunnerLocal {
		m.wakeWorker()
	}
	return updated, nil
}

// CancelBatch requests cancellation of a non-terminal batch.
func (m *Manager) CancelBatch(id string) (*Job, error) {
	now := m.now().Unix()
	from := StatusValidating
	updated, err := m.store.UpdateBatch(id, func(b *Job) error {
		if b.Status.IsTerminal() {
			return fmt.Errorf("%w: batch is already %s", ErrInvalidState, b.Status)
		}
		from = b.Status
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
	// A repeated cancel of an already-cancelling batch only refreshes the
	// timestamp, so it is not a transition.
	if from != updated.Status {
		m.logBatchTransition(id, from, updated.Status, "", "")
	}
	if updated.Status == StatusCancelled {
		if err := m.store.RemoveVectorWAL(id); err != nil {
			m.logger.Warn("remove vector wal failed", "batch_id", id, "error", err)
		}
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

	spool, err := newIngestSpool(m.store)
	if err != nil {
		m.observeChunk(RunnerExternal, metricResultError)
		return nil, err
	}
	defer spool.cleanup()

	candCanary, err := decodeIngestToSpool(r, parsed.UniqueTexts, spool)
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
	m.logParity(batchID, parityReport, parityErr)
	if parityErr != nil {
		m.observeParity("failed")
		m.observeChunk(RunnerExternal, metricResultError)
		return &IngestSummary{BatchID: batchID, Status: b.Status, Parity: parityReport}, parityErr
	}
	m.observeParity("passed")

	// Acquire the per-batch lock only for the status recheck, WAL replay, and
	// finalization so slow uploads or parity checks never stall the local worker.
	unlock, err := m.lockBatch(ctx, batchID)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// Re-verify batch is still in_progress before writing WAL or Valkey in case
	// CancelBatch, SweepExpired, or a concurrent ingest finished while spooling.
	cur, err := m.store.GetBatch(batchID)
	if err != nil {
		return nil, err
	}
	if cur.Status != StatusInProgress {
		return nil, fmt.Errorf("%w: batch status changed to %s during ingest", ErrInvalidState, cur.Status)
	}

	appended, err := m.replayIngestSpool(ctx, batchID, parsed.UniqueTexts, spool, m.store.AppendVectors)
	if err != nil {
		return nil, err
	}
	// Release the spooled disk before materialization so the WAL and output
	// files never coexist with a full request-sized temp file.
	spool.cleanup()
	m.observeChunk(RunnerExternal, metricResultSuccess)
	return m.finalizeIngestProgress(ctx, cur, parsed, parityReport, appended)
}

func (m *Manager) recordIngestedVectorCount(batchID string, count int) error {
	if count <= 0 {
		return nil
	}
	_, err := m.store.UpdateBatch(batchID, func(cur *Job) error {
		if cur.Status != StatusInProgress {
			return fmt.Errorf("%w: batch status is %s", ErrInvalidState, cur.Status)
		}
		if cur.FDEstimate != nil {
			cur.FDEstimate.IngestedVectors += count
		}
		return nil
	})
	return err
}

func (m *Manager) finalizeIngestProgress(
	ctx context.Context,
	b *Job,
	parsed *ParsedBatch,
	parityReport ParityReport,
	ingestedCount int,
) (*IngestSummary, error) {
	// Persist the WAL-appended delta immediately so a subsequent failure or
	// cancellation in loadKnownDigests/completeLazy never causes a retry to
	// permanently undercount already-persisted vectors.
	if err := m.recordIngestedVectorCount(b.ID, ingestedCount); err != nil {
		return nil, err
	}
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
		completedBatch, err := m.completeLazy(ctx, b, StatusInProgress, parsed, m.remainingTTL(b), true)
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

// Returning false parks the worker on its notify/ticker wait so rejected
// terminal-state persistence cannot spin the loop.
func (m *Manager) processNextLocalBatch() bool {
	next := m.findNextLocalBatch()
	if next == nil {
		return false
	}
	if next.Status == StatusCancelling {
		return m.finalizeCancelled(next.ID)
	}
	return m.runLocalBatch(next)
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

func (m *Manager) runLocalBatch(b *Job) bool {
	parsed, err := m.parseStoredInput(b.InputFileID)
	if err != nil {
		return m.failBatch(b.ID, "input_read_error", err.Error())
	}
	const maxEvictionRecoveryPasses = 3
	for pass := 0; pass < maxEvictionRecoveryPasses; pass++ {
		known, err := m.loadKnownDigests(m.ctx, b.ID, parsed)
		if err != nil {
			return m.failBatch(b.ID, "checkpoint_read_error", err.Error())
		}
		drained, drainBackoff := m.drainMissingChunksWithOutcome(b.ID, parsed, known)
		if drainBackoff {
			return false
		}
		if !drained {
			return true
		}
		done, retry, completeBackoff := m.tryCompleteLocalBatchWithOutcome(b, parsed)
		if completeBackoff {
			return false
		}
		if done || !retry {
			return true
		}
	}
	return m.failBatch(b.ID, "materialize_error", errMissingVector.Error())
}

func (m *Manager) tryCompleteLocalBatch(b *Job, parsed *ParsedBatch) (done, retry bool) {
	done, retry, _ = m.tryCompleteLocalBatchWithOutcome(b, parsed)
	return done, retry
}

func (m *Manager) tryCompleteLocalBatchWithOutcome(b *Job, parsed *ParsedBatch) (done, retry, backoff bool) {
	unlock, err := m.lockBatch(m.ctx, b.ID)
	if err != nil {
		return true, false, false
	}
	defer unlock()
	if !m.canContinueLocalBatch(b.ID) {
		return true, false, false
	}
	_, err = m.completeLazy(m.ctx, b, StatusInProgress, parsed, m.remainingTTL(b), true)
	if err == nil || errors.Is(err, ErrInvalidState) {
		return true, false, false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || m.ctx.Err() != nil {
		return true, false, false
	}
	if errors.Is(err, errMissingVector) {
		// Cache entries present at pass start expired or were evicted during CPU work;
		// re-run drainMissingChunks to embed only the missing digests into WAL + cache.
		return false, true, false
	}
	if !m.failBatch(b.ID, "materialize_error", err.Error()) {
		return true, false, true
	}
	return true, false, false
}

func (m *Manager) drainMissingChunks(batchID string, parsed *ParsedBatch, known map[string]struct{}) bool {
	drained, _ := m.drainMissingChunksWithOutcome(batchID, parsed, known)
	return drained
}

func (m *Manager) drainMissingChunksWithOutcome(batchID string, parsed *ParsedBatch, known map[string]struct{}) (drained, backoff bool) {
	missing := collectMissingDigests(parsed.UniqueOrder, known)
	if len(missing) == 0 {
		return true, false
	}
	if !m.readyForLocalDrain(batchID) {
		return false, false
	}
	chunkSize := m.effectiveChunkSize()
	texts := make([]string, len(missing))
	for i, dig := range missing {
		texts[i] = parsed.UniqueTexts[dig]
	}
	var embedCache embedkit.Cache
	if m.cache != nil {
		embedCache = m.cache
	}
	_, err := embedkit.Run(m.ctx, m.embedder, embedCache, texts, embedkit.Policy{
		Order:          embedkit.Insertion,
		ChunkSize:      chunkSize,
		ChunkFallback:  defaultWorkerChunkSize,
		DiscardVectors: true,
		Gate: func(context.Context) error {
			if !m.canContinueLocalBatch(batchID) || !m.waitUntilReadyAndIdle() {
				return errLocalDrainStopped
			}
			return nil
		},
		Validate: validateEmbeddedChunk,
		OnChunkEmbedded: func(chunk embedkit.Chunk) {
			if chunk.Elapsed > 0 && len(chunk.Texts) > 0 {
				m.updateCPUSecsPerText(chunk.Elapsed.Seconds() / float64(len(chunk.Texts)))
			}
		},
		Checkpoint: func(chunk embedkit.Chunk) error {
			return m.appendLocalCheckpoint(batchID, chunk, missing)
		},
		OnChunkResolved: func(chunk embedkit.Chunk) {
			for _, idx := range chunk.Indices {
				known[missing[idx]] = struct{}{}
			}
			m.observeChunk(RunnerLocal, metricResultSuccess)
			_, _ = m.store.UpdateBatch(batchID, func(cur *Job) error {
				if cur.Status != StatusInProgress {
					return nil
				}
				cur.RequestCounts.Completed = countCoveredRequests(parsed, known)
				return nil
			})
		},
	})
	if err == nil {
		return true, false
	}
	if errors.Is(err, errLocalDrainStopped) {
		return false, false
	}
	if m.ctx.Err() == nil {
		m.observeChunk(RunnerLocal, metricResultError)
		if !m.failBatch(batchID, "backend_error", err.Error()) {
			return false, true
		}
	}
	return false, false
}

func (m *Manager) readyForLocalDrain(batchID string) bool {
	return m.canContinueLocalBatch(batchID) && m.waitUntilReadyAndIdle()
}

// appendLocalCheckpoint persists one embedded local chunk under the per-batch
// lock so an external ingest's WAL rollback cannot truncate it, and refuses to
// write if the batch left the in-progress state while the lock was contended.
func (m *Manager) appendLocalCheckpoint(batchID string, chunk embedkit.Chunk, missing []string) error {
	recs := make([]VectorCheckpoint, len(chunk.Indices))
	for i, idx := range chunk.Indices {
		recs[i] = VectorCheckpoint{
			Digest:    missing[idx],
			Embedding: embed.EncodeEmbedding(chunk.Vectors[i], embed.EncodingFormatBase64),
		}
	}
	unlock, err := m.lockBatch(m.ctx, batchID)
	if err != nil {
		return errLocalDrainStopped
	}
	defer unlock()
	if !m.canContinueLocalBatch(batchID) {
		return errLocalDrainStopped
	}
	return m.store.AppendVectors(batchID, recs)
}

func validateEmbeddedChunk(chunk embedkit.Chunk) error {
	if len(chunk.Vectors) != len(chunk.Texts) {
		return fmt.Errorf("embedder returned %d vectors, want %d", len(chunk.Vectors), len(chunk.Texts))
	}
	for _, vec := range chunk.Vectors {
		if len(vec) != CanonicalDim {
			return fmt.Errorf("embedder returned dim %d, want %d", len(vec), CanonicalDim)
		}
	}
	return nil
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
	strict bool,
) (*Job, error) {
	walReader, err := m.store.OpenVectorWALReader(b.ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = walReader.Close() }()

	matCtx, cancelMat := m.materializationContext(ctx)
	defer cancelMat()

	now := m.now().Unix()
	outFile, errFile, completed, failed, err := MaterializeOutputBatched(
		matCtx,
		m.store,
		b.ID,
		parsed,
		m.resolveBatchVectorWindow(matCtx, parsed, walReader),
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
		return applyBatchCompletion(cur, b, expectedStatus, len(parsed.Requests), completed, failed, outFile, errFile, now)
	})
	if err != nil {
		m.cleanupOrphanFiles(outFile, errFile)
		if observedStatus == StatusCancelling {
			m.finalizeCancelled(b.ID)
		}
		return nil, err
	}
	m.logBatchTransition(b.ID, observedStatus, StatusCompleted, "", "")
	if err := m.store.RemoveVectorWAL(b.ID); err != nil {
		m.logger.Warn("remove vector wal failed", "batch_id", b.ID, "error", err)
	}
	m.observeJobState(string(StatusCompleted))
	return updated, nil
}

func (m *Manager) materializationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return m.ctx, func() {}
	}
	if ctx == m.ctx || m.ctx == nil {
		return ctx, func() {}
	}
	merged, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(m.ctx, func() {
		cancel(context.Cause(m.ctx))
	})
	return merged, func() {
		stop()
		cancel(nil)
	}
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
	total, completed, failed int,
	outFile, errFile *FileObject,
	now int64,
) error {
	if cur.Status != expectedStatus {
		return fmt.Errorf("%w: batch status is %s, expected %s", ErrInvalidState, cur.Status, expectedStatus)
	}
	cur.Status = StatusCompleted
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

func (m *Manager) finalizeCancelled(batchID string) bool {
	now := m.now().Unix()
	changed := false
	from := StatusInProgress
	_, err := m.store.UpdateBatch(batchID, func(b *Job) error {
		if b.Status.IsTerminal() {
			return nil
		}
		from = b.Status
		b.Status = StatusCancelled
		b.CancelledAt = now
		changed = true
		return nil
	})
	if err != nil {
		m.logger.Warn("finalize cancelled batch failed", "batch_id", batchID, "error", err)
		return false
	}
	if !changed {
		return true
	}
	m.logBatchTransition(batchID, from, StatusCancelled, "", "")
	if err := m.store.RemoveVectorWAL(batchID); err != nil {
		m.logger.Warn("remove vector wal failed", "batch_id", batchID, "error", err)
	}
	m.observeJobState(string(StatusCancelled))
	return true
}

func (m *Manager) failBatch(batchID, code, msg string) bool {
	now := m.now().Unix()
	changed := false
	from := StatusInProgress
	_, err := m.store.UpdateBatch(batchID, func(b *Job) error {
		if b.Status.IsTerminal() {
			return nil
		}
		from = b.Status
		b.Status = StatusFailed
		b.FailedAt = now
		b.Errors = &ErrorList{
			Object: ObjectList,
			Data:   []ItemError{{Code: code, Message: msg}},
		}
		changed = true
		return nil
	})
	if err != nil {
		m.logger.Warn("fail batch state update failed", "batch_id", batchID, "error", err)
		return false
	}
	if !changed {
		return true
	}
	// The batch is durably failed here, so this is its single terminal event.
	m.logBatchTransition(batchID, from, StatusFailed, code, msg)
	if err := m.store.RemoveVectorWAL(batchID); err != nil {
		m.logger.Warn("remove vector wal failed", "batch_id", batchID, "error", err)
	}
	m.observeJobState(string(StatusFailed))
	return true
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
	hitValid := func(vector []float32) bool { return len(vector) == embedkit.CanonicalDim }
	for start := 0; start < len(parsed.UniqueOrder); start += defaultCacheLookupSize {
		end := min(start+defaultCacheLookupSize, len(parsed.UniqueOrder))
		page := parsed.UniqueOrder[start:end]
		texts := make([]string, 0, len(page))
		for _, dig := range page {
			texts = append(texts, parsed.UniqueTexts[dig])
		}
		hits := embedkit.Lookup(ctx, m.cache, texts, embedkit.LookupPolicy{
			Dim:      embedkit.CanonicalDim,
			HitValid: hitValid,
		})
		for idx := range hits {
			out[page[idx]] = struct{}{}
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	model := m.cfg.ModelID
	if ref := m.cachedCanaryReference(model); ref != nil {
		return ref, nil
	}

	ch := m.canaryGroup.DoChan(model, func() (any, error) {
		return m.computeAndCacheCanaryReference(model)
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		ref, ok := res.Val.(map[string][]float32)
		if !ok {
			return nil, errors.New("unexpected canary reference cache type")
		}
		return ref, nil
	}
}

func (m *Manager) cachedCanaryReference(model string) map[string][]float32 {
	m.canaryMu.Lock()
	defer m.canaryMu.Unlock()
	if m.canaryCache != nil && m.canaryCache.model == model {
		return m.canaryCache.ref
	}
	return nil
}

func (m *Manager) computeAndCacheCanaryReference(model string) (map[string][]float32, error) {
	if ref := m.cachedCanaryReference(model); ref != nil {
		return ref, nil
	}
	ref, err := m.computeCanaryReference(m.ctx)
	if err != nil {
		return nil, err
	}
	m.canaryMu.Lock()
	m.canaryCache = &canaryReferenceCache{
		model: model,
		ref:   ref,
	}
	m.canaryMu.Unlock()
	return ref, nil
}

func (m *Manager) computeCanaryReference(ctx context.Context) (map[string][]float32, error) {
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

func (m *Manager) resolveTTL(opts *FDCreateOptions) (time.Duration, error) {
	if opts == nil || opts.OutputTTLSec == 0 {
		return m.cfg.Retention, nil
	}
	if opts.OutputTTLSec < 0 {
		return 0, fmt.Errorf("%w: fd_options.output_ttl_seconds must be non-negative", ErrInvalidBatchFile)
	}
	if opts.OutputTTLSec > maxOutputTTLSeconds {
		return 0, fmt.Errorf("%w: fd_options.output_ttl_seconds must be at most %d seconds (30 days)", ErrInvalidBatchFile, maxOutputTTLSeconds)
	}
	return time.Duration(opts.OutputTTLSec) * time.Second, nil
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

// logBatchTransition emits the canonical batch_transition event after the new
// status was durably persisted. error_code and error are only present for
// failures, which log at WARN; every other transition logs at INFO.
func (m *Manager) logBatchTransition(batchID string, from, to Status, errorCode, errMsg string) {
	attrs := []any{
		slog.String("event", eventBatchTransition),
		slog.String("batch_id", batchID),
		slog.String("from_status", string(from)),
		slog.String("to_status", string(to)),
	}
	if errorCode != "" {
		attrs = append(attrs, slog.String("error_code", errorCode))
	}
	if errMsg != "" {
		attrs = append(attrs, slog.String("error", errMsg))
	}
	if to == StatusFailed {
		m.logger.Warn("batch transition", attrs...)
		return
	}
	m.logger.Info("batch transition", attrs...)
}

// logParity emits the canonical batch_parity event for one VerifyParity
// result: WARN with a reason on failure, INFO on pass.
func (m *Manager) logParity(batchID string, report ParityReport, err error) {
	attrs := []any{
		slog.String("event", eventBatchParity),
		slog.String("batch_id", batchID),
		slog.Int64("checked", int64(report.Checked)),
		slog.Float64("min_cosine", report.MinCosine),
		slog.Float64("max_l2_diff", report.MaxL2Diff),
	}
	if err == nil {
		m.logger.Info("batch parity gate", append(attrs, slog.String("result", "passed"))...)
		return
	}
	reason := report.FailureReason
	if reason == "" {
		reason = err.Error()
	}
	m.logger.Warn("batch parity gate", append(attrs, slog.String("result", "failed"), slog.String("reason", reason))...)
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

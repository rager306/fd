package batch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"fd-api/embed"
)

// capturedLogEvent is one decoded slog.TextHandler record keyed by attribute name.
type capturedLogEvent map[string]string

// captureManagerLogs routes mgr's structured logs into a buffer so tests can
// assert on canonical lifecycle events.
func captureManagerLogs(m *Manager) *bytes.Buffer {
	var buf bytes.Buffer
	m.logger = slog.New(slog.NewTextHandler(&buf, nil)).With("component", "batch_manager")
	return &buf
}

func parseCapturedEvents(t *testing.T, buf *bytes.Buffer) []capturedLogEvent {
	t.Helper()
	var events []capturedLogEvent
	for line := range strings.SplitSeq(buf.String(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		events = append(events, decodeLogEvent(t, line))
	}
	return events
}

func decodeLogEvent(t *testing.T, line string) capturedLogEvent {
	t.Helper()
	ev := capturedLogEvent{}
	for _, field := range splitLogFields(line) {
		parseLogField(field, ev)
	}
	if ev["msg"] == "" || ev["level"] == "" {
		t.Fatalf("malformed log line %q parsed as %v", line, ev)
	}
	return ev
}

func parseLogField(field string, ev capturedLogEvent) {
	key, value, _ := strings.Cut(field, "=")
	if unquoted, err := strconv.Unquote(value); err == nil {
		value = unquoted
	}
	ev[key] = value
}

func updateQuote(c byte, quoted bool) bool {
	if c == '"' {
		return !quoted
	}
	return quoted
}

func isFieldSeparator(c byte, quoted bool) bool {
	return c == ' ' && !quoted
}

// splitLogFields splits a TextHandler line on spaces that are outside quotes.
func splitLogFields(line string) []string {
	fields := make([]string, 0, 8)
	start, quoted := 0, false
	for i := range len(line) {
		quoted = updateQuote(line[i], quoted)
		if isFieldSeparator(line[i], quoted) {
			fields = appendNonEmptyField(fields, line[start:i])
			start = i + 1
		}
	}
	return appendNonEmptyField(fields, line[start:])
}

func appendNonEmptyField(fields []string, field string) []string {
	if field != "" {
		return append(fields, field)
	}
	return fields
}

func eventsNamed(events []capturedLogEvent, name string) []capturedLogEvent {
	out := make([]capturedLogEvent, 0, len(events))
	for _, ev := range events {
		if ev["event"] == name {
			out = append(out, ev)
		}
	}
	return out
}

func assertEventField(t *testing.T, ev capturedLogEvent, key, want string) {
	t.Helper()
	if got := ev[key]; got != want {
		t.Fatalf("event %v field %q = %q, want %q", ev, key, got, want)
	}
}

func eventFloat(t *testing.T, ev capturedLogEvent, key string) float64 {
	t.Helper()
	f, err := strconv.ParseFloat(ev[key], 64)
	if err != nil {
		t.Fatalf("event %v field %q = %q, want a float", ev, key, ev[key])
	}
	return f
}

type wantTransition struct {
	batchID, from, to, level, errorCode string
}

func assertTransitions(t *testing.T, buf *bytes.Buffer, want []wantTransition) {
	t.Helper()
	transitions := eventsNamed(parseCapturedEvents(t, buf), eventBatchTransition)
	if len(transitions) != len(want) {
		t.Fatalf("transition events = %v, want %d transitions %v", transitions, len(want), want)
	}
	for i, w := range want {
		assertTransition(t, transitions[i], w)
	}
}

func assertTransition(t *testing.T, ev capturedLogEvent, w wantTransition) {
	t.Helper()
	assertEventField(t, ev, "msg", "batch transition")
	assertEventField(t, ev, "batch_id", w.batchID)
	assertEventField(t, ev, "from_status", w.from)
	assertEventField(t, ev, "to_status", w.to)
	assertEventField(t, ev, "level", w.level)
	if w.errorCode == "" {
		if _, ok := ev["error_code"]; ok {
			t.Fatalf("transition %v carries error_code, want none", ev)
		}
		return
	}
	assertEventField(t, ev, "error_code", w.errorCode)
	if ev["error"] == "" {
		t.Fatalf("failed transition %v lacks error", ev)
	}
}

func newFailingBackgroundManager(t *testing.T) (*Manager, *Store, *bytes.Buffer) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	emb.failFirstN = 10 // every embed call fails
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, nil, nil, func() int { return 4 }, nil, MetricsHooks{})
	return mgr, store, captureManagerLogs(mgr)
}

func assertFailedBackgroundBatch(t *testing.T, store *Store, batchID string) {
	t.Helper()
	got, err := store.GetBatch(batchID)
	if err != nil || got.Status != StatusFailed {
		t.Fatalf("background batch = %+v (err=%v), want failed", got, err)
	}
}

func assertLateTerminalAttemptsRejected(t *testing.T, mgr *Manager, batchID string) {
	t.Helper()
	if !mgr.failBatch(batchID, "late_failure", "duplicate attempt") || !mgr.finalizeCancelled(batchID) {
		t.Fatal("late terminal attempts should be accepted no-ops")
	}
}

func assertTerminalFailureCause(t *testing.T, buf *bytes.Buffer) {
	t.Helper()
	terminal := eventsNamed(parseCapturedEvents(t, buf), eventBatchTransition)[1]
	if !strings.Contains(terminal["error"], "transient tei 503") {
		t.Fatalf("terminal failure error = %q, want the embedder failure", terminal["error"])
	}
}

func TestManagerFailedBackgroundBatchEmitsSingleTerminalTransitionEvent(t *testing.T) {
	mgr, store, logBuf := newFailingBackgroundManager(t)
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "bg-fail.jsonl",
		`{"custom_id":"f1","method":"POST","url":"/v1/embeddings","body":{"input":"always-fail"}}`+"\n", nil)
	mgr.processNextLocalBatch()

	assertFailedBackgroundBatch(t, store, b.ID)
	// Late attempts against the terminal batch must not emit another transition.
	assertLateTerminalAttemptsRejected(t, mgr, b.ID)
	assertTransitions(t, logBuf, []wantTransition{
		{b.ID, string(StatusValidating), string(StatusInProgress), "INFO", ""},
		{b.ID, string(StatusInProgress), string(StatusFailed), "WARN", "backend_error"},
	})
	assertTerminalFailureCause(t, logBuf)
}

func uploadValidationFailureBatch(t *testing.T, mgr *Manager) *Job {
	t.Helper()
	// Validation failure: WARN validating->failed carrying the first item error.
	bad := `{"custom_id":"dup","method":"POST","url":"/v1/embeddings","body":{"input":"ok"}}` + "\n" +
		`{"custom_id":"dup","method":"POST","url":"/v1/embeddings","body":{"input":"second"}}` + "\n" +
		`{"custom_id":"bad-dim","method":"POST","url":"/v1/embeddings","body":{"input":"x","dimensions":256}}` + "\n"
	failedBatch := mustUploadAndCreate(t, mgr, "bad.jsonl", bad, nil)
	if failedBatch.Status != StatusFailed {
		t.Fatalf("validation batch status = %s, want failed", failedBatch.Status)
	}
	return failedBatch
}

func uploadLocalCancelBatch(t *testing.T, mgr *Manager) *Job {
	t.Helper()
	// Local-runner batch: in_progress -> cancelling (a repeated cancel is not a
	// transition) -> cancelled once the worker finalizes it.
	b := mustUploadAndCreate(t, mgr, "cancel.jsonl",
		`{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":"cancel-me"}}`+"\n", nil)
	if b.FDEstimate == nil || b.FDEstimate.ActiveRunner != RunnerLocal {
		t.Fatalf("cancel fixture runner = %+v, want local", b.FDEstimate)
	}
	return b
}

func cancelExpectCancelling(t *testing.T, mgr *Manager, batchID string) {
	t.Helper()
	cancelled, err := mgr.CancelBatch(batchID)
	if err != nil || cancelled.Status != StatusCancelling {
		t.Fatalf("CancelBatch = %+v (err=%v), want cancelling", cancelled, err)
	}
}

func assertLocalCancelTransitions(t *testing.T, mgr *Manager, batchID string) {
	t.Helper()
	for range 2 {
		cancelExpectCancelling(t, mgr, batchID)
	}
	if !mgr.finalizeCancelled(batchID) {
		t.Fatal("finalizeCancelled rejected the cancelling batch")
	}
	if _, err := mgr.CancelBatch(batchID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("CancelBatch on terminal batch err = %v, want ErrInvalidState", err)
	}
}

func assertExternalCancelTransitions(t *testing.T) {
	t.Helper()
	// Without the local worker an external batch is cancelled directly.
	extDir := t.TempDir()
	extMgr := NewManager(Config{StorageDir: extDir, ModelID: "m"}, mustNewTestStore(t, extDir, time.Now()), newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	extLog := captureManagerLogs(extMgr)
	defer func() { _ = extMgr.Close() }()
	ext := mustUploadAndCreate(t, extMgr, "ext-cancel.jsonl",
		`{"custom_id":"e1","method":"POST","url":"/v1/embeddings","body":{"input":"ext-cancel-me"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	if cancelled, err := extMgr.CancelBatch(ext.ID); err != nil || cancelled.Status != StatusCancelled {
		t.Fatalf("external CancelBatch = %+v (err=%v), want cancelled", cancelled, err)
	}
	assertTransitions(t, extLog, []wantTransition{
		{ext.ID, string(StatusValidating), string(StatusInProgress), "INFO", ""},
		{ext.ID, string(StatusInProgress), string(StatusCancelled), "INFO", ""},
	})
}

func TestManagerCancelAndValidationTransitionsLogged(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	defer func() { _ = mgr.Close() }()

	failedBatch := uploadValidationFailureBatch(t, mgr)
	b := uploadLocalCancelBatch(t, mgr)
	assertLocalCancelTransitions(t, mgr, b.ID)
	assertTransitions(t, logBuf, []wantTransition{
		{failedBatch.ID, string(StatusValidating), string(StatusFailed), "WARN", "duplicate_custom_id"},
		{b.ID, string(StatusValidating), string(StatusInProgress), "INFO", ""},
		{b.ID, string(StatusInProgress), string(StatusCancelling), "INFO", ""},
		{b.ID, string(StatusCancelling), string(StatusCancelled), "INFO", ""},
	})
	assertExternalCancelTransitions(t)
}

type parityCycleFixture struct {
	mgr      *Manager
	emb      *deterministicEmbedder
	batchID  string
	canaries []MissLine
	misses   []MissLine
}

func assertIngestParityCycles(t *testing.T, fx parityCycleFixture) {
	t.Helper()
	if _, err := fx.mgr.IngestVectors(context.Background(), fx.batchID, buildIngestPayload(fx.emb, fx.canaries, fx.misses, true)); !errors.Is(err, ErrParityMismatch) {
		t.Fatalf("drifted ingest err = %v, want ErrParityMismatch", err)
	}
	if _, err := fx.mgr.IngestVectors(context.Background(), fx.batchID, buildIngestPayload(fx.emb, fx.canaries, fx.misses, false)); err != nil {
		t.Fatalf("valid ingest: %v", err)
	}
}

type parityEventWant struct {
	batchID string
	checked int
	failed  bool
}

func assertParityEvents(t *testing.T, buf *bytes.Buffer, batchID string, checked int) {
	t.Helper()
	parity := eventsNamed(parseCapturedEvents(t, buf), eventBatchParity)
	if len(parity) != 2 {
		t.Fatalf("parity events = %v, want failed then passed", parity)
	}
	assertParityEvent(t, parity[0], parityEventWant{batchID: batchID, checked: checked, failed: true})
	assertParityEvent(t, parity[1], parityEventWant{batchID: batchID, checked: checked})
}

func assertParityEvent(t *testing.T, ev capturedLogEvent, w parityEventWant) {
	t.Helper()
	level, result := "INFO", "passed"
	if w.failed {
		level, result = "WARN", "failed"
	}
	assertEventField(t, ev, "level", level)
	assertEventField(t, ev, "batch_id", w.batchID)
	assertEventField(t, ev, "result", result)
	assertEventField(t, ev, "checked", strconv.Itoa(w.checked))
	if w.failed {
		assertFailedParityMetrics(t, ev)
		return
	}
	assertPassedParityMetrics(t, ev)
}

func assertFailedParityMetrics(t *testing.T, ev capturedLogEvent) {
	t.Helper()
	if eventFloat(t, ev, "min_cosine") >= 0 || eventFloat(t, ev, "max_l2_diff") <= 0 {
		t.Fatalf("failed parity metrics = %v, want negative cosine and positive l2 diff", ev)
	}
	if !strings.Contains(ev["reason"], "min_cosine=") {
		t.Fatalf("failed parity reason = %q, want the threshold diagnosis", ev["reason"])
	}
}

func assertPassedParityMetrics(t *testing.T, ev capturedLogEvent) {
	t.Helper()
	if eventFloat(t, ev, "min_cosine") < 0.9999 || eventFloat(t, ev, "max_l2_diff") != 0 {
		t.Fatalf("passed parity metrics = %v, want identical canaries", ev)
	}
	if _, ok := ev["reason"]; ok {
		t.Fatalf("passed parity event carries reason: %v", ev)
	}
}

func TestManagerIngestVectorsEmitsCanonicalParityEvents(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "parity-log.jsonl",
		`{"custom_id":"p1","method":"POST","url":"/v1/embeddings","body":{"input":"parity-log-one"}}`+"\n"+
			`{"custom_id":"p2","method":"POST","url":"/v1/embeddings","body":{"input":"parity-log-two"}}`+"\n",
		&FDCreateOptions{ExecutionMode: ExecutionExternal})
	canaries, misses := readExportedMisses(t, mgr, b.ID)
	assertIngestParityCycles(t, parityCycleFixture{mgr: mgr, emb: emb, batchID: b.ID, canaries: canaries, misses: misses})
	assertParityEvents(t, logBuf, b.ID, len(canaries))

	// The completing ingest emits exactly one INFO terminal transition.
	assertTransitions(t, logBuf, []wantTransition{
		{b.ID, string(StatusValidating), string(StatusInProgress), "INFO", ""},
		{b.ID, string(StatusInProgress), string(StatusCompleted), "INFO", ""},
	})
}

func seedRollbackSpool(t *testing.T, store *Store, emb *deterministicEmbedder) (spool *ingestSpool, texts map[string]string) {
	t.Helper()
	var err error
	spool, err = newIngestSpool(store)
	if err != nil {
		t.Fatalf("newIngestSpool: %v", err)
	}
	texts = make(map[string]string)
	total := ingestWindowSize + 3
	for i := range total {
		digest := fmt.Sprintf("%064x", i+1)
		text := fmt.Sprintf("rollback-item-%d", i)
		texts[digest] = text
		rec := VectorCheckpoint{Digest: digest, Embedding: embed.EncodeEmbedding(emb.vectorFor(text), embed.EncodingFormatBase64)}
		if err := spool.append(rec); err != nil {
			t.Fatalf("spool append: %v", err)
		}
	}
	return spool, texts
}

func failAppendOnCall(store *Store, failAt int, boom error) func(string, []VectorCheckpoint) error {
	calls := 0
	return func(id string, recs []VectorCheckpoint) error {
		calls++
		if calls == failAt {
			return boom
		}
		return store.AppendVectors(id, recs)
	}
}

func assertWALSize(t *testing.T, store *Store, batchID string, want int64) {
	t.Helper()
	if size, err := store.VectorWALSize(batchID); err != nil || size != want {
		t.Fatalf("VectorWALSize = %d (err=%v), want %d", size, err, want)
	}
}

type rollbackEventWant struct {
	batchID, baseline string
	cause             error
	failedTruncation  bool
}

func assertRollbackEvent(t *testing.T, buf *bytes.Buffer, w rollbackEventWant) {
	t.Helper()
	rollbacks := eventsNamed(parseCapturedEvents(t, buf), eventBatchWALRollback)
	if len(rollbacks) != 1 {
		t.Fatalf("rollback events = %v, want exactly one", rollbacks)
	}
	ev := rollbacks[0]
	assertEventField(t, ev, "level", "WARN")
	assertEventField(t, ev, "batch_id", w.batchID)
	assertEventField(t, ev, "baseline_bytes", w.baseline)
	if !strings.Contains(ev["cause"], w.cause.Error()) {
		t.Fatalf("rollback cause = %q, want %q", ev["cause"], w.cause.Error())
	}
	if w.failedTruncation {
		if ev["rollback_error"] == "" {
			t.Fatalf("failed rollback event = %v, want rollback_error", ev)
		}
		return
	}
	if _, ok := ev["rollback_error"]; ok {
		t.Fatalf("successful rollback carries rollback_error: %v", ev)
	}
}

func TestManagerRollbackIngestWALEmitsCanonicalRollbackEvent(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	defer func() { _ = mgr.Close() }()

	spool, texts := seedRollbackSpool(t, store, emb)
	defer spool.cleanup()
	batchID := "batch_0011223344556677"
	boom := errors.New("injected append failure")
	appended, err := mgr.replayIngestSpool(context.Background(), batchID, texts, spool, failAppendOnCall(store, 2, boom))
	if !errors.Is(err, boom) || appended != 0 {
		t.Fatalf("replay appended=%d err=%v, want 0 and injected failure", appended, err)
	}
	assertWALSize(t, store, batchID, 0)
	spool.cleanup()
	assertRollbackEvent(t, logBuf, rollbackEventWant{batchID: batchID, baseline: "0", cause: boom})
}

func seedFailedRollbackBatch(t *testing.T, store *Store, emb *deterministicEmbedder) (batchID string, walSize int64) {
	t.Helper()
	batchID = "batch_0011223344556688"
	if err := store.SaveBatch(newTestBatchJob(batchID, time.Now())); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}
	enc := embed.EncodeEmbedding(emb.vectorFor("rollback-fail"), embed.EncodingFormatBase64)
	if err := store.AppendVectors(batchID, []VectorCheckpoint{{Digest: "d1", Embedding: enc}}); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	var err error
	walSize, err = store.VectorWALSize(batchID)
	if err != nil || walSize <= 0 {
		t.Fatalf("VectorWALSize = %d (err=%v), want > 0", walSize, err)
	}
	return batchID, walSize
}

func TestManagerFailedWALRollbackLogsRollbackError(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	defer func() { _ = mgr.Close() }()

	batchID, walSize := seedFailedRollbackBatch(t, store, emb)
	// A negative baseline makes TruncateVectorWAL fail, as an I/O error would.
	boom := errors.New("injected append failure")
	if err := mgr.rollbackIngestWAL(batchID, -1, boom); !errors.Is(err, boom) || !strings.Contains(err.Error(), "wal rollback failed") {
		t.Fatalf("rollback with failing truncation err = %v, want cause joined with rollback failure", err)
	}
	assertRollbackEvent(t, logBuf, rollbackEventWant{batchID: batchID, baseline: "-1", cause: boom, failedTruncation: true})
	assertWALSize(t, store, batchID, walSize)
	if used, want := store.UsedStorageBytes(), batchMetadataFileSize(t, store, batchID)+walSize; used != want {
		t.Fatalf("UsedStorageBytes after failed rollback = %d, want %d", used, want)
	}
}

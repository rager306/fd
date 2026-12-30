package batch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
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
		ev := capturedLogEvent{}
		for _, field := range splitLogFields(line) {
			key, value, _ := strings.Cut(field, "=")
			if unquoted, err := strconv.Unquote(value); err == nil {
				value = unquoted
			}
			ev[key] = value
		}
		if ev["msg"] == "" || ev["level"] == "" {
			t.Fatalf("malformed log line %q parsed as %v", line, ev)
		}
		events = append(events, ev)
	}
	return events
}

// splitLogFields splits a TextHandler line on spaces that are outside quotes.
func splitLogFields(line string) []string {
	var fields []string
	var current strings.Builder
	quoted := false
	for i := range len(line) {
		switch c := line[i]; {
		case c == '"':
			quoted = !quoted
			current.WriteByte(c)
		case c == ' ' && !quoted:
			if current.Len() > 0 {
				fields = append(fields, current.String())
				current.Reset()
			}
		default:
			current.WriteByte(c)
		}
	}
	if current.Len() > 0 {
		fields = append(fields, current.String())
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
		ev := transitions[i]
		assertEventField(t, ev, "msg", "batch transition")
		assertEventField(t, ev, "batch_id", w.batchID)
		assertEventField(t, ev, "from_status", w.from)
		assertEventField(t, ev, "to_status", w.to)
		assertEventField(t, ev, "level", w.level)
		if w.errorCode == "" {
			if _, ok := ev["error_code"]; ok {
				t.Fatalf("transition %v carries error_code, want none", ev)
			}
			continue
		}
		assertEventField(t, ev, "error_code", w.errorCode)
		if ev["error"] == "" {
			t.Fatalf("failed transition %v lacks error", ev)
		}
	}
}

func TestManagerFailedBackgroundBatchEmitsSingleTerminalTransitionEvent(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	emb.failFirstN = 10 // every embed call fails
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, emb, nil, nil, func() int { return 4 }, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	defer func() { _ = mgr.Close() }()

	b := mustUploadAndCreate(t, mgr, "bg-fail.jsonl",
		`{"custom_id":"f1","method":"POST","url":"/v1/embeddings","body":{"input":"always-fail"}}`+"\n", nil)
	mgr.processNextLocalBatch()

	got, err := store.GetBatch(b.ID)
	if err != nil || got.Status != StatusFailed {
		t.Fatalf("background batch = %+v (err=%v), want failed", got, err)
	}
	// Late attempts against the terminal batch must not emit another transition.
	if !mgr.failBatch(b.ID, "late_failure", "duplicate attempt") || !mgr.finalizeCancelled(b.ID) {
		t.Fatal("late terminal attempts should be accepted no-ops")
	}

	assertTransitions(t, logBuf, []wantTransition{
		{b.ID, string(StatusValidating), string(StatusInProgress), "INFO", ""},
		{b.ID, string(StatusInProgress), string(StatusFailed), "WARN", "backend_error"},
	})
	terminal := eventsNamed(parseCapturedEvents(t, logBuf), eventBatchTransition)[1]
	if !strings.Contains(terminal["error"], "transient tei 503") {
		t.Fatalf("terminal failure error = %q, want the embedder failure", terminal["error"])
	}
}

func TestManagerCancelAndValidationTransitionsLogged(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m", LocalWorkerEnabled: true}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	defer func() { _ = mgr.Close() }()

	// Validation failure: WARN validating->failed carrying the first item error.
	bad := `{"custom_id":"dup","method":"POST","url":"/v1/embeddings","body":{"input":"ok"}}` + "\n" +
		`{"custom_id":"dup","method":"POST","url":"/v1/embeddings","body":{"input":"second"}}` + "\n" +
		`{"custom_id":"bad-dim","method":"POST","url":"/v1/embeddings","body":{"input":"x","dimensions":256}}` + "\n"
	failedBatch := mustUploadAndCreate(t, mgr, "bad.jsonl", bad, nil)
	if failedBatch.Status != StatusFailed {
		t.Fatalf("validation batch status = %s, want failed", failedBatch.Status)
	}

	// Local-runner batch: in_progress -> cancelling (a repeated cancel is not a
	// transition) -> cancelled once the worker finalizes it.
	b := mustUploadAndCreate(t, mgr, "cancel.jsonl",
		`{"custom_id":"c1","method":"POST","url":"/v1/embeddings","body":{"input":"cancel-me"}}`+"\n", nil)
	if b.FDEstimate == nil || b.FDEstimate.ActiveRunner != RunnerLocal {
		t.Fatalf("cancel fixture runner = %+v, want local", b.FDEstimate)
	}
	for range 2 {
		cancelled, err := mgr.CancelBatch(b.ID)
		if err != nil || cancelled.Status != StatusCancelling {
			t.Fatalf("CancelBatch = %+v (err=%v), want cancelling", cancelled, err)
		}
	}
	if !mgr.finalizeCancelled(b.ID) {
		t.Fatal("finalizeCancelled rejected the cancelling batch")
	}
	if _, err := mgr.CancelBatch(b.ID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("CancelBatch on terminal batch err = %v, want ErrInvalidState", err)
	}
	assertTransitions(t, logBuf, []wantTransition{
		{failedBatch.ID, string(StatusValidating), string(StatusFailed), "WARN", "duplicate_custom_id"},
		{b.ID, string(StatusValidating), string(StatusInProgress), "INFO", ""},
		{b.ID, string(StatusInProgress), string(StatusCancelling), "INFO", ""},
		{b.ID, string(StatusCancelling), string(StatusCancelled), "INFO", ""},
	})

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

	if _, err := mgr.IngestVectors(context.Background(), b.ID, buildIngestPayload(emb, canaries, misses, true)); !errors.Is(err, ErrParityMismatch) {
		t.Fatalf("drifted ingest err = %v, want ErrParityMismatch", err)
	}
	if _, err := mgr.IngestVectors(context.Background(), b.ID, buildIngestPayload(emb, canaries, misses, false)); err != nil {
		t.Fatalf("valid ingest: %v", err)
	}

	parity := eventsNamed(parseCapturedEvents(t, logBuf), eventBatchParity)
	if len(parity) != 2 {
		t.Fatalf("parity events = %v, want failed then passed", parity)
	}
	failedEvent, passedEvent := parity[0], parity[1]
	assertEventField(t, failedEvent, "level", "WARN")
	assertEventField(t, failedEvent, "batch_id", b.ID)
	assertEventField(t, failedEvent, "result", "failed")
	assertEventField(t, failedEvent, "checked", strconv.Itoa(len(canaries)))
	if eventFloat(t, failedEvent, "min_cosine") >= 0 || eventFloat(t, failedEvent, "max_l2_diff") <= 0 {
		t.Fatalf("failed parity metrics = %v, want negative cosine and positive l2 diff", failedEvent)
	}
	if !strings.Contains(failedEvent["reason"], "min_cosine=") {
		t.Fatalf("failed parity reason = %q, want the threshold diagnosis", failedEvent["reason"])
	}
	assertEventField(t, passedEvent, "level", "INFO")
	assertEventField(t, passedEvent, "batch_id", b.ID)
	assertEventField(t, passedEvent, "result", "passed")
	assertEventField(t, passedEvent, "checked", strconv.Itoa(len(canaries)))
	if eventFloat(t, passedEvent, "min_cosine") < 0.9999 || eventFloat(t, passedEvent, "max_l2_diff") != 0 {
		t.Fatalf("passed parity metrics = %v, want identical canaries", passedEvent)
	}
	if _, ok := passedEvent["reason"]; ok {
		t.Fatalf("passed parity event carries reason: %v", passedEvent)
	}

	// The completing ingest emits exactly one INFO terminal transition.
	assertTransitions(t, logBuf, []wantTransition{
		{b.ID, string(StatusValidating), string(StatusInProgress), "INFO", ""},
		{b.ID, string(StatusInProgress), string(StatusCompleted), "INFO", ""},
	})
}

func TestManagerRollbackIngestWALEmitsCanonicalRollbackEvent(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	defer func() { _ = mgr.Close() }()

	spool, err := newIngestSpool(store)
	if err != nil {
		t.Fatalf("newIngestSpool: %v", err)
	}
	defer spool.cleanup()
	texts := make(map[string]string)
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
	batchID := "batch_0011223344556677"
	boom := errors.New("injected append failure")
	calls := 0
	appendFn := func(id string, recs []VectorCheckpoint) error {
		calls++
		if calls == 2 {
			return boom
		}
		return store.AppendVectors(id, recs)
	}
	appended, err := mgr.replayIngestSpool(context.Background(), batchID, texts, spool, appendFn)
	if !errors.Is(err, boom) || appended != 0 {
		t.Fatalf("replay appended=%d err=%v, want 0 and injected failure", appended, err)
	}
	if size, err := store.VectorWALSize(batchID); err != nil || size != 0 {
		t.Fatalf("WAL size after rollback = %d (err=%v), want 0", size, err)
	}
	spool.cleanup()

	rollbacks := eventsNamed(parseCapturedEvents(t, logBuf), eventBatchWALRollback)
	if len(rollbacks) != 1 {
		t.Fatalf("rollback events = %v, want exactly one", rollbacks)
	}
	assertEventField(t, rollbacks[0], "level", "WARN")
	assertEventField(t, rollbacks[0], "batch_id", batchID)
	assertEventField(t, rollbacks[0], "baseline_bytes", "0")
	if !strings.Contains(rollbacks[0]["cause"], boom.Error()) {
		t.Fatalf("rollback cause = %q, want %q", rollbacks[0]["cause"], boom.Error())
	}
	if _, ok := rollbacks[0]["rollback_error"]; ok {
		t.Fatalf("successful rollback carries rollback_error: %v", rollbacks[0])
	}
}

func TestManagerFailedWALRollbackLogsRollbackError(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	emb := newDeterministicEmbedder()
	mgr := NewManager(Config{StorageDir: dir}, store, emb, nil, nil, nil, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	defer func() { _ = mgr.Close() }()

	batchID := "batch_0011223344556688"
	if err := store.SaveBatch(newTestBatchJob(batchID, time.Now())); err != nil {
		t.Fatalf("SaveBatch: %v", err)
	}
	enc := embed.EncodeEmbedding(emb.vectorFor("rollback-fail"), embed.EncodingFormatBase64)
	if err := store.AppendVectors(batchID, []VectorCheckpoint{{Digest: "d1", Embedding: enc}}); err != nil {
		t.Fatalf("AppendVectors: %v", err)
	}
	walSize, err := store.VectorWALSize(batchID)
	if err != nil || walSize <= 0 {
		t.Fatalf("VectorWALSize = %d (err=%v), want > 0", walSize, err)
	}

	// A negative baseline makes TruncateVectorWAL fail, as an I/O error would.
	boom := errors.New("injected append failure")
	if err := mgr.rollbackIngestWAL(batchID, -1, boom); !errors.Is(err, boom) || !strings.Contains(err.Error(), "wal rollback failed") {
		t.Fatalf("rollback with failing truncation err = %v, want cause joined with rollback failure", err)
	}
	rollbacks := eventsNamed(parseCapturedEvents(t, logBuf), eventBatchWALRollback)
	if len(rollbacks) != 1 {
		t.Fatalf("rollback events after failed truncation = %v, want exactly one", rollbacks)
	}
	assertEventField(t, rollbacks[0], "level", "WARN")
	assertEventField(t, rollbacks[0], "batch_id", batchID)
	assertEventField(t, rollbacks[0], "baseline_bytes", "-1")
	if !strings.Contains(rollbacks[0]["cause"], boom.Error()) || rollbacks[0]["rollback_error"] == "" {
		t.Fatalf("failed rollback event = %v, want cause and rollback_error", rollbacks[0])
	}
	if size, err := store.VectorWALSize(batchID); err != nil || size != walSize {
		t.Fatalf("WAL size after failed rollback = %d (err=%v), want unchanged %d", size, err, walSize)
	}
	if used, want := store.UsedStorageBytes(), batchMetadataFileSize(t, store, batchID)+walSize; used != want {
		t.Fatalf("UsedStorageBytes after failed rollback = %d, want %d", used, want)
	}
}

func TestManagerCloseBoundedByShutdownTimeout(t *testing.T) {
	store := mustNewTestStore(t, t.TempDir(), time.Now())
	mgr := NewManager(Config{StorageDir: t.TempDir(), ModelID: "m"}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	mgr.shutdownTimeout = 50 * time.Millisecond
	logBuf := captureManagerLogs(mgr)

	// A registered loop stuck in a call that ignores context cancellation.
	release := make(chan struct{})
	exited := make(chan struct{})
	mgr.wg.Add(1)
	go func() {
		defer close(exited)
		defer mgr.wg.Done()
		<-release
	}()

	start := time.Now()
	err := mgr.Close()
	if !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("Close with blocked loop err = %v, want ErrShutdownTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close with blocked loop took %s, want bounded by shutdownTimeout", elapsed)
	}
	if again := mgr.Close(); !errors.Is(again, err) {
		t.Fatalf("second Close = %v, want the same timeout error %v", again, err)
	}

	timeouts := eventsNamed(parseCapturedEvents(t, logBuf), eventManagerShutdownTimeout)
	if len(timeouts) != 1 {
		t.Fatalf("shutdown timeout events = %v, want exactly one", timeouts)
	}
	assertEventField(t, timeouts[0], "level", "WARN")
	if !strings.Contains(timeouts[0]["error"], ErrShutdownTimeout.Error()) {
		t.Fatalf("shutdown timeout event error = %q, want %q", timeouts[0]["error"], ErrShutdownTimeout.Error())
	}

	close(release)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked loop never exited after release")
	}
	if again := mgr.Close(); !errors.Is(again, err) {
		t.Fatalf("Close after loop exit = %v, want the computed timeout error %v", again, err)
	}
}

func TestManagerCloseWaitsForLoopsAndReturnsNil(t *testing.T) {
	dir := t.TempDir()
	store := mustNewTestStore(t, dir, time.Now())
	mgr := NewManager(Config{StorageDir: dir, ModelID: "m"}, store, newDeterministicEmbedder(), nil, nil, nil, nil, MetricsHooks{})
	logBuf := captureManagerLogs(mgr)
	mgr.Start() // launches the GC loop alongside the slow loop registered below

	var finished atomic.Bool
	mgr.wg.Add(1)
	go func() {
		defer mgr.wg.Done()
		time.Sleep(30 * time.Millisecond)
		finished.Store(true)
	}()

	start := time.Now()
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close with draining loops: %v, want nil", err)
	}
	if !finished.Load() {
		t.Fatal("Close returned before the registered loop finished")
	}
	if elapsed := time.Since(start); elapsed < 25*time.Millisecond {
		t.Fatalf("Close returned after %s, before the loop finished", elapsed)
	}
	if again := mgr.Close(); again != nil {
		t.Fatalf("second Close = %v, want nil", again)
	}
	if timeouts := eventsNamed(parseCapturedEvents(t, logBuf), eventManagerShutdownTimeout); len(timeouts) != 0 {
		t.Fatalf("clean shutdown logged timeout events: %v", timeouts)
	}
}

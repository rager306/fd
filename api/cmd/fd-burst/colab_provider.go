package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	colabUsageTimeout   = 60 * time.Second
	colabStopTimeout    = 60 * time.Second
	defaultColabSession = "fd-burst"
)

var (
	usageBalanceRE = regexp.MustCompile(`(?i)Current balance:\s*(\d+(?:\.\d+)?)\s+compute units`)
	usageActiveRE  = regexp.MustCompile(`(?i)Active assignments:\s*(\d+)`)
)

type colabRunner interface {
	Run(ctx context.Context, args ...string) (stdout, stderr string, err error)
}

type execColabRunner struct {
	binary  string
	adcPath string
}

func (r *execColabRunner) Run(ctx context.Context, args ...string) (stdoutText, stderrText string, err error) {
	cmd := exec.CommandContext(ctx, r.binary, colabCommandArgs(args)...) //nolint:gosec // G204: colab binary is operator-configured and path-validated
	cmd.Env = colabSubprocessEnv(r.adcPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr == nil {
		return stdout.String(), stderr.String(), nil
	}
	if ctx.Err() != nil {
		return stdout.String(), stderr.String(), ctx.Err()
	}
	return stdout.String(), stderr.String(), fmt.Errorf("colab command failed: %w", runErr)
}

func colabCommandArgs(args []string) []string {
	return append([]string{"--auth=adc"}, args...)
}

func colabSubprocessEnv(adcPath string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "GOOGLE_APPLICATION_CREDENTIALS=") {
			continue
		}
		env = append(env, item)
	}
	return append(env, "GOOGLE_APPLICATION_CREDENTIALS="+adcPath)
}

type colabUsage struct {
	Balance           float64
	ActiveAssignments int
}

func parseColabUsage(output string) (colabUsage, error) {
	balanceMatch := usageBalanceRE.FindStringSubmatch(output)
	if len(balanceMatch) != 2 {
		return colabUsage{}, fmt.Errorf("colab usage output missing Current balance")
	}
	activeMatch := usageActiveRE.FindStringSubmatch(output)
	if len(activeMatch) != 2 {
		return colabUsage{}, fmt.Errorf("colab usage output missing Active assignments")
	}
	balance, err := strconv.ParseFloat(balanceMatch[1], 64)
	if err != nil {
		return colabUsage{}, fmt.Errorf("parse colab balance: %w", err)
	}
	active, err := strconv.Atoi(activeMatch[1])
	if err != nil {
		return colabUsage{}, fmt.Errorf("parse colab active assignments: %w", err)
	}
	return colabUsage{Balance: balance, ActiveAssignments: active}, nil
}

func queryColabUsage(ctx context.Context, runner colabRunner) (colabUsage, error) {
	ctx, cancel := requestContext(ctx, colabUsageTimeout)
	defer cancel()
	stdout, stderr, err := runner.Run(ctx, "usage")
	if err != nil {
		return colabUsage{}, fmt.Errorf("colab usage failed: %w", err)
	}
	combined := stdout
	if strings.TrimSpace(combined) == "" {
		combined = stderr
	}
	return parseColabUsage(combined)
}

func acquireGPULock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666) //nolint:gosec // G302: shared lock must be writable by coordinating service uids
	if err != nil {
		return nil, fmt.Errorf("open colab GPU lock %s: %w", path, err)
	}
	// The lock coordinates independent local GPU batch workers running under
	// different uids. Best-effort chmod keeps an existing root-owned lock
	// usable by them; content is never stored in the lock file.
	_ = os.Chmod(path, 0o666) //nolint:gosec // G302: shared lock must be writable by coordinating service uids
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("colab GPU lock %s is busy: %w", path, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func sanitizeSessionPart(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 24 {
		out = out[:24]
	}
	if out == "" {
		out = "batch"
	}
	return out
}

func colabSessionName(cfg config) string {
	if strings.TrimSpace(cfg.colabSession) != "" {
		return strings.TrimSpace(cfg.colabSession)
	}
	return fmt.Sprintf("%s-%s-%d", defaultColabSession, sanitizeSessionPart(cfg.batchID), time.Now().Unix())
}

func stopColabSession(ctx context.Context, runner colabRunner, session string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), colabStopTimeout)
	defer cancel()
	_, _, err := runner.Run(ctx, "stop", "-s", session)
	if err != nil {
		return fmt.Errorf("colab stop failed: %w", err)
	}
	return nil
}

type colabSessionControl struct {
	once    sync.Once
	runner  colabRunner
	session string
	err     error
}

func (c *colabSessionControl) Stop(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.once.Do(func() {
		c.err = stopColabSession(ctx, c.runner, c.session)
	})
	return c.err
}

type colabRun struct {
	ctx        context.Context
	workCtx    context.Context
	cancelWork context.CancelFunc
	cfg        config
	spool      *spooledMisses
	client     *fdClient
	out        io.Writer
	started    time.Time
	runner     colabRunner
	session    string
	sessionCtl *colabSessionControl
	tempDir    string
	scriptPath string
}

func runColab(run *colabRun) error {
	if run.belowMinMisses() {
		return run.printSkip()
	}
	unlock, err := acquireGPULock(run.cfg.colabLockPath)
	if err != nil {
		return err
	}
	defer unlock()
	before, err := run.begin()
	if err != nil {
		return err
	}
	defer run.cancelWork()
	defer run.cleanupWorkspace()
	return run.finish(before)
}

func (r *colabRun) belowMinMisses() bool {
	if r.cfg.force {
		return false
	}
	return r.spool.Misses < r.cfg.minMisses
}

func (r *colabRun) printSkip() error {
	_, err := fmt.Fprintf(r.out, "[fd-burst] skip colab: misses=%d < min_misses=%d (use --force to override)\n", r.spool.Misses, r.cfg.minMisses)
	return err
}

func (r *colabRun) begin() (colabUsage, error) {
	if r.runner == nil {
		r.runner = &execColabRunner{binary: r.cfg.colabBinary, adcPath: r.cfg.colabADCPath}
	}
	r.workCtx, r.cancelWork = context.WithTimeout(r.ctx, r.cfg.colabTimeout)
	r.session = colabSessionName(r.cfg)
	r.sessionCtl = &colabSessionControl{runner: r.runner, session: r.session}
	before, err := r.preflightUsage()
	if err != nil {
		r.cancelWork()
		return colabUsage{}, err
	}
	if err := r.startSession(); err != nil {
		r.cancelWork()
		return colabUsage{}, errors.Join(fmt.Errorf("colab new failed: %w", err), r.sessionCtl.Stop(r.ctx))
	}
	if err := r.prepareWorkspace(); err != nil {
		r.cancelWork()
		return colabUsage{}, errors.Join(err, r.sessionCtl.Stop(r.ctx))
	}
	return before, nil
}

func (r *colabRun) preflightUsage() (colabUsage, error) {
	before, err := queryColabUsage(r.ctx, r.runner)
	if err != nil {
		return colabUsage{}, err
	}
	if before.ActiveAssignments > 0 {
		return colabUsage{}, fmt.Errorf("colab has %d active assignments; refusing to allocate another VM", before.ActiveAssignments)
	}
	if before.Balance+0.01 < r.cfg.maxCU {
		return colabUsage{}, fmt.Errorf("colab balance %.2f CU is below --max-cu %.2f", before.Balance, r.cfg.maxCU)
	}
	return before, nil
}

func (r *colabRun) startSession() error {
	var lastErr error
	for _, gpu := range colabGPUOrder(r.cfg.gpu) {
		_, _, err := r.runner.Run(r.workCtx, "new", "-s", r.session, "--gpu", gpu)
		if err == nil {
			r.cfg.gpu = gpu
			return nil
		}
		lastErr = err
		if r.workCtx.Err() != nil {
			return err
		}
	}
	return lastErr
}

func colabGPUOrder(gpu string) []string {
	if gpu == gpuAuto {
		return []string{"L4", "T4"}
	}
	return []string{gpu}
}

func (r *colabRun) prepareWorkspace() error {
	tmpDir, err := os.MkdirTemp("", "fd-burst-colab-*")
	if err != nil {
		return fmt.Errorf("create colab workdir: %w", err)
	}
	r.tempDir = tmpDir
	r.scriptPath = filepath.Join(tmpDir, "remote.py")
	if err := os.WriteFile(r.scriptPath, []byte(colabRemoteScript), 0o600); err != nil {
		return fmt.Errorf("write remote script: %w", err)
	}
	return nil
}

func (r *colabRun) cleanupWorkspace() {
	if r.tempDir == "" {
		return
	}
	_ = os.RemoveAll(r.tempDir)
}

func (r *colabRun) finish(before colabUsage) error {
	flowErr := r.runFlow()
	stopErr := r.sessionCtl.Stop(r.ctx)
	return r.report(before, flowErr, stopErr)
}

func (r *colabRun) runFlow() error {
	if err := r.uploadScript(); err != nil {
		return fmt.Errorf("colab script upload failed: %w", err)
	}
	provider := &colabVectorProvider{
		cfg:            r.cfg,
		runner:         r.runner,
		session:        r.session,
		tempDir:        r.tempDir,
		script:         "/content/fd_burst_remote.py",
		batchCap:       clampInt(r.cfg.chunkSize, 64),
		stopAfterCall:  1 + numIngestWindows(r.spool.Misses, r.cfg.ingestEvery),
		sessionControl: r.sessionCtl,
	}
	flow := &providerRun{
		ctx:         r.ctx,
		providerCtx: r.workCtx,
		cfg:         r.cfg,
		client:      r.client,
		spool:       r.spool,
		provider:    provider,
		out:         r.out,
		started:     r.started,
	}
	return flow.run()
}

func numIngestWindows(misses, windowSize int) int {
	if misses <= 0 {
		return 0
	}
	return (misses + windowSize - 1) / windowSize
}

func (r *colabRun) uploadScript() error {
	if _, _, err := r.runner.Run(r.workCtx, "upload", "-s", r.session, r.scriptPath, "/content/fd_burst_remote.py"); err != nil {
		return err
	}
	return nil
}

func (r *colabRun) report(before colabUsage, flowErr, stopErr error) error {
	errs := nonNilErrors(flowErr, stopErr)
	after, afterErr := r.afterUsage(r.ctx)
	if afterErr != nil {
		errs = append(errs, fmt.Errorf("post-run colab usage failed: %w", afterErr))
		return errors.Join(errs...)
	}
	errs = append(errs, validateColabSpend(before, after, r.cfg.maxCU)...)
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	spent := spentColabCU(before, after)
	if _, err := fmt.Fprintf(r.out, "[fd-burst] cu_spent=%.2f active_assignments=%d\n", spent, after.ActiveAssignments); err != nil {
		return err
	}
	return nil
}

func (r *colabRun) afterUsage(ctx context.Context) (colabUsage, error) {
	afterCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), colabUsageTimeout)
	defer cancel()
	return queryColabUsage(afterCtx, r.runner)
}

func nonNilErrors(errs ...error) []error {
	var out []error
	for _, err := range errs {
		if err != nil {
			out = append(out, err)
		}
	}
	return out
}

func validateColabSpend(before, after colabUsage, maxCU float64) []error {
	var errs []error
	if after.ActiveAssignments != 0 {
		errs = append(errs, fmt.Errorf("colab active assignments after stop = %d, want 0", after.ActiveAssignments))
	}
	if spentColabCU(before, after) > maxCU+0.01 {
		errs = append(errs, fmt.Errorf("colab CU spent %.2f exceeds --max-cu %.2f", spentColabCU(before, after), maxCU))
	}
	return errs
}

func spentColabCU(before, after colabUsage) float64 {
	spent := before.Balance - after.Balance
	if spent < 0 {
		return 0
	}
	return spent
}

type colabVectorProvider struct {
	cfg            config
	runner         colabRunner
	session        string
	tempDir        string
	script         string
	batchCap       int
	counter        int
	stopAfterCall  int
	sessionControl *colabSessionControl
}

func (p *colabVectorProvider) EmbedRecords(ctx context.Context, records []missRecord, chunkSize, concurrency int) ([]ingestRecord, error) {
	_ = concurrency // one remote model process preserves parity and is bounded by the single Colab GPU
	if len(records) == 0 {
		return nil, nil
	}
	p.counter++
	transfer := p.newTransfer(p.counter, clampInt(chunkSize, p.batchCap))
	defer transfer.cleanup()
	vectors, err := transfer.run(ctx, records)
	if err != nil {
		return nil, err
	}
	if p.shouldStop(p.counter) {
		if err := p.sessionControl.Stop(ctx); err != nil {
			return nil, fmt.Errorf("colab stop before ingest: %w", err)
		}
	}
	return vectors, nil
}

func (p *colabVectorProvider) shouldStop(id int) bool {
	if p.sessionControl == nil {
		return false
	}
	if p.stopAfterCall <= 0 {
		return false
	}
	return id >= p.stopAfterCall
}

func (p *colabVectorProvider) newTransfer(id, batchSize int) colabTransfer {
	return colabTransfer{
		runner:       p.runner,
		session:      p.session,
		script:       p.script,
		batchSize:    batchSize,
		inputPath:    filepath.Join(p.tempDir, fmt.Sprintf("in-%d.jsonl.gz", id)),
		outputPath:   filepath.Join(p.tempDir, fmt.Sprintf("out-%d.jsonl.gz", id)),
		driverPath:   filepath.Join(p.tempDir, fmt.Sprintf("driver-%d.py", id)),
		remoteInput:  fmt.Sprintf("/content/fd-burst-%d-in.jsonl.gz", id),
		remoteOutput: fmt.Sprintf("/content/fd-burst-%d-out.jsonl.gz", id),
	}
}

type colabTransfer struct {
	runner       colabRunner
	session      string
	script       string
	batchSize    int
	inputPath    string
	outputPath   string
	driverPath   string
	remoteInput  string
	remoteOutput string
}

func (t *colabTransfer) run(ctx context.Context, records []missRecord) ([]ingestRecord, error) {
	if err := t.writeInput(records); err != nil {
		return nil, err
	}
	if err := t.upload(ctx); err != nil {
		return nil, fmt.Errorf("colab input upload failed: %w", err)
	}
	if err := t.exec(ctx); err != nil {
		return nil, fmt.Errorf("colab exec failed: %w", err)
	}
	if err := t.download(ctx); err != nil {
		return nil, fmt.Errorf("colab output download failed: %w", err)
	}
	return readGzipIngestRecords(t.outputPath, records)
}

func (t *colabTransfer) writeInput(records []missRecord) error {
	return writeGzipMissRecords(t.inputPath, records)
}

func (t *colabTransfer) upload(ctx context.Context) error {
	if _, _, err := t.runner.Run(ctx, "upload", "-s", t.session, t.inputPath, t.remoteInput); err != nil {
		return err
	}
	return nil
}

func (t *colabTransfer) exec(ctx context.Context) error {
	if err := t.writeDriver(); err != nil {
		return err
	}
	if _, _, err := t.runner.Run(ctx, "exec", "-s", t.session, "-f", t.driverPath, "--timeout", "0"); err != nil {
		return err
	}
	return nil
}

func (t *colabTransfer) download(ctx context.Context) error {
	if _, _, err := t.runner.Run(ctx, "download", "-s", t.session, t.remoteOutput, t.outputPath); err != nil {
		return err
	}
	return nil
}

func (t *colabTransfer) writeDriver() error {
	driver := fmt.Sprintf(`import os
import runpy

os.environ["FD_BURST_INPUT"] = "%s"
os.environ["FD_BURST_OUTPUT"] = "%s"
os.environ["FD_BURST_BATCH_SIZE"] = "%d"
runpy.run_path("%s", run_name="__main__")
`, t.remoteInput, t.remoteOutput, t.batchSize, t.script)
	if err := os.WriteFile(t.driverPath, []byte(driver), 0o600); err != nil { //nolint:gosec // G703: path is generated under os.MkdirTemp
		return fmt.Errorf("write colab driver: %w", err)
	}
	return nil
}

func (t *colabTransfer) cleanup() {
	_ = os.Remove(t.inputPath)
	_ = os.Remove(t.outputPath)
	_ = os.Remove(t.driverPath)
}

func writeGzipMissRecords(path string, records []missRecord) error {
	f, err := os.Create(path) //nolint:gosec // G304: path is generated under os.MkdirTemp
	if err != nil {
		return fmt.Errorf("create colab input: %w", err)
	}
	gz, err := gzip.NewWriterLevel(f, gzip.BestCompression)
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("compress colab input: %w", err)
	}
	enc := json.NewEncoder(gz)
	enc.SetEscapeHTML(false)
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			_ = gz.Close()
			_ = f.Close()
			return fmt.Errorf("encode colab input: %w", err)
		}
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		return fmt.Errorf("close colab input: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close colab input file: %w", err)
	}
	return nil
}

func readGzipIngestRecords(path string, expected []missRecord) ([]ingestRecord, error) {
	f, err := os.Open(path) //nolint:gosec // G304: path is generated under os.MkdirTemp
	if err != nil {
		return nil, fmt.Errorf("open colab output: %w", err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("decompress colab output: %w", err)
	}
	defer func() { _ = gz.Close() }()
	records, err := scanGzipIngestRecords(gz)
	if err != nil {
		return nil, err
	}
	if err := validateProviderRecords(records, expected); err != nil {
		return nil, err
	}
	return records, nil
}

func scanGzipIngestRecords(reader io.Reader) ([]ingestRecord, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	out := make([]ingestRecord, 0, 64)
	for scanner.Scan() {
		if err := appendIngestLine(&out, scanner.Bytes()); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read colab output: %w", err)
	}
	return out, nil
}

func appendIngestLine(out *[]ingestRecord, raw []byte) error {
	line := bytes.TrimSpace(raw)
	if len(line) == 0 {
		return nil
	}
	var rec ingestRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return fmt.Errorf("decode colab output: %w", err)
	}
	*out = append(*out, rec)
	return nil
}

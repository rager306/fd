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
	cmdArgs := append([]string{"--auth=adc"}, args...)
	cmd := exec.CommandContext(ctx, r.binary, cmdArgs...) //nolint:gosec // G204: colab binary is operator-configured and path-validated
	env := make([]string, 0, len(os.Environ())+1)
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "GOOGLE_APPLICATION_CREDENTIALS=") {
			continue
		}
		env = append(env, item)
	}
	env = append(env, "GOOGLE_APPLICATION_CREDENTIALS="+r.adcPath)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if runErr := cmd.Run(); runErr != nil {
		if ctx.Err() != nil {
			return stdout.String(), stderr.String(), ctx.Err()
		}
		return stdout.String(), stderr.String(), fmt.Errorf("colab command failed: %w", runErr)
	}
	stdoutText, stderrText, err = stdout.String(), stderr.String(), nil
	return stdoutText, stderrText, err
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
	usage, err := parseColabUsage(combined)
	if err != nil {
		return colabUsage{}, err
	}
	return usage, nil
}

func acquireGPULock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666) //nolint:gosec // G302: shared lock must be writable by coordinating service uids
	if err != nil {
		return nil, fmt.Errorf("open colab GPU lock %s: %w", path, err)
	}
	// The lock coordinates independent services (e.g. law-nexus-ocr) running
	// under different uids. Best-effort chmod keeps an existing root-owned lock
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

//nolint:gocyclo // Colab lock, budget, session, ingest, and stop ordering must remain one audited sequence.
func runColab(ctx context.Context, cfg config, spool *spooledMisses, client *fdClient, out io.Writer, started time.Time, runner colabRunner) error {
	if spool.Misses < cfg.minMisses && !cfg.force {
		if _, err := fmt.Fprintf(out, "[fd-burst] skip colab: misses=%d < min_misses=%d (use --force to override)\n", spool.Misses, cfg.minMisses); err != nil {
			return err
		}
		return nil
	}
	unlock, err := acquireGPULock(cfg.colabLockPath)
	if err != nil {
		return err
	}
	defer unlock()

	if runner == nil {
		runner = &execColabRunner{binary: cfg.colabBinary, adcPath: cfg.colabADCPath}
	}
	before, err := queryColabUsage(ctx, runner)
	if err != nil {
		return err
	}
	if before.ActiveAssignments > 0 {
		return fmt.Errorf("colab has %d active assignments; refusing to allocate another VM", before.ActiveAssignments)
	}
	if before.Balance+0.01 < cfg.maxCU {
		return fmt.Errorf("colab balance %.2f CU is below --max-cu %.2f", before.Balance, cfg.maxCU)
	}

	workCtx, workCancel := context.WithTimeout(ctx, cfg.colabTimeout)
	defer workCancel()

	session := colabSessionName(cfg)
	sessionCtl := &colabSessionControl{runner: runner, session: session}
	// Always attempt stop, including when allocation itself fails; Stop is
	// idempotent so the explicit post-flow stop below and this safety net share
	// one colab stop invocation.
	defer func() { _ = sessionCtl.Stop(ctx) }()

	if _, _, err := runner.Run(workCtx, "new", "-s", session, "--gpu", cfg.gpu); err != nil {
		return errors.Join(fmt.Errorf("colab new failed: %w", err), sessionCtl.Stop(ctx))
	}
	tmpDir, err := os.MkdirTemp("", "fd-burst-colab-*")
	if err != nil {
		return errors.Join(fmt.Errorf("create colab workdir: %w", err), sessionCtl.Stop(ctx))
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	remoteScriptLocal := filepath.Join(tmpDir, "remote.py")
	if err := os.WriteFile(remoteScriptLocal, []byte(colabRemoteScript), 0o600); err != nil {
		return errors.Join(fmt.Errorf("write remote script: %w", err), sessionCtl.Stop(ctx))
	}

	flowErr := func() error {
		if _, _, err := runner.Run(workCtx, "upload", "-s", session, remoteScriptLocal, "/content/fd_burst_remote.py"); err != nil {
			return fmt.Errorf("colab script upload failed: %w", err)
		}
		numWindows := 0
		if spool.Misses > 0 {
			numWindows = (spool.Misses + cfg.ingestEvery - 1) / cfg.ingestEvery
		}
		provider := &colabVectorProvider{
			cfg:            cfg,
			runner:         runner,
			session:        session,
			tempDir:        tmpDir,
			script:         "/content/fd_burst_remote.py",
			batchCap:       clampInt(cfg.chunkSize, 64),
			stopAfterCall:  1 + numWindows,
			sessionControl: sessionCtl,
		}
		return runProviderFlow(ctx, workCtx, cfg, client, spool, provider, out, started)
	}()

	stopErr := sessionCtl.Stop(ctx)

	afterCtx, afterCancel := context.WithTimeout(context.WithoutCancel(ctx), colabUsageTimeout)
	after, afterErr := queryColabUsage(afterCtx, runner)
	afterCancel()
	var errs []error
	if flowErr != nil {
		errs = append(errs, flowErr)
	}
	if stopErr != nil {
		errs = append(errs, stopErr)
	}
	if afterErr != nil {
		errs = append(errs, fmt.Errorf("post-run colab usage failed: %w", afterErr))
	} else {
		spent := before.Balance - after.Balance
		if spent < 0 {
			spent = 0
		}
		if after.ActiveAssignments != 0 {
			errs = append(errs, fmt.Errorf("colab active assignments after stop = %d, want 0", after.ActiveAssignments))
		}
		if spent > cfg.maxCU+0.01 {
			errs = append(errs, fmt.Errorf("colab CU spent %.2f exceeds --max-cu %.2f", spent, cfg.maxCU))
		}
		if len(errs) == 0 {
			if _, err := fmt.Fprintf(out, "[fd-burst] cu_spent=%.2f active_assignments=%d\n", spent, after.ActiveAssignments); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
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
	batchSize := clampInt(chunkSize, p.batchCap)
	p.counter++
	id := p.counter
	localInput := filepath.Join(p.tempDir, fmt.Sprintf("in-%d.jsonl.gz", id))
	localOutput := filepath.Join(p.tempDir, fmt.Sprintf("out-%d.jsonl.gz", id))
	localDriver := filepath.Join(p.tempDir, fmt.Sprintf("driver-%d.py", id))
	defer func() {
		_ = os.Remove(localInput)
		_ = os.Remove(localOutput)
		_ = os.Remove(localDriver)
	}()

	if err := writeGzipMissRecords(localInput, records); err != nil {
		return nil, err
	}
	remoteInput := fmt.Sprintf("/content/fd-burst-%d-in.jsonl.gz", id)
	remoteOutput := fmt.Sprintf("/content/fd-burst-%d-out.jsonl.gz", id)
	if _, _, err := p.runner.Run(ctx, "upload", "-s", p.session, localInput, remoteInput); err != nil {
		return nil, fmt.Errorf("colab input upload failed: %w", err)
	}
	driver := fmt.Sprintf(`import os
import runpy

os.environ["FD_BURST_INPUT"] = "%s"
os.environ["FD_BURST_OUTPUT"] = "%s"
os.environ["FD_BURST_BATCH_SIZE"] = "%d"
runpy.run_path("%s", run_name="__main__")
`, remoteInput, remoteOutput, batchSize, p.script)
	if err := os.WriteFile(localDriver, []byte(driver), 0o600); err != nil { //nolint:gosec // G703: path is generated under os.MkdirTemp
		return nil, fmt.Errorf("write colab driver: %w", err)
	}
	if _, _, err := p.runner.Run(ctx, "exec", "-s", p.session, "-f", localDriver, "--timeout", "0"); err != nil {
		return nil, fmt.Errorf("colab exec failed: %w", err)
	}
	if _, _, err := p.runner.Run(ctx, "download", "-s", p.session, remoteOutput, localOutput); err != nil {
		return nil, fmt.Errorf("colab output download failed: %w", err)
	}
	vectors, err := readGzipIngestRecords(localOutput, records)
	if err != nil {
		return nil, err
	}
	p.counter = id
	if p.sessionControl != nil && p.stopAfterCall > 0 && p.counter >= p.stopAfterCall {
		if err := p.sessionControl.Stop(ctx); err != nil {
			return nil, fmt.Errorf("colab stop before ingest: %w", err)
		}
	}
	return vectors, nil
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

	scanner := bufio.NewScanner(gz)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	out := make([]ingestRecord, 0, len(expected))
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec ingestRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, fmt.Errorf("decode colab output: %w", err)
		}
		out = append(out, rec)
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("read colab output: %w", err)
		}
		return nil, fmt.Errorf("read colab output: %w", err)
	}
	if len(out) != len(expected) {
		return nil, fmt.Errorf("colab output returned %d vectors, want %d", len(out), len(expected))
	}
	for i, rec := range out {
		want := expected[i]
		wantType := want.Type
		if wantType == "" {
			wantType = recordMiss
		}
		if rec.Type != wantType || rec.Digest != want.Digest {
			return nil, fmt.Errorf("colab output record %d mismatch (type=%s digest=%s)", i, rec.Type, rec.Digest)
		}
		if rec.Embedding == "" {
			return nil, fmt.Errorf("colab output record %d missing embedding", i)
		}
	}
	return out, nil
}

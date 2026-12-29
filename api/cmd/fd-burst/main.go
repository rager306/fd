// Package main implements the native fd-burst CLI for draining persistent fd
// batches through an HTTP provider or an ephemeral Colab GPU.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	defaultColabBinary   = "colab"
	defaultColabADCPath  = ""
	defaultColabLock     = "/var/lock/colab-gpu.lock"
	publicClassification = "public_normative_only"
)

type config struct {
	provider       string
	fdURL          string
	batchID        string
	teiURL         string
	teiAPI         string
	model          string
	chunkSize      int
	concurrency    int
	ingestEvery    int
	timeout        time.Duration
	noGzip         bool
	dryRun         bool
	gpu            string
	maxCU          float64
	minMisses      int
	force          bool
	classification string
	colabBinary    string
	colabADCPath   string
	colabLockPath  string
	colabSession   string
	colabTimeout   time.Duration
	fdAPIKey       string
	teiAPIKey      string
}

type cliDeps struct {
	getenv func(string) string
	out    io.Writer
	runner colabRunner
}

func main() {
	os.Exit(runMain())
}

func runMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	deps := cliDeps{getenv: os.Getenv, out: os.Stdout}
	if err := execute(ctx, os.Args[1:], deps); err != nil {
		fmt.Fprintln(os.Stderr, "error: "+sanitizeErrorLine(err))
		return 1
	}
	return 0
}

func clampInt(v, hi int) int {
	if v < 1 {
		return 1
	}
	if v > hi {
		return hi
	}
	return v
}

func sanitizeErrorLine(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.Join(strings.Fields(err.Error()), " ")
	if len(msg) > 1024 {
		msg = msg[:1024]
	}
	return msg
}

func execute(ctx context.Context, args []string, deps cliDeps) error {
	cfg, err := parseConfig(args, deps.getenv)
	if err != nil {
		return err
	}
	started := time.Now()
	client := newFDClient(cfg.fdURL, cfg.fdAPIKey, cfg.timeout)
	spool, err := fetchMisses(ctx, client, cfg.batchID)
	if err != nil {
		return err
	}
	defer spool.close()

	if _, err := fmt.Fprintf(deps.out, "[fd-burst] batch=%s canaries=%d misses=%d\n", cfg.batchID, len(spool.Canaries), spool.Misses); err != nil {
		return err
	}
	if cfg.dryRun {
		return nil
	}
	switch cfg.provider {
	case providerHTTP:
		run := &providerRun{
			ctx:         ctx,
			providerCtx: ctx,
			cfg:         cfg,
			client:      client,
			spool:       spool,
			provider:    newHTTPVectorProvider(cfg),
			out:         deps.out,
			started:     started,
		}
		return run.run()
	case providerColab:
		run := &colabRun{
			ctx:     ctx,
			cfg:     cfg,
			spool:   spool,
			client:  client,
			out:     deps.out,
			started: started,
			runner:  deps.runner,
		}
		return runColab(run)
	default:
		return fmt.Errorf("unsupported --provider %q", cfg.provider)
	}
}

func parseConfig(args []string, getenv func(string) string) (config, error) {
	raw, err := parseFlagConfig(args, getenv)
	if err != nil {
		return raw.cfg, err
	}
	return normalizeConfig(raw, getenv)
}

type flagConfig struct {
	cfg                 config
	timeoutSeconds      float64
	colabTimeoutSeconds float64
	maxCU               float64
}

func parseFlagConfig(args []string, getenv func(string) string) (flagConfig, error) {
	var raw flagConfig
	fs := flag.NewFlagSet("fd-burst", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerFlags(fs, &raw, getenv)
	if err := fs.Parse(args); err != nil {
		return raw, err
	}
	if fs.NArg() != 0 {
		return raw, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	return raw, nil
}

func registerFlags(fs *flag.FlagSet, raw *flagConfig, getenv func(string) string) {
	defBinary := strings.TrimSpace(getenv("FD_COLAB_BINARY"))
	if defBinary == "" {
		defBinary = defaultColabBinary
	}
	defADC := strings.TrimSpace(getenv("FD_COLAB_ADC_PATH"))
	if defADC == "" {
		defADC = defaultColabADCPath
	}
	fs.StringVar(&raw.cfg.provider, "provider", providerHTTP, "http or colab")
	fs.StringVar(&raw.cfg.fdURL, "fd-url", "http://127.0.0.1:8000", "fd API base URL")
	fs.StringVar(&raw.cfg.batchID, "batch-id", "", "batch ID")
	fs.StringVar(&raw.cfg.teiURL, "tei-url", "", "embedding backend base URL for --provider http")
	fs.StringVar(&raw.cfg.teiAPI, "tei-api", teiAPINative, "tei or openai")
	fs.StringVar(&raw.cfg.model, "model", "deepvk/USER-bge-m3", "model ID for OpenAI-compatible endpoints")
	fs.IntVar(&raw.cfg.chunkSize, "chunk-size", 32, "texts per embedding request")
	fs.IntVar(&raw.cfg.concurrency, "concurrency", 4, "concurrent HTTP embedding windows")
	fs.IntVar(&raw.cfg.ingestEvery, "ingest-every", 2000, "misses per ingest chunk")
	fs.Float64Var(&raw.timeoutSeconds, "timeout", 60, "HTTP timeout in seconds")
	fs.BoolVar(&raw.cfg.noGzip, "no-gzip", false, "send uncompressed NDJSON")
	fs.BoolVar(&raw.cfg.dryRun, "dry-run", false, "fetch misses only")
	fs.StringVar(&raw.cfg.gpu, "gpu", "L4", "Colab GPU: L4, T4, A100, or auto")
	fs.Float64Var(&raw.maxCU, "max-cu", 2.0, "maximum Colab CU budget")
	fs.IntVar(&raw.cfg.minMisses, "min-misses", 1, "skip Colab below this many misses")
	fs.BoolVar(&raw.cfg.force, "force", false, "run Colab even below min-misses")
	fs.StringVar(&raw.cfg.classification, "classification", "", "must be public_normative_only for colab")
	fs.StringVar(&raw.cfg.colabBinary, "colab-binary", defBinary, "colab CLI binary")
	fs.StringVar(&raw.cfg.colabADCPath, "colab-adc-path", defADC, "ADC JSON path passed only to colab subprocess")
	fs.StringVar(&raw.cfg.colabLockPath, "colab-lock", defaultColabLock, "shared host flock path")
	fs.StringVar(&raw.cfg.colabSession, "colab-session", "", "Colab session name (generated when empty)")
	fs.Float64Var(&raw.colabTimeoutSeconds, "colab-timeout", 900, "Colab command budget in seconds")
}

func normalizeConfig(raw flagConfig, getenv func(string) string) (config, error) {
	cfg := normalizeConfigFields(raw.cfg)
	if err := validateBaseConfig(cfg); err != nil {
		return cfg, err
	}
	if err := validateTimeout(raw.timeoutSeconds); err != nil {
		return cfg, err
	}
	cfg.timeout = timeoutFromSeconds(raw.timeoutSeconds)
	cfg = applyNumericDefaults(cfg)
	cfg, err := normalizeProviderConfig(cfg, raw)
	if err != nil {
		return cfg, err
	}
	return applyAPIKeys(cfg, getenv)
}

func applyNumericDefaults(cfg config) config {
	cfg.chunkSize = clampInt(cfg.chunkSize, 64)
	if cfg.concurrency < 1 {
		cfg.concurrency = 1
	}
	if cfg.ingestEvery < 1 {
		cfg.ingestEvery = 1
	}
	return cfg
}

func normalizeProviderConfig(cfg config, raw flagConfig) (config, error) {
	if cfg.provider == providerColab {
		return normalizeColabConfig(cfg, raw)
	}
	if err := validateHTTPProvider(cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func normalizeConfigFields(cfg config) config {
	cfg.provider = strings.ToLower(strings.TrimSpace(cfg.provider))
	cfg.fdURL = strings.TrimSpace(cfg.fdURL)
	cfg.batchID = strings.TrimSpace(cfg.batchID)
	cfg.teiURL = strings.TrimSpace(cfg.teiURL)
	cfg.teiAPI = strings.ToLower(strings.TrimSpace(cfg.teiAPI))
	cfg.gpu = strings.ToUpper(strings.TrimSpace(cfg.gpu))
	cfg.classification = strings.TrimSpace(cfg.classification)
	cfg.colabBinary = strings.TrimSpace(cfg.colabBinary)
	cfg.colabADCPath = strings.TrimSpace(cfg.colabADCPath)
	cfg.colabLockPath = strings.TrimSpace(cfg.colabLockPath)
	cfg.colabSession = strings.TrimSpace(cfg.colabSession)
	return cfg
}

func validateBaseConfig(cfg config) error {
	if cfg.batchID == "" {
		return fmt.Errorf("--batch-id is required")
	}
	switch cfg.provider {
	case providerHTTP, providerColab:
	default:
		return fmt.Errorf("--provider must be http or colab, got %q", cfg.provider)
	}
	if cfg.fdURL == "" {
		return fmt.Errorf("--fd-url must not be empty")
	}
	switch cfg.teiAPI {
	case teiAPINative, teiAPIOpenAI:
	default:
		return fmt.Errorf("--tei-api must be tei or openai, got %q", cfg.teiAPI)
	}
	return nil
}

func validateTimeout(seconds float64) error {
	if math.IsNaN(seconds) {
		return fmt.Errorf("--timeout must be finite")
	}
	if math.IsInf(seconds, 0) {
		return fmt.Errorf("--timeout must be finite")
	}
	return nil
}

func timeoutFromSeconds(seconds float64) time.Duration {
	if seconds <= 0 {
		return 60 * time.Second
	}
	return time.Duration(seconds * float64(time.Second))
}

func normalizeColabConfig(cfg config, raw flagConfig) (config, error) {
	if cfg.classification != publicClassification {
		return cfg, fmt.Errorf("--provider colab requires explicit --classification %s", publicClassification)
	}
	if !validColabGPU(cfg.gpu) {
		return cfg, fmt.Errorf("--gpu must be L4, T4, A100, or auto, got %q", cfg.gpu)
	}
	if !positiveFinite(raw.maxCU) {
		return cfg, fmt.Errorf("--max-cu must be a positive finite number")
	}
	cfg.maxCU = raw.maxCU
	if cfg.minMisses < 0 {
		return cfg, fmt.Errorf("--min-misses must be >= 0")
	}
	if !positiveFinite(raw.colabTimeoutSeconds) {
		return cfg, fmt.Errorf("--colab-timeout must be a positive finite number")
	}
	cfg.colabTimeout = timeoutFromSeconds(raw.colabTimeoutSeconds)
	if err := validateColabPaths(cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func validColabGPU(gpu string) bool {
	switch gpu {
	case "L4", "T4", "A100", gpuAuto:
		return true
	default:
		return false
	}
}

func positiveFinite(value float64) bool {
	if math.IsNaN(value) {
		return false
	}
	if math.IsInf(value, 0) {
		return false
	}
	return value > 0
}

func validateHTTPProvider(cfg config) error {
	if cfg.dryRun {
		return nil
	}
	if cfg.teiURL == "" {
		return fmt.Errorf("--tei-url is required for --provider http unless --dry-run is set")
	}
	return nil
}

func applyAPIKeys(cfg config, getenv func(string) string) (config, error) {
	cfg.fdAPIKey = strings.TrimSpace(getenv("FD_API_KEY"))
	if cfg.fdAPIKey == "" {
		return cfg, fmt.Errorf("FD_API_KEY environment variable is required")
	}
	cfg.teiAPIKey = strings.TrimSpace(getenv("TEI_API_KEY"))
	return cfg, nil
}

func validateColabPaths(cfg config) error {
	if cfg.colabBinary == "" {
		return fmt.Errorf("--colab-binary or FD_COLAB_BINARY is required for --provider colab")
	}
	if cfg.colabADCPath == "" {
		return fmt.Errorf("--colab-adc-path or FD_COLAB_ADC_PATH is required for --provider colab")
	}
	if cfg.colabLockPath == "" {
		return fmt.Errorf("--colab-lock must not be empty")
	}
	if _, err := exec.LookPath(cfg.colabBinary); err != nil {
		return fmt.Errorf("colab binary %s: %w", cfg.colabBinary, err)
	}
	return validateADCFile(cfg.colabADCPath)
}

func validateADCFile(path string) error {
	adcInfo, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("colab ADC path %s: %w", path, err)
	}
	if adcInfo.IsDir() {
		return fmt.Errorf("colab ADC path %s is a directory", path)
	}
	return nil
}

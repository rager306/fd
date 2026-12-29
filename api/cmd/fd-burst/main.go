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
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	defaultColabBinary   = "/root/.local/bin/colab"
	defaultColabADCPath  = "/etc/lawnexus-hub/colab-adc.json"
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

func main() {
	os.Exit(runMain())
}

func runMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, os.Args[1:], os.Getenv, os.Stdout, nil); err != nil {
		fmt.Fprintln(os.Stderr, "error: "+sanitizeErrorLine(err))
		return 1
	}
	return 0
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

func execute(ctx context.Context, args []string, getenv func(string) string, out io.Writer, runner colabRunner) error {
	cfg, err := parseConfig(args, getenv)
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

	if _, err := fmt.Fprintf(out, "[fd-burst] batch=%s canaries=%d misses=%d\n", cfg.batchID, len(spool.Canaries), spool.Misses); err != nil {
		return err
	}
	if cfg.dryRun {
		return nil
	}
	switch cfg.provider {
	case providerHTTP:
		provider := newHTTPVectorProvider(cfg)
		return runProviderFlow(ctx, ctx, cfg, client, spool, provider, out, started)
	case providerColab:
		return runColab(ctx, cfg, spool, client, out, started, runner)
	default:
		return fmt.Errorf("unsupported --provider %q", cfg.provider)
	}
}

//nolint:gocyclo // CLI flag validation is intentionally explicit and covered by tests.
func parseConfig(args []string, getenv func(string) string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("fd-burst", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	defADC := strings.TrimSpace(getenv("FD_COLAB_ADC_PATH"))
	if defADC == "" {
		defADC = defaultColabADCPath
	}
	var timeoutSec float64
	var colabTimeoutSec float64
	var maxCU float64
	fs.StringVar(&cfg.provider, "provider", providerHTTP, "http or colab")
	fs.StringVar(&cfg.fdURL, "fd-url", "http://127.0.0.1:8000", "fd API base URL")
	fs.StringVar(&cfg.batchID, "batch-id", "", "batch ID")
	fs.StringVar(&cfg.teiURL, "tei-url", "", "embedding backend base URL for --provider http")
	fs.StringVar(&cfg.teiAPI, "tei-api", teiAPINative, "tei or openai")
	fs.StringVar(&cfg.model, "model", "deepvk/USER-bge-m3", "model ID for OpenAI-compatible endpoints")
	fs.IntVar(&cfg.chunkSize, "chunk-size", 32, "texts per embedding request")
	fs.IntVar(&cfg.concurrency, "concurrency", 4, "concurrent HTTP embedding windows")
	fs.IntVar(&cfg.ingestEvery, "ingest-every", 2000, "misses per ingest chunk")
	fs.Float64Var(&timeoutSec, "timeout", 60, "HTTP timeout in seconds")
	fs.BoolVar(&cfg.noGzip, "no-gzip", false, "send uncompressed NDJSON")
	fs.BoolVar(&cfg.dryRun, "dry-run", false, "fetch misses only")
	fs.StringVar(&cfg.gpu, "gpu", "L4", "Colab GPU: L4, T4, or A100")
	fs.Float64Var(&maxCU, "max-cu", 2.0, "maximum Colab CU budget")
	fs.IntVar(&cfg.minMisses, "min-misses", 1, "skip Colab below this many misses")
	fs.BoolVar(&cfg.force, "force", false, "run Colab even below min-misses")
	fs.StringVar(&cfg.classification, "classification", "", "must be public_normative_only for colab")
	fs.StringVar(&cfg.colabBinary, "colab-binary", defaultColabBinary, "colab CLI binary")
	fs.StringVar(&cfg.colabADCPath, "colab-adc-path", defADC, "ADC JSON path passed only to colab subprocess")
	fs.StringVar(&cfg.colabLockPath, "colab-lock", defaultColabLock, "shared host flock path")
	fs.StringVar(&cfg.colabSession, "colab-session", "", "Colab session name (generated when empty)")
	fs.Float64Var(&colabTimeoutSec, "colab-timeout", 900, "Colab command budget in seconds")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() != 0 {
		return cfg, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}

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

	if cfg.batchID == "" {
		return cfg, fmt.Errorf("--batch-id is required")
	}
	if cfg.provider != providerHTTP && cfg.provider != providerColab {
		return cfg, fmt.Errorf("--provider must be http or colab, got %q", cfg.provider)
	}
	if cfg.fdURL == "" {
		return cfg, fmt.Errorf("--fd-url must not be empty")
	}
	if math.IsNaN(timeoutSec) || math.IsInf(timeoutSec, 0) {
		return cfg, fmt.Errorf("--timeout must be finite")
	}
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	cfg.timeout = time.Duration(timeoutSec * float64(time.Second))

	cfg.chunkSize = clampInt(cfg.chunkSize, 64)
	if cfg.concurrency < 1 {
		cfg.concurrency = 1
	}
	if cfg.ingestEvery < 1 {
		cfg.ingestEvery = 1
	}
	if cfg.teiAPI != teiAPINative && cfg.teiAPI != teiAPIOpenAI {
		return cfg, fmt.Errorf("--tei-api must be tei or openai, got %q", cfg.teiAPI)
	}

	if cfg.provider == providerColab {
		if cfg.classification != publicClassification {
			return cfg, fmt.Errorf("--provider colab requires explicit --classification %s", publicClassification)
		}
		switch cfg.gpu {
		case "L4", "T4", "A100":
		default:
			return cfg, fmt.Errorf("--gpu must be L4, T4, or A100, got %q", cfg.gpu)
		}
		cfg.maxCU = maxCU
		if math.IsNaN(cfg.maxCU) || math.IsInf(cfg.maxCU, 0) || cfg.maxCU <= 0 {
			return cfg, fmt.Errorf("--max-cu must be a positive finite number")
		}
		if cfg.minMisses < 0 {
			return cfg, fmt.Errorf("--min-misses must be >= 0")
		}
		if math.IsNaN(colabTimeoutSec) || math.IsInf(colabTimeoutSec, 0) || colabTimeoutSec <= 0 {
			return cfg, fmt.Errorf("--colab-timeout must be a positive finite number")
		}
		cfg.colabTimeout = time.Duration(colabTimeoutSec * float64(time.Second))
		if cfg.colabBinary == "" || cfg.colabADCPath == "" || cfg.colabLockPath == "" {
			return cfg, fmt.Errorf("--colab-binary, --colab-adc-path, and --colab-lock must not be empty")
		}
		if err := validateColabPaths(cfg); err != nil {
			return cfg, err
		}
	} else if !cfg.dryRun && cfg.teiURL == "" {
		return cfg, fmt.Errorf("--tei-url is required for --provider http unless --dry-run is set")
	}

	cfg.fdAPIKey = strings.TrimSpace(getenv("FD_API_KEY"))
	if cfg.fdAPIKey == "" {
		return cfg, fmt.Errorf("FD_API_KEY environment variable is required")
	}
	cfg.teiAPIKey = strings.TrimSpace(getenv("TEI_API_KEY"))
	return cfg, nil
}

func validateColabPaths(cfg config) error {
	binInfo, err := os.Stat(cfg.colabBinary)
	if err != nil {
		return fmt.Errorf("colab binary %s: %w", cfg.colabBinary, err)
	}
	if binInfo.IsDir() {
		return fmt.Errorf("colab binary %s is a directory", cfg.colabBinary)
	}
	if binInfo.Mode()&0o111 == 0 {
		return fmt.Errorf("colab binary %s is not executable", cfg.colabBinary)
	}
	adcInfo, err := os.Stat(cfg.colabADCPath)
	if err != nil {
		return fmt.Errorf("colab ADC path %s: %w", cfg.colabADCPath, err)
	}
	if adcInfo.IsDir() {
		return fmt.Errorf("colab ADC path %s is a directory", cfg.colabADCPath)
	}
	return nil
}

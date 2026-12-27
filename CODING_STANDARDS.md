# Coding Standards

Defect classes authors must avoid and reviewers must check in diffs. Rules enforced by `golangci-lint`, `go vet`, or `govulncheck` are omitted; add a rule here only when a real defect escaped automated checks.

## HTTP, Lifecycle, and Deadlines

- **Cover body reads in server write deadlines.** Because Go starts `WriteTimeout` as soon as request headers are read, server write deadlines must cover the full read deadline plus the handler budget and response margin, not the handler budget alone.
- **Preserve `http.ResponseController` unwrapping in middleware `ResponseWriter` wrappers.** Custom middleware types that wrap `gin.ResponseWriter` must implement `Unwrap() http.ResponseWriter` so `http.NewResponseController` can reach the underlying connection for per-route deadline extensions instead of silently failing with `http.ErrNotSupported`.
- **Apply uniform body limits and validation across every inference and queue route.** Every endpoint that accepts caller payloads—including batch and async queue routes—must bound request body size, validate input shape before enqueueing or calling the backend, and return errors in the canonical OpenAI-style error envelope.
- **Keep JSON bind-error classification independent of build-tagged decoders.** Under `-tags=go_json`, Gin's `ShouldBindJSON` returns `goccy/go-json`'s distinct `UnmarshalTypeError` type rather than `*encoding/json.UnmarshalTypeError`. Handlers that inspect `*encoding/json.UnmarshalTypeError` must decode incoming request bodies via stdlib `encoding/json` (leaving `-tags=go_json` on response marshaling) and verify bind-error classification both with and without `-tags=go_json`.
- **Route fatal server errors through graceful shutdown and propagate process cancellation to background workers.** Listener failures must enter the same shutdown path as OS signals rather than calling `os.Exit` from a goroutine; background batchers, coalescers, and queue workers must honor process cancellation and drain accepted work cleanly.
- **Close every constructor-created resource that owns a background goroutine from the site that constructs it, including test and benchmark fixtures.** Receiving an injected cache or worker does not transfer ownership of its lifecycle: closing an outer wrapper or manager stops only loops that component owns, so the constructor site must register cleanup immediately after construction even when another component also exposes its own cleanup method. Keep production-like background loops enabled in fixtures and close the resource rather than disabling the loop to avoid cleanup.
- **Keep `GOMAXPROCS` runtime-derived.** Do not override `GOMAXPROCS` with host CPU count; rely on the Go runtime's container-aware default.

## Async Queue, Batching, and Concurrency

- **Publish pending state before enqueueing work.** When handing jobs to an asynchronous worker backed by a shared result store, reserve and publish the pending entry before pushing to the queue channel (and release it if enqueueing fails) so a fast worker cannot complete before the entry exists or be overwritten by a late pending write.
- **Bound retained async results upfront by both entry count and payload size.** In-memory result stores must reserve capacity before accepting work and reject overflow rather than evicting accepted results early or growing without bound; bound stored error text sizes as well.
- **Verify backend vector counts and dimensions before marking work complete.** Never fill short responses with nil vectors or drop requested dimensions or encoding formats; fail the batch cleanly when backend output count or dimensions disagree with the request.
- **Enforce backend input caps and real wait windows in micro-batchers.** Coalescers and batch workers must count individual inputs rather than request envelopes so large requests start a new batch instead of overflowing the backend's per-call cap, and time-windowed collectors must wait for their configured window instead of flushing immediately on an empty non-blocking read.
- **Jitter retry backoffs and local cache TTLs.** Retry intervals and positive in-memory TTLs must include jitter so concurrent callers or bulk-populated entries do not wake or expire in lockstep.
- **Reserve disk quota while streaming temporary files, scan disk files outside store locks, and guard terminal state transitions.** File uploads and ingest spools must reserve shared storage quota as bytes stream to disk (releasing on abort and converting atomically on commit) rather than checking only at commit; WAL or file scans must release store locks right after opening the handle; and concurrent writers/rollbacks on a batch must serialize under the per-batch lock and skip WAL cleanup or terminal metrics when the batch was already terminal.

- **Gate quota-accounted cleanup and state transitions on durable persistence.** When metadata persistence or unlink can fail under the shared storage quota, do not remove vector checkpoints, release byte accounting, delete in-memory records, or report the new state before the durable operation succeeds; discard abandoned temporary entries on failed persistence, and back off background workers when a terminal transition is rejected instead of retrying immediately.

## Caching and Observability

- **Isolate canonical cache keys by namespace, store only full-dimension vectors, and batch L2 reads.** Multi-input endpoints must resolve L2 lookups in batched calls per chunk rather than issuing one L2 round trip per input. Cache namespaces isolate canonical L1/L2 keys and store only the full-dimension `:d1024` vector; 512-d reads clip the canonical entry, and deletes evict legacy `:d512` keys. Any change that alters vector identity (model, revision, tokenizer, chunking, or wire encoding) must isolate its cache namespace or document a flush.
- **Bound in-memory caches deterministically and run observers outside locks.** Local caches must enforce deterministic eviction under explicit entry and byte limits, and must invoke eviction or metrics callbacks only after releasing the cache lock.
- **Fence in-flight cache writes and L2-to-L1 backfills against concurrent invalidation.** Cache delete and flush operations must advance an invalidation epoch under an exclusive barrier so a concurrent set, batch set, loader result, or L2-hit backfill cannot repopulate stale entries after invalidation completes; overlapping cache writes must either be ordered before the clear or dropped.
- **Treat earlier cache-presence checks as advisory during multi-step materialization.** Never commit a batch or async job as completed with missing-vector errors when a digest that passed an earlier cache lookup expires or is evicted before finalization; abort strictly without committing partial outputs and re-schedule or recompute the missing digests.
- **Wire every registered metric to a production caller.** Do not register a Prometheus collector that is only exercised in unit tests; verify it is updated on the real serving path.
- **Keep metric HELP text aligned with emitted and effective semantics.** A Prometheus HELP string must describe what the exporter actually reports; when a zero gauge value means the feature is disabled, say so, and account for constructor or config normalization instead of describing a value as unlimited or otherwise inaccurate.
- **Route every boolean environment flag through the shared environment parser.** Feature flags and startup-validated options must accept one consistent truthy/falsy token set instead of ad-hoc comparisons or per-package parsers. Feature flags with a default fall back to that default on an unrecognized value, while startup-validated options return an error rather than silently flipping behavior.

## Security and Sensitive Data

- **Fail closed on protected routes and compare secrets over equal-length digests.** Missing or empty API keys must reject protected requests rather than disabling authentication. Hash bearer tokens to fixed-length digests before constant-time comparison so configured key length cannot be inferred from timing.
- **Keep authenticated responses private and include defensive headers.** Cacheable authenticated routes must emit `Cache-Control: private` (never `public`) so shared caches cannot serve responses across callers, and responses must carry defensive headers such as `X-Content-Type-Options: nosniff`.
- **Never ignore cryptographic randomness errors.** Check the error from `crypto/rand` when minting request or correlation IDs and fail loudly rather than returning predictable or all-zero IDs.
- **Keep secrets, raw caller texts, and model binaries out of logs, CLI arguments, reports, and git.** Pass API keys through environment variables rather than command-line flags; evaluation and benchmark reports must never record raw input text; never commit model binary artifacts.

## Evaluation Tooling and CI Workflows

- **Guard evaluation metrics against empty inputs, zero denominators, and unstable ties.** Retrieval evaluation scripts must handle empty datasets safely, break ranking ties deterministically, and keep reports free of raw inputs.
- **Pin GitHub Actions by commit SHA, use least-privilege permissions, and avoid path filters on required checks.** Required PR workflows must report on every pull request—including docs, tooling, and config-only changes—rather than leaving them blocked on a missing check.

## Maintaining this file

A defect class belongs in `CODING_STANDARDS.md` only when it appeared in a fixed review finding, a fix commit, a codebase-wide cleanup, or a solution record, and no linter, type check, or CI gate already covers it. State each rule as a durable condition without naming volatile numbers or symbols, grouped by area. Retire a rule once an automated check enforces it or the guarded surface is removed.

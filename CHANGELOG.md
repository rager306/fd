# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog 2.0.0](https://keepachangelog.com/en/2.0.0/),
and this project adheres to [Semantic Versioning 2.0.0](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Security

- Hidden raw TEI (`30080`) and Valkey (`6379`) host ports by default in Compose so only cached `fd_api` is published on `127.0.0.1:8000`; raw host access now requires the opt-in `docker-compose.debug.yaml` local-only overlay.
- Aligned the Go module, CI toolchain (`api/go.mod`, `tests/integration/go.mod`), and both Docker builders (`api/Dockerfile`, `api/Dockerfile.tests`) to Go `1.27.5` (`golang:1.27.5-alpine`), and upgraded indirect `golang.org/x/net` to `v0.64.0`, to remediate `GO-2026-7049`, `GO-2026-7051`, and `GO-2026-7052`.
- Perf validation script now sends `Authorization: Bearer $FD_API_KEY` from the environment when set (protected routes fail closed without it), and the model A/B candidate compose file now binds `127.0.0.1:30081` instead of `0.0.0.0`.
- Bounded raw `POST /v1/files` request bodies before gzip decoding (`http.MaxBytesReader` with the same multipart overhead allowance as multipart uploads) and classified `*http.MaxBytesError` as `413 payload_too_large` on raw upload and vector ingest paths; corrupt gzip remains `400 invalid_json`.
- Validated inbound `X-Request-Id` values (1–128 safe ASCII bytes with UUIDv4 fallback when invalid), attached the chosen ID to the request context, forwarded it to TEI `/embeddings` calls when present, and added `request_id` to recovery panic logs.

### Added

- Added the native Go GPU burst CLI (`api/cmd/fd-burst`, pure Go stdlib, zero new Go dependencies) with `http` and `colab` providers and a `make fd-burst` build target:
  - **Streaming and parity:** O(1)-RAM `/misses` spooling with bounded transient retries and sanitized errors, canary-first embedding, gzipped NDJSON chunked ingest, `409`-completed recovery, final `status == "completed"` / `remaining_misses == 0` verification, and typed `422 parity_mismatch` surfacing.
  - **Colab safety gates:** fail-closed exact `public_normative_only` classification, GPU validation (`L4`/`T4`/`A100` or `auto` with `L4`→`T4` fallback), explicit ADC via `--colab-adc-path`/`FD_COLAB_ADC_PATH` with no host-specific defaults, exclusive host `flock`, pre/post `colab --auth=adc usage` parsing (`Active assignments`, balance, CU budget via `--max-cu`), `--min-misses` VM skip, deferred `colab stop` on error or cancellation, ADC injected only into `colab` subprocesses, and a remote script that disables TF32, uses the fast tokenizer, and preserves exact input text bytes.
  - **Docs and config:** `AGENTS.md` now treats checked-out code, tests, and live config as authoritative over stale notes; `.compound-engineering/config.yaml` sets `auto_babysit: false`; `Makefile` adds `fd-burst`; README and `tools/burst/README.md` document the native CLI while retaining the Python worker as legacy.
- Added opt-in persistent OpenAI-compatible Batch API (`FD_BATCH_ENABLED=true`, default `false`) with zero new Go dependencies (`api/batch`, `api/handlers/batches.go`):
  - **File & Batch endpoints (`/v1/files`, `/v1/batches`):** streaming JSONL upload (OpenAI `multipart/form-data` or raw/gzip stream up to `FD_BATCH_MAX_FILE_BYTES`, default `200 MiB`, `50,000` requests), atomic POSIX disk Claim-Check storage (`batch_data:/var/lib/fd/batches`, writable by `USER 65532:65532` in `FROM scratch`), 7-state OpenAI lifecycle (`validating` → `in_progress` → `completed`/`failed`/`expired`/`cancelling`/`cancelled`), canonical L1/Valkey L2 cache deduplication with `fd_estimate` and instant completion on 100% cache hit, active-batch file deletion protection (`409 conflict`), and TTL garbage collection (`FD_BATCH_RETENTION`, default `24h`).
  - **Idle-aware local CPU worker:** processes local/auto batches in adaptive TEI chunks (`max_batch_requests`), yields with jitter whenever live `/v1/embeddings` traffic is in flight (`InFlightCount() > 0`), persists per-chunk vector checkpoints to a crash-safe WAL (resuming across restarts without re-embedding), and backfills Valkey L2 as chunks finish.
  - **Vendor-agnostic GPU burst plane (`/v1/batches/:id/misses`, `/v1/batches/:id/ingest`, `tools/burst/fd_burst.py`):** exports 32 deterministic Russian/legal golden canary texts plus uncached unique misses as NDJSON and enforces a **Golden-Vector Parity Gate** (`min_cosine >= 0.9995`, `max_l2_diff <= 0.002`, rejecting drifted external models with `422 parity_mismatch`) before backfilling Valkey or materializing `output_file_id`; supports partial chunked gzipped ingests for preemption resilience.
  - **Observability & contract parity:** wired `fd_batch_jobs_total`, `fd_batch_active_jobs`, `fd_batch_chunks_total`, `fd_batch_cache_saved_total`, and `fd_batch_parity_checks_total` in `/metrics`, updated OpenAPI 3.1 (`api/openapi/openapi.json`) and `GET /help` with full route/auth parity tests, and added offline unit tests in `tools/burst/test_fd_burst.py`.
- Added `GET /v1/files` pagination: optional `limit` in `1..100` (default `20`), invalid values return `400 invalid_json` with `param="limit"`, an optional `purpose` filter is applied before `limit`, and responses include `object`, `data`, `limit`, `has_more`, and `first_id`/`last_id` when matching files exist.
- Added TEI `GET /info` capability discovery (`api/embed/tei.go`), live batch/timeout guidance in `GET /health` (`runtime.max_batch_requests`, `max_client_batch_size`, `max_batch_tokens`, `recommended_batch_size`, `upstream_timeout_seconds`) and `GET /help`, adaptive TEI sub-batching (`FD_TEI_SUB_BATCH_SIZE`, default `0` = auto from TEI `max_batch_requests`; `FD_TEI_TIMEOUT`, default `30s`) across `/v1/embeddings`, `/v1/batch`, `/embeddings/batch`, and `/v1/queue`, and canonical `504 request_timeout` (`Retry-After: 5`) responses on upstream timeouts instead of `500 internal_error` (Closes #560).
- Added externalized TEI retry and circuit-breaker configuration (`FD_TEI_RETRY_ATTEMPTS` default `3`, `FD_TEI_RETRY_BACKOFF` `10ms`, `FD_TEI_CIRCUIT_THRESHOLD` `3`, `FD_TEI_CIRCUIT_COOLDOWN` `5s`); invalid, malformed, or non-positive configured values fail startup, while unset keys use the defaults.
- Added `FD_BATCH_MAX_INGEST_BYTES` for the persistent batch ingest stream ceiling (unset/empty derives `max(4 * FD_BATCH_MAX_FILE_BYTES, 512 MiB)` when the file limit is `>=128 MiB`, otherwise `max(4 * FD_BATCH_MAX_FILE_BYTES, 64 KiB)`; oversized streams return `413 payload_too_large`) and exposed the resolved ceiling as `/help` `limits.batch_max_ingest_bytes` when batch is enabled.
- Added opt-in live integration smoke tests (`tests/integration/optin_test.go`) for queue, persistent batch, and coalescing that read `/help` feature flags and skip disabled capabilities.

### Fixed

- Aligned lifecycle warmup attempts (startup, recovery, and manual `POST /warmup`) with `FD_TEI_TIMEOUT` (minimum `5s`) instead of a fixed 5s timeout, preventing the API from staying degraded when CPU TEI first inference exceeds 5s.
- Unified boolean environment parsing for `FD_RATE_LIMIT_ENABLED`, `FD_TRACES_ENABLED`, and Valkey no-expire/fast-path flags behind `envutil.ParseBool` / `envutil.BoolOrDefault`: `1`, `true`, `yes`, `on`, `y`, `t` enable; `0`, `false`, `no`, `off`, `n`, `f` disable; invalid feature flags preserve their default and invalid Valkey flags still fail startup.
- `GET /info` now reports live `RuntimeHealth`/TEI capabilities instead of fixed defaults: `max_input_length_tokens` follows TEI `max_input_length` (8192 fallback), `max_batch_size` follows the live client/recommended batch bound (32 fallback), optional `device` follows live metadata (`cpu` fallback), and startup wiring passes the live runtime provider. `GET /help` now reports `runtime.max_input_tokens` from live config and, when batch is enabled, normalized batch file/storage/request/local-auto limits in both JSON and text guides.
- Batch storage quota now charges exact batch metadata JSON bytes across save, update, reload, expiry, and validating-batch cleanup, so metadata growth is rejected before writes with `413 payload_too_large`; quota-accounted unlink paths (`DeleteFile`, validating-batch cleanup, vector WAL removal, expired-file sweep) fail closed by preserving state and byte accounting when removal fails, and failed metadata persistence no longer leaves phantom validating batches or removes WALs before terminal state is durable.
- Fenced tiered cache invalidation: `/v1/cache/delete` and `/v1/cache/flush` now advance an invalidation epoch under an exclusive barrier, so concurrent `Set`/`SetMany` writes, L2-hit backfills, and in-flight `GetOrLoad` loader results cannot repopulate L1 or L2 after invalidation completes. Newly armed L2 Valkey read/write cooldowns emit `cache_l2_cooldown_armed` WARN logs and feed `fd_cache_l2_cooldown_total{scope}` and `fd_cache_l2_cooldown_active{scope}` metrics.
- Corrected batch ingest accounting so `vectors_ingested` and `fd_estimate.ingested_vectors` count only WAL records actually appended, and persist that increment independently of completion success (retries no longer overcount or undercount after cancellation). Manager shutdown and caller cancellation during output materialization now preserve in-progress batch state and WAL instead of failing the batch or deleting the WAL.
- Aligned synchronous input-length validation with batch file validation: `/v1/embeddings`, `/v1/queue`, `/embeddings/batch`, and `/v1/batch` now count Unicode code points (runes) rather than UTF-8 bytes for char limits, so equal-length Cyrillic inputs are accepted consistently; canary parity reference computation no longer holds a mutex across TEI calls and coalesces concurrent ingests keyed by `MODEL_ID`.
- Aligned queue shutdown wait with the configured TEI timeout budget and propagated caller cancellation through coalescer flushes: canceling all callers cancels the downstream TEI call, canceling one caller leaves siblings untouched, and single-caller batches preserve caller context values such as request IDs.
- Silenced repeated `fd_tei` `WARN` logs on every cache miss when TEI runs from a local snapshot path (`served_model_name` / `model_id` differs from `MODEL_ID`) by omitting the `model` field in outbound TEI `/embeddings` requests once `/info` discovers a mismatched served name, without exposing local filesystem paths in `TEIInfo` or `/health`.
- Added public `GET /help` self-describing API guide (`api/handlers/help.go`, OpenAPI 3.1 `HelpResponse`, route/auth parity test in `api/openapi_parity_test.go`) returning structured JSON by default or a terminal-friendly plain-text manual via `?format=text` / `Accept: text/plain` (`Vary: Accept`), with live readiness/feature flags, constant-sourced limits, grouped endpoint catalog, headers, error codes, and secret-free `curl` quick-start snippets.
- Added root `Makefile` with single-command local CI gate (`make check` running `fmt`, `vet`, `vet-integration`, `lint`, `test`, `test-python`, and `vuln` with `-tags=go_json`, plus `test-full`, `bench`, and `docker-build`) and aligned `AGENTS.md` with GitNexus and `make check`.
- Added in-binary `-healthcheck` (and `-healthcheck-url`) CLI mode in `api/main.go` with bounded 2s timeout, proxy-free transport, no-redirect client, and IPv4/IPv6 `PORT`/`BIND_HOST` resolution.
- Bounded `batch.Manager.Close` with a 5s default shutdown wait; on timeout it logs a WARN and returns a wrapped timeout error instead of blocking indefinitely.

### Changed

- Compose now explicitly passes every `.env.example` tuning key through the `api` environment with matching defaults (including `FD_COALESCE_ENABLED` default `true`, `FD_COALESCE_WINDOW_MS` `5ms`, `FD_TEI_TIMEOUT` `120s`, `FD_TEI_SUB_BATCH_SIZE` `0`, the TEI retry/circuit keys, and `FD_BATCH_MAX_INGEST_BYTES` empty so the binary derives), while `FD_API_KEY` stays `env_file`-only and the binary default for `FD_COALESCE_ENABLED` remains `false`; added `api/compose_parity_test.go` to enforce `.env.example`/override parity.
- Enriched `GET /v1/traces` decision context with route templates, cache outcome, canonical error codes, input counts, and per-request TEI attempt/duration totals (including shared coalesced batches distributed to unique callers without copying foreign request IDs); added persistent batch storage usage/quota gauges (`fd_batch_storage_used_bytes`, `fd_batch_storage_quota_bytes`); and corrected the queue response warning event to report an undelivered response instead of a closed channel.
- Reduced external batch ingest decode/replay churn (`api/batch/ingest.go`, `parity.go`, `store.go`): miss vectors are validated in reusable scratch buffers without allocating discarded float slices or scanner/JSON line copies, the spool is scanned without JSON struct allocation, and replay preflight caches WAL-present digests so retries avoid repeated WAL/base64 decoding. Added `BenchmarkDecodeIngestToSpool` and `BenchmarkReplayIngestSpool`; decode dropped from ~1.82k to ~0.57k allocs/op and ~6.58 MB to ~1.31 MB/op, replay from ~1.98k to ~1.16k allocs/op and ~6.65 MB to ~3.89 MB/op.
- Aligned `golangci-lint` pin to `v2.16.0` across `Makefile`, `.github/workflows/go-quality.yml`, `CONTRIBUTING.md`, `README.md`, and `.github/pull_request_template.md` (and `govulncheck` to `v1.10.0` in `CONTRIBUTING.md`), aligned the Go toolchain across `api/go.mod`, `tests/integration/go.mod`, CI (`go-version-file`), and both Docker builders (`golang:1.27.5-alpine`) to Go `1.27.5`, and added `make toolchain-check` (included in `make check`) to enforce `Dockerfile == go.mod` and CI tool pin parity.
- Hardened batch list and option contracts: `GET /v1/batches` now rejects invalid `limit` values outside `1..100` with `400 invalid_json` instead of silently defaulting/clamping and returns the effective `limit`; `fd_options.output_ttl_seconds` rejects negative values or values above 30 days with `400` instead of silently clamping, while omitted/zero values keep configured retention and `expires_at` exposes the effective TTL.
- Corrected contract documentation to match behavior: removed the unreachable `finalizing`/`finalizing_at` batch lifecycle description in favor of the 7-state lifecycle, documented `GET /v1/files` pagination, and aligned prompt-token accounting across `/v1/embeddings`, queue, and batch paths.
- Unified prompt-token accounting: `usage.prompt_tokens` (including queue and persistent batch usage) is estimated as the sum of Unicode code points across all input texts divided by 4 (minimum 1), identical across `/v1/embeddings`, queue, and batch paths, and is not an exact model tokenizer count.
- Standardized persistent-batch structured logs around canonical events: `event=batch_transition` with `batch_id`/`from_status`/`to_status`/`error_code`/`error`, `event=batch_parity`, and `event=batch_wal_rollback`; failed background batches emit a terminal WARN transition, and parity/WAL-rollback paths are logged.
- Reclaims terminal and expired batch metadata after the retention grace window and recomputes persisted storage-usage accounting exactly on restart so recovered usage and quota accounting match on-disk metadata.
- Narrowed the handlers' `EmbeddingCache` interface to the canonical `embedkit.Cache` surface (`GetManyIfPresent`/`SetMany`), removing legacy `GetOrLoad` from the handler contract.
- Completed `docs/same-host-embedding-service-contract.md` §1 to cover all 27 OpenAPI paths / 31 operations with a contract-vs-OpenAPI parity test in `api/openapi_parity_test.go`, retired stale `docs/fd-v2.md` §1.1–§1.6 404 probe tables and `cuda:0` examples while keeping Section 3 intact for code references.
- Hardened embedding and batch availability, durability, and resource bounds: `TEIClient` now uses a single-probe half-open circuit breaker after cooldown; local batch drains rely on TEI's single retry layer instead of nesting retries; batch atomic file/metadata renames fsync their parent directory; per-batch locks are reference-counted and pruned; batch validation failures expose additive `total_errors`/`truncated` metadata; and the default Valkey L2 namespace hashes the active `MODEL_ID` unless `EMBEDDING_MODEL_ID` overrides it.
- Unified cache-aside embedding orchestration across HTTP handlers, async queue, and local batch drains behind the shared `api/internal/embedkit` runner, with opt-in `DiscardVectors` per-chunk memory bound, post-readiness TEI chunk-size resolution, and documented invariants in `docs/solutions/architecture-patterns/shared-embedding-runner-invariants.md`.
- Bounded `/v1/batches/:id/ingest` memory and disk: validated JSONL records now spool to a temporary file whose bytes are atomically reserved against the global storage quota and replay into the checkpoint WAL and tiered cache in fixed 128-vector windows (`api/batch/ingest.go`); an over-quota stream is rejected while spooling (before any WAL or cache write), the spool is deleted and its reservation released after replay (before output materialization), a failed replay window rolls the WAL back to its pre-replay size, and batch estimation/finalization page the cached-digest lookup. Ingest canonicalizes base64 digests (stripping ignored CR/LF and normalizing padding bits), rejects conflicting duplicate digests including canaries and cross-chunk retries with `400 invalid_json`, maps `flate.CorruptInputError` to `400 invalid_json`, and makes WAL digest scans non-blocking (`Store.LoadVectorDigests` releases `Store.mu` after open). File uploads reserve quota incrementally while streaming (`SaveFile`), `finalizeCancelled`/`failBatch` guard terminal states, `appendLocalCheckpoint` re-checks `canContinueLocalBatch` under the per-batch lock so an ingest rollback cannot truncate a concurrently appended chunk, and `tools/burst/fd_burst.py` validates OpenAI index permutations, recovers from `409`-completed retries, and sanitizes upstream error reporting.
- Hardened persistent Batch API and GPU burst CLI for 500K+ scale under a `1G` container RAM cap (`api/batch`, `api/handlers/batches.go`, `api/main.go`, `tools/burst/fd_burst.py`):
  - Replaced full in-memory vector maps (`map[string][]float32`) across `CreateBatch`, `ExportMisses`, `IngestVectors`, and `runLocalBatch` with digest-only progress tracking (`Store.LoadVectorDigests`) plus an O(1)-RAM lazy WAL byte-offset reader (`Store.OpenVectorWALReader`) and bounded 128-digest batched output materialization (`MaterializeOutputBatched`).
  - Added global disk quota enforcement (`FD_BATCH_MAX_STORAGE_BYTES`, default `2 GiB`, `Store.UsedStorageBytes`, `ErrStorageQuotaExceeded` → `413 payload_too_large`) across file uploads and vector WAL appends with immediate reclamation on file delete, WAL cleanup, and TTL GC.
  - Upgraded `tools/burst/fd_burst.py` to spool `/misses` lazily to an auto-deleted temp file (O(1) Python RAM, closing the `/misses` socket before GPU work), retry transient `429/502/503/504`/transport errors on `/misses`, and require `status == "completed"` (`remaining_misses == 0`) before exiting `0`.
- Synced consumer contracts (`docs/same-host-embedding-service-contract.md`, `docs/fd-v2.md`) and OpenAPI 3.1 (`api/openapi/openapi.json` + `TestOpenAPIBatchRoutesDocumentServerAndConflictErrors`) to cover `/help`, persistent `/v1/files*` & `/v1/batches*`, `409`/`422`/`500` error responses, and `DELETE` CORS; wired offline Python unit tests (`tools/burst`, `tools/model_ab`) into `Makefile` (`make test-python` / `make check`) and `.github/workflows/go-quality.yml`; and unignored `.compound-engineering/artifacts/explainers/` in `.gitignore` for longitudinal audit tracking.
- **Zero-allocation stack base64 encoding, batched L2-to-L1 backfill, OpenAPI/CI parity, and expanded live E2E.**
  - `embed.EncodeEmbedding` now encodes `<=1024`-d float32 vectors through stack-allocated raw/base64 buffers instead of allocating intermediate byte slices, cutting per-vector allocations from `3 → 1` (`-62.5%` bytes/op).
  - `TieredCache.backfillFromL2` now populates L1 in one batched `LocalCache.SetMany` call instead of per-key `Set` loops, and `getSingleIfPresent` uses `ValkeyCache.getByDigest` (`GET`) instead of a single-key `MGET`.
  - A/B/B2 Go benchmarks (`-tags=go_json -benchmem -benchtime=500ms -count=6`, Go `1.26.11`, AMD EPYC 14-core):
    - `BenchmarkEncodeEmbeddingBase64_1024`: `31.0 µs/op` → `12.8 / 12.4 µs/op` (~2.4–2.5× faster; `16,384 → 6,144 B/op` [-62.5%], `3 → 1 alloc/op`).
    - `BenchmarkEncodeEmbeddingBase64_512`: `15.7 µs/op` → `6.4 / 10.7 µs/op` (~1.5–2.4× faster; `8,192 → 3,072 B/op` [-62.5%], `3 → 1 alloc/op`).
    - `BenchmarkTieredCacheGetSingleL2Hit`: `20,513 → 15,154 B/op` (-26.1%), `36 → 29 allocs/op` (-19.4%).
    - `BenchmarkTieredCacheBackfillFromL2_64`: `4.10 ms/op` (`3.11–5.42 ms`) → `2.92 / 2.90 ms/op` (loopback TCP variance overlaps at tails; batched `LocalCache.SetMany` uses stack-backed slices for `<=128` hits with zero extra heap allocations).
  - Tightened `api/openapi/openapi.json` with enforced request bounds (`user` `maxLength: 256`, batch/cache-delete item limits) and typed `HealthResponse`/`RuntimeHealth`/`HealthDependencies`/`DependencyStatus` schemas; cleaned dead `CACHE_PREFIX` and synced runtime knobs in `.env.example` and `README.md`; added `gofmt` check, pinned `govulncheck@v1.10.0`, and `tests/integration` vet+compile checks to `Makefile` and `.github/workflows/go-quality.yml`.
  - Expanded `tests/integration/api_test.go` and `tools/verify_fd_v2_contract.py` (`--out` opt-in so committed M041 report stays clean; 47 checks) to verify `dependencies.tei`/`valkey`, `OPTIONS` standard headers, ETag `304`, `user > 256` `413`, and `/v1/traces` probe filtering.
- **32-shard `LocalCache` with batched `GetMany`/`SetMany` and O(1) `RateLimiter` LRU.**
  - Sharded `cache.LocalCache` across 32 cache-line-padded LRU shards keyed by digest byte 0 (collapsing to 1 shard for small budgets `<1024` entries or `<1 MiB` to preserve exact LRU semantics), stored `evictionObserver` atomically, added zero-allocation stack-grouped `GetMany`/`getManyInto` and batched `SetMany` with per-entry `jitteredTTL` computed outside shard locks, and swept expired entries one shard at a time instead of under one global lock.
  - Replaced `O(N)` full-map scans in `middleware.RateLimiter` with a `container/list` `O(1)` LRU (`MoveToFront` on every hit, `O(expired)` tail prune, `O(1)` oldest eviction), clamped negative clock steps, and fixed `UserRateLimit(enabled, 0)` to fall back to `defaultUserRateLimitRPM` (`1000`).
  - A/B/B2 Go benchmarks (`-tags=go_json -benchmem -benchtime=500ms -count=6`, Go `1.26.11`, AMD EPYC 14-core):
    - `BenchmarkRateLimiterChurn10K`: `755.0 µs/op` (`705–806 µs`) → `0.75 µs/op` / `0.73 µs/op` (~1,000× faster; `32 → 96 B/op`, `1 → 2 allocs/op`).
    - `BenchmarkLocalCacheGetSetParallel`: `394.8 ns/op` (`364–463 ns`) → `197.2 ns/op` / `237.1 ns/op` (~1.7–2.0× faster; `0 B/op`, `0 allocs/op`).
    - `BenchmarkTieredCacheGetManyIfPresent_L1HitShort`: `156.7 µs/op` (`87–298 µs`) → `64.1 µs/op` / `85.5 µs/op` (~1.8–2.4× faster; `24,576 B/op`, `11 allocs/op`).
    - `BenchmarkTieredCacheGetManyIfPresentParallel`: `57.2 µs/op` (`47–69 µs`) → `20.3 µs/op` / `48.9 µs/op` (`12,864 B/op`, `11 allocs/op`).
    - Single-thread `BenchmarkLocalCacheGetHit`: `125.8 ns/op` → `129.8 / 132.8 ns/op` (within noise; `0 B/op`, `0 allocs/op`); `BenchmarkLocalCacheSet`: `172.8 ns/op` → `192.1 / 197.8 ns/op` (+~20 ns for shard dispatch; `0 B/op`, `0 allocs/op`).
    - `BenchmarkTieredCacheGetManyIfPresent_L1HitLegalArticle8KB` (`260.0 → 230.0 / 244.2 µs/op`, `6,412 B/op`, `10 allocs/op`) and `BenchmarkBatchOrchestration_PartialHit128` (`416.8 → 268.0 / 464.5 µs/op`, `179.8 KB/op`, `66 allocs/op`) stayed within or improved over baseline with zero extra allocations.
- Hardened `api/Dockerfile` to a shell-less non-root `FROM scratch` runtime image (`USER 65532:65532` with CA certificates, `HEALTHCHECK CMD ["/api", "-healthcheck"]`, `12.6 MB` vs `71.8 MB`), switched `docker-compose.yaml` `api` healthcheck to `["CMD", "/api", "-healthcheck"]` (preserving `127.0.0.1` loopback port bindings), and updated `.env` secret-loading instructions in `tools/verify_fd_v2_contract.py` and `CONTRIBUTING.md`.
- Cleaned up residual Valkey/auth naming (`api/cache/valkey_binary_test.go`, removed empty `api/handlers/constants.go`, renamed `publicMetrics` to `metricsPath`, and corrected middleware ordering comments).
- **Deterministic `/v1/embeddings` ETag streaming and TEI `base64` wire protocol.**
  - `POST /v1/embeddings` now computes a deterministic request-derived SHA-256 ETag from normalized inputs, dimensions, `encoding_format`, model ID, and active cache namespace, short-circuiting matching `If-None-Match` requests with `304 Not Modified` before cache/TEI work and streaming `200 OK` responses directly through `middleware.CacheHeaders` without buffering multi-MB payloads (`CacheHeaders` fallback buffering for `/info` is bounded at 64 KiB).
  - `TEIClient.Embed` now requests `encoding_format: "base64"` from TEI and decodes IEEE-754 little-endian float32 vectors directly from raw JSON tokens into exact-capacity 1024-d slices (~5× faster decode, ~52% fewer allocations on 32×1024 batches) with 16 MiB response / 64 KiB element caps, `NaN`/`±Inf` rejection, and JSON float-array fallback compatibility.

- **Migrated L2 cache stack and symbols from Redis Stack to Valkey 8.1.**
  - Replaced `redis/redis-stack:latest` (`redis` service, `fd_redis` container, `redis_data` volume) with `valkey/valkey:8.1-alpine` (`valkey` service, `fd_valkey` container, `valkey_data` volume, `valkey-server`, `valkey-cli ping`) across `docker-compose.yaml` and `docker-compose.override.yaml` (keeping `127.0.0.1:6379:6379` loopback binding).
  - Renamed L2 Go symbols and files (`api/cache/valkey.go`, `ValkeyCache`, `ValkeyCacheOptionsFromEnv`, `ValkeySizeRefresher`, `TieredCache.ValkeySize`, `Metrics.SetValkeyCacheSizeObserver`, `DependencyChecks.Valkey`, and `/health` JSON `dependencies.valkey`) while continuing to speak RESP via `github.com/redis/go-redis/v9` with zero `go.mod`/`go.sum` changes.
  - Switched primary L2 environment variables to `VALKEY_HOST` (default `valkey:6379`), `VALKEY_POOL_SIZE`, `VALKEY_CACHE_TTL`, `VALKEY_CACHE_NO_EXPIRE`, `VALKEY_CACHE_KEY_FASTPATH`, and Compose `VALKEY_MAXMEMORY`/`VALKEY_MAXMEMORY_POLICY`/`VALKEY_RDB_SAVE`/`VALKEY_AOF_ENABLED` while preserving automatic fallback to legacy `REDIS_*` names when the corresponding `VALKEY_*` variable is unset. **Upgrade note:** callers inspecting `/health` `dependencies.redis` should update to `dependencies.valkey`, and operators who want to keep cached entries across the Compose volume rename (`redis_data` → `valkey_data`) can migrate the volume or allow cold refill.

- **Async L2 cache size metrics, `UNLINK` flush, concurrent `/health` probes, `165s` `WriteTimeout`, `-tags=go_json`, and Compose hardening.**
  - Replaced synchronous scrape-time Redis `SCAN` in `/metrics` with a single-goroutine background `cache.RedisSizeRefresher` (immediate async startup scan, 30s interval, 5s per-scan timeout, flush-epoch guard discarding stale pre-flush scans, and warning/retention on errors), and switched `RedisCache.FlushNamespace` from blocking `DEL` to non-blocking `UNLINK`.
  - `/health` and `/v1/healthcheck` now run TEI and Redis reachability probes concurrently under the shared 750ms budget and drain up to 64 KiB of the TEI `/health` response body before closing for HTTP keep-alive reuse.
  - Raised default `FD_HTTP_WRITE_TIMEOUT` from `75s` to `165s` (35s read + 120s batch handler budget + 10s response margin) so `/embeddings/batch` and `/v1/batch` calls are not cut off at 75s while `/v1/embeddings` keeps its 30s deadline. **Upgrade note:** existing `.env` files pinning `FD_HTTP_WRITE_TIMEOUT=75s` should be updated to `165s` (or unset) to avoid premature 75s batch cutoffs.
  - Derived `fd_model_loaded` from lifecycle readiness state at `/metrics` scrape time (reporting `1` immediately after warmup without waiting for an embedding request) and extended `fd_batch_size` histogram buckets through `128` (`1, 10, 32, 64, 128`).
  - Enabled `-tags=go_json` across `api/Dockerfile` and `.github/workflows/go-quality.yml` (`go test`, `go vet`, `golangci-lint --build-tags=go_json`, `govulncheck`) using Gin's already-locked `github.com/goccy/go-json` dependency with zero `go.mod`/`go.sum` changes.
  - Bound Compose `tei` to loopback (`127.0.0.1:30080:80`) and removed the unused `./api:/app` bind mount from the `api` service in `docker-compose.yaml`.

- **Cache-aware async queue worker, readiness gating, shared rate limiting, and queue metrics.**
  - When `FD_QUEUE_ENABLED=true`, the async queue worker now checks the shared
    canonical 1024-d L1/L2 cache before calling TEI, completes 100%-cache-hit
    items immediately before TEI chunk 0, caps each drain cycle at 128 texts
    alongside `FD_QUEUE_BATCH_MAX_SIZE` using a single-slot carryover, sends
    remaining unique misses in length-sorted `<=32`-text TEI chunks with
    per-chunk pipelined cache backfill, and isolates non-context chunk errors
    to only the items referencing that chunk (failing all remaining uncompleted
    items and carry on shutdown/context cancellation).
  - `POST /v1/queue` now enforces readiness and shutdown gating
    (`middleware.LifecycleGate`, returning `503 model_not_loaded` / `503 shutting_down`
    without applying synchronous `FD_MAX_IN_FLIGHT` limits) while keeping
    `GET /v1/queue/:id` ungated for polling during shutdown.
  - `POST /v1/embeddings` and `POST /v1/queue` now share a single `UserRateLimit`
    bucket instance; removed dead `UserRateLimitFromEnv()` middleware from
    `/v1/batch` and `/embeddings/batch` (which have no `user` field and remain
    governed by per-IP rate limiting).
  - Wired all five registered `fd_queue_*` Prometheus metrics (`fd_queue_depth`
    sampled at scrape time, `fd_queue_drain_total`, `fd_queue_submit_total`,
    `fd_queue_batch_size`, and `fd_queue_process_duration_seconds`) and removed
    unused per-item `Item.Response` channel allocations on the production HTTP
    submit path.

- **Canonical 1024-d L1/L2 caching and whole-request batch orchestration.**
  - `LocalCache` now keys entries by fixed `[32]byte` SHA-256 digests mapped to
    immutable exact-capacity `1024`-d `[]float32` vectors (`4,128` payload bytes
    per entry instead of raw text keys + binary blobs), eliminating raw-text
    retention and per-hit binary decoding. Both `dimensions: 512` and
    `dimensions: 1024` requests share canonical 1024-d entries in L1 and L2
    (`:d1024`), and `POST /v1/cache/delete` evicts canonical L1 plus both
    `:d1024` and legacy `:d512` Redis keys regardless of requested dimensions
    (`REDIS_CACHE_NO_EXPIRE=true` deployments upgrading from earlier caches
    should flush the namespace once to reclaim unreferenced legacy `:d512`
    keys).
  - `/v1/embeddings`, `/embeddings/batch`, and flattened `/v1/batch` groups now
    share a single whole-request cache peek (`TieredCache.GetManyIfPresent`
    with pre-lookup digest deduplication, bounded `<=128`-key Redis `MGET`
    chunking with fail-fast partial hits, and a 5s L2 transport-error cooldown),
    stably sort unique misses by byte length into `<=32`-text TEI chunks, and
    backfill each completed chunk with one pipelined Redis `SET` batch.
  - `EmbeddingsRequest.UnmarshalJSON` dispatches on the first non-whitespace
    JSON byte (`"` vs `[`) while keeping `null`/absent validation and Go
    1.26/1.27 type-error envelopes consistent.
  - A/B/A Go benchmarks (`-count=6`, `golang:1.27.4`, AMD EPYC; all deltas
    wider than A/A control spread):
    - `BenchmarkTieredCacheGetManyIfPresent_L1HitShort` (128 short texts):
      `995–1,366 µs/op → 105 µs/op` (~10× faster), `543,331 → 24,576 B/op`
      (-95.5%), `262 → 11 allocs/op` (-95.8%).
    - `BenchmarkTieredCacheGetManyIfPresent_L1HitLegalArticle8KB` (32 × 8 KiB):
      `744–761 µs/op → 256 µs/op` (~2.9× faster), `437,342 → 6,412 B/op`
      (-98.5%), `70 → 10 allocs/op` (-85.7%), `12,296 → 4,128` resident B/entry
      (-66.4%).
    - `BenchmarkLocalCacheGetHit` / `BenchmarkLocalCacheSet`: `0 B/op`, `0 allocs/op`,
      within A/A control spread (`141 ns/op` vs `131–141 ns/op`, `186 ns/op` vs
      `187–200 ns/op`).
    - `BenchmarkBatchOrchestration_PartialHit128`: `616–875 µs/op → 408 µs/op`
      (-34% to -53%), `265,089 → 182,261 B/op` (-31.2%), `153 → 74 allocs/op`
      (-51.6%); lookups `4 → 1`, TEI calls `4 → 1`, cache writes `28 → 1`,
      embedded texts `28 → 18`.
    - `BenchmarkV1Batch_PartialHit20x4`: `8.23–14.97 ms/op → 6.20 ms/op`,
      `601–605 KB → 521 KB/op` (-13.5%), `456 → 274 allocs/op` (-39.9%);
      lookups `20 → 1`, TEI calls `20 → 1`, cache writes `30 → 1`.
    - `BenchmarkEmbeddingsRequestUnmarshalSingle`: `4.28–5.06 µs/op → 3.55 µs/op`,
      `464 → 240 B/op` (-48.3%), `7 → 4 allocs/op` (-42.9%); array decode
      unchanged at `336 B/op`, `6 allocs/op`.

- **CI race detector enabled.** `.github/workflows/go-quality.yml` now runs
  `go test ./... -short -race -count=1`.

- **Go security update.** Raise the module and CI toolchain minimum to Go 1.26.11
  and both Docker builders to Go 1.27.4 to include the net/http fix for
  GO-2026-6859.

- **Async queue retention is bounded.** Pending and retained results reserve
  vector payload and entry capacity. When either limit is reached, submissions
  return `503` with `Retry-After`; accepted results are not evicted early.
  Failed-result error text is capped at 1024 bytes. The limits are configurable
  and do not cap process RSS; see the queue section of the README.

### Fixed

- Fixed `handleEmbeddingsBindError` misclassifying non-`input` JSON type mismatches (`dimensions`, `encoding_format`, `priority`, `user`, `model`) and non-object JSON roots (`[]`) as `input_required`, and normalized `*json.UnmarshalTypeError` across `/embeddings/batch`, `/v1/batch`, and `/v1/cache/delete` so Go struct names never leak in error envelopes.
- Replaced the cache-hit latency unit-test timing threshold (previously asserting `< 5ms`) with a benchmark, removing wall-clock flakiness from CI while retaining performance coverage.
- Fixed asymmetric `strings.TrimSpace` in `POST /v1/cache/delete` (preserving exact whitespace for single-string keys like array inputs) and capped delete arrays at `MaxEmbeddingsBatchSize` (`128`, returning `413 batch_too_large`).
- Trimmed trailing `/` in `embed.NewTEIClient`, ordered `middleware.HeadersMiddleware` before `CORSFromEnv()` so `204` `OPTIONS` preflight responses carry `Server`, `X-Request-Id`, and `X-Content-Type-Options: nosniff`, added `envutil.MillisDurationOrDefault` so `FD_COALESCE_WINDOW_MS` and `FD_QUEUE_BATCH_WINDOW_MS` accept bare integer milliseconds (`"10"`) as well as Go durations (`"10ms"`), and removed unused `queue.Item.SubmitCtx`.
- Fixed `lifecycle.State.WaitDrain` goroutine leak on timeout/`timeout <= 0` and `sync.WaitGroup` Add/Wait race by tracking in-flight requests with a mutex-guarded counter and lazy close-on-zero `drainCh` (keeping `InFlightCount()` lock-free), added `WarmupController.Wait(ctx)` with a mutex-guarded `stopped` flag to join warmup goroutines on shutdown, deferred `signal.Stop`, and returned fatal HTTP listener errors from `runServer` so `main()` exits non-zero instead of `0`.
- Fixed `queue.ResultStore` phantom vector byte retention on `StatusFailed` completions (releasing reserved vector bytes down to stored error length on both failure branches), replaced `O(N)` full-map expiry scans with a completion-ordered `O(expired)` FIFO list unlinked inside `removeLocked`, and joined `evictLoop` deterministically in `Close()`.
- Bounded `request.user` to `MaxUserIDChars = 256` bytes (`413 input_too_long`, `param: "user"`) in `api/handlers/embeddings_validation.go`, and hardened `observability.TraceStore` to allocate zero backing slice and take no locks when disabled, exclude probe/metrics/trace paths (`/live`, `/ready`, `/health`, `/v1/healthcheck`, `/metrics`, `/v1/traces`), and UTF-8-safely truncate + clone `RequestID` (`<=128` B) and `Path` (`<=256` B).
- Consolidated `/v1/embeddings` and `/v1/queue` request body-limit (`10 MiB`), JSON bind error mapping (`*http.MaxBytesError`, `*json.UnmarshalTypeError`), and payload validation (`1.2M` total-char cap, batch size, dimensions, encoding format, priority) into `api/handlers/embeddings_validation.go` shared by middleware and standalone handler paths.
- Coordinated startup retry warmup, periodic recovery warmup, and manual `POST /warmup` through a single-flight, shutdown-cancellable `lifecycle.WarmupController` that cancels in-flight warmup immediately on `SIGTERM`/`SIGINT` before HTTP drain and atomically prevents late failures from clobbering a ready state.
- Fixed IPv6 `BIND_HOST` handling in `api/main.go` (`net.JoinHostPort` for both HTTP listener and `-healthcheck` resolution).
- Fixed `CoalescingEmbedder` head-of-line blocking, `Close()` send-on-closed-channel panic, and per-batch timer leaks by switching to an idempotent `closeOnce`/`stopCh`/`runDone` shutdown protocol, bounded asynchronous batch dispatch, in-batch text deduplication, backend count validation, and `fd_coalesce_{batches_total,batch_size,dedup_saved_total}` Prometheus metrics.
- Replaced hand-built OpenAPI 3.1 map assembly with an embedded `api/openapi/openapi.json` document covering all 19 server routes (adding `/embeddings/batch`, `/v1/cache/flush`, `/v1/cache/delete`, `/v1/queue`, and `/v1/queue/{id}`), `200`/`202` on `POST /warmup`, `text/html` on `GET /docs`, `If-None-Match`/`304`, and explicit `"security": []` overrides on the 6 public endpoints, guarded by an automated Gin/auth parity test.
- Bound the `api` service port in `docker-compose.yaml` to loopback (`127.0.0.1:8000:8000`) so all three Compose-published endpoints (`api:8000`, `tei:30080`, `valkey:6379`) stay reachable only from the local host.
- Enforced `middleware.LimitRequestBody()` on `POST /v1/cache/delete` and mapped `*http.MaxBytesError` to `413 payload_too_large` in `CacheHandler.Delete`, closing the body-limit gap on cache invalidation routes.
- Upgraded `github.com/redis/go-redis/v9` from `v9.23.0` to `v9.24.1` and migrated L2 `FlushNamespace` and `Size` scan loops from deprecated `ScanIterator.Next`/`Val` to Go 1.23 native `ScanIterator.Vals(ctx)`.
- Updated `.golangci.yml` to valid `golangci-lint` v2 schema (`linters.exclusions.rules` for `goconst` on `_test.go` and `errorlint` boolean keys, dropping the obsolete `gosec.exclusions` block so `G107`/`G304` remain enforced via per-call `//nolint:gosec`) verified via `golangci-lint config verify`.
- Fixed `api/Dockerfile.tests` (with `api/Dockerfile.tests.dockerignore` so root `*_test.go` files stay in the test context) to run `go test -v -tags=go_json -short -count=1 ./...` directly on `golang:1.27.4-alpine` instead of invoking `go` inside a bare `alpine` runtime stage without the Go toolchain.
- **Strict TEI response validation and error/fill observability.** `TEIClient`
  now rejects wrong vector counts and non-1024 vector dimensions as
  non-retriable `model_mismatch` errors, pre-allocates exact 1024-capacity
  decode slices, drains response bodies capped at 64 KiB before closing, fixes
  the latent `defer` error-metric evaluation bug so `fd_tei_errors_total`
  records failures (including `circuit_open`), and records `fd_tei_batch_fill_ratio`
  once per logical `Embed` call.

## [1.0.3] - 2026-10-25

### Changed

- **Go modules refreshed.** The grouped dependabot bump (#487) was closed by hand
  on 2026-10-22 and no replacement arrived, leaving the module graph behind.
  Direct updates: `prometheus/client_golang` 1.23.2 → 1.25.0, `redis/go-redis/v9`
  9.7.3 → 9.23.0, `testify` 1.11.1 → 1.12.1, `x/sync` 0.23.0 → 0.24.0. Indirect
  updates include `x/crypto` 0.57.0 → 0.58.0, `x/net` 0.60.0 → 0.61.0, `quic-go`
  0.59.1 → 0.64.1 and `protobuf` 1.36.11 → 1.36.12. No source change; every gate
  (tests, race tests, lint, govulncheck) is green on the result.

- **Bot pull request policy is written down.** `CONTRIBUTING.md` now records the
  deduplication runbook (group by change, keep one implementation, close the rest
  with a link and a measurement, always delete the branch) and the rule that a
  micro-optimization needs a benchmark that exists in the repository plus an A/A
  control, because a difference smaller than the control spread is noise.

- **GO-2026-5932 is documented as not applicable.** `SECURITY.md` records that
  `golang.org/x/crypto/openpgp` is never imported — the service reaches only
  `x/crypto/sha3` through `go-playground/validator` — and that the advisory has no
  fixed version, so an upgrade cannot clear it. `govulncheck` exits 0 because the
  path is unreachable; module-granularity scanners may still flag it.

### Removed

- **Stray `v2.0.0` tag and release withdrawn.** The tag had been placed on
  `bc65199` (2026-06-15), which is an *ancestor* of `v1.0.0` (2026-07-03), so
  semver-aware tooling ranked a four-month-old tree above the current release and
  `CHANGELOG.md` never had a 2.0.0 section. The tag and release are gone; their
  published content is preserved in `docs/release-history/v2.0.0-withdrawn.md`.
  The OpenAPI document keeps `info.version: 2.0.0`, which versions the API
  contract, not the service release. Release numbering continues on the 1.0 line.

## [1.0.2] - 2026-10-23

### Fixed

- **ETag matching is allocation-free.** `etagMatches` scans `If-None-Match` with
  `strings.IndexByte` instead of `strings.Split`. Benchmarks on the middleware:
  first-candidate checks dropped from ~148–168 ns/op to ~21–23 ns/op, and no-match
  checks from ~400–464 ns/op to ~242–298 ns/op; both now report 0 allocs/op instead
  of 1 alloc/64 B. Table tests cover quoted, unquoted, weak, empty, comma-only, and
  multi-value headers.

### Changed

- **Test image on Alpine 3.24.** `api/Dockerfile.tests` moved from Alpine 3.20 to
  3.24 (dependabot). The runtime image is unchanged.

## [1.0.1] - 2026-10-21

### Added

- **Repository contributor surface**: `CONTRIBUTING.md` (setup, required gates, PR
  expectations), `SECURITY.md` (supported versions, private vulnerability reporting,
  scope), `CODE_OF_CONDUCT.md` (Contributor Covenant 3.0), issue forms and a pull
  request template under `.github/`, `CODEOWNERS`, `.editorconfig`, `.gitattributes`
  and a weekly `dependabot.yml` for Go modules, workflow actions and container images.
- **Tracked `AGENTS.md`**: the rules for AI coding agents in this repository are now
  versioned instead of local-only. `.gitnexusignore` and the `.gitnexus/` ignore entry
  keep the code-intelligence index consistent for anyone who builds it.

- **Release notes automation**: `cliff.toml` plus a `Release notes` workflow that
  turns the Conventional Commit range of a pushed `v*` tag into the GitHub release
  notes with git-cliff. `CHANGELOG.md` remains the authoritative release history and
  is still written by hand; `CITATION.cff` was added for citation metadata.
- **Model A/B and INT8 parity rig**: `tools/model_ab/` provides a reproducible
  OpenAI-compatible A/B evaluator (`run_ab.py`), a dense ONNX reference-vs-INT8
  S8S8-QDQ parity check (`check_int8_parity.py`), an opt-in TEI candidate compose
  override, and synthetic RU/EN example pairs. It does not change the production
  runtime or the default model.
- **CodeRabbit review configuration**: `.coderabbit.yaml` sets the repository review
  profile, stacked-PR base branches, path filters and instructions, and tools. The
  repository is public with fewer than 10 stars, so reviews are triggered manually
  with `@coderabbitai review`.

### Fixed

- **Toolchain floor raised to Go 1.26.10.** GO-2026-6809 (crypto/x509 trusting
  compromised intermediate certificates) is reachable from this service through
  `queue.NewRequestID` → `crypto/rand` → `x509.Certificate.Verify`, and is fixed in
  Go 1.26.10. `api/go.mod` now declares `go 1.26.10`, and the `Go Quality` workflow
  takes its version from `go-version-file: api/go.mod` instead of resolving `1.26.x`
  inside the job — the runner toolcache had been serving 1.26.9, so CI enforced the
  vulnerability gate with a toolchain older than the code requires.


- **Async queue (`FD_QUEUE_ENABLED`)**: the batch window is now honored (the worker
  waits for `FD_QUEUE_BATCH_WINDOW_MS` instead of flushing as soon as the channel
  looked empty); a TEI response with fewer vectors than inputs fails the whole batch
  instead of completing the tail with nil vectors; the requested `dimensions` are
  applied and reported back instead of a hardcoded `1024`; `encoding_format` is
  honored on the poll response; `usage.prompt_tokens` is populated; the submit route
  runs the same validation as `/v1/embeddings`, so a client error is a 4xx at submit
  time instead of a 500 on poll; and the worker is cancelled on shutdown, so queued
  items are marked failed instead of being killed mid-flight. The README already
  described this behavior.
- **Cross-request coalescing**: a job that would push a batch past TEI's 32-input cap
  now starts the next batch instead of overflowing the current one, and the
  downstream call runs under the coalescer's lifecycle context, so shutdown cancels
  an in-flight batch.
- **Batch cache reads** (`/v1/batch`, `/embeddings/batch`) resolve each chunk with one
  `GetManyIfPresent` call instead of one `GetIfPresent` per text, which turned a
  3200-input request into up to 3200 sequential Redis round trips.


- **`fd_cache_evictions_total` counted nothing.** The counter was registered but
  `ObserveCacheEviction` had no production caller, so it stayed at 0 while the L1
  cache dropped entries on every `FD_CACHE_MAX_SIZE` overflow. `LocalCache` now
  reports each capacity sweep to an eviction observer, `Metrics.ObserveCacheEvictions`
  adds the dropped-entry count, and the metric help states that it counts capacity
  evictions rather than TTL expiry.

### Changed

- **`Go Quality` runs on every pull request.** The workflow no longer filters on
  `api/**`/README paths, so the required `Go tests and lint` check also reports for
  docs, tools, and repository-configuration changes instead of leaving those pull
  requests blocked with a missing check.
- **README restructured** around Quick Start, Architecture, API, Configuration,
  Operations, Troubleshooting, Development, and Performance. The auth quick start,
  public/protected route list, CORS default, request limits, response headers,
  metrics, and performance sources were corrected.

- **HTTP server deadlines**: `ReadTimeout` 35s, `WriteTimeout` 75s, and
  `IdleTimeout` 75s, tunable with `FD_HTTP_READ_TIMEOUT`,
  `FD_HTTP_WRITE_TIMEOUT`, and `FD_HTTP_IDLE_TIMEOUT`. Go starts the write
  deadline after the headers are read, so the write deadline covers the 35s
  read (headers and body) plus the 30s handler budget and a 10s response
  margin; `ReadHeaderTimeout` stays at 10s.
- **`GOMAXPROCS` is no longer overridden** with `runtime.NumCPU()`. The Go
  runtime derives it from the container CPU limit, and startup logs the
  resolved value as `gomaxprocs`.
- **L1 cache is now an exact LRU with a byte budget.** `LocalCache` keeps
  entries in `container/list` recency order, so `Get` promotes a key and
  capacity eviction drops the least recently used entry instead of an arbitrary
  one. Two limits bound it: `FD_CACHE_MAX_SIZE` entries (default raised from
  10000 to 200000) and the new `FD_CACHE_MAX_BYTES` payload budget (default
  512 MiB, accounted as `len(key)+len(value)` per entry — payload bytes, not Go
  heap). Setting either to `0` disables that limit. `NewLocalCacheWithBudget`
  exposes both limits; `NewLocalCache` keeps its signature with the byte budget
  off. The eviction observer still receives the number of entries dropped by
  each capacity sweep.
- **L1 TTL jitter**: `LocalCache.Set` spreads positive TTLs uniformly by ±10%,
  so entries written together do not expire in the same tick. Non-positive TTLs
  are unchanged.
- **Exact `Retry-After` on rate limiting**: the header reports the seconds
  until the next token instead of the fixed 60s window. `X-RateLimit-Reset`
  still reports the time until the bucket is full. Issue #480.

- **Builder images follow the module's toolchain.** `api/Dockerfile` and
  `api/Dockerfile.tests` now use `golang:1.26.10-alpine` instead of the floating
  `golang:1.26-alpine`, and `tests/integration/go.mod` declares `go 1.26.10` like the
  service module. A floating tag can resolve to a patch below the module floor — the
  same drift that let CI enforce the vulnerability gate with Go 1.26.9.


- **CI hardening**: GitHub Actions are pinned by commit SHA with the version in a
  trailing comment (`actions/checkout` v7.0.1, `actions/setup-go` v7.0.0), and a
  `go vet` step runs alongside tests, lint and `govulncheck`.
- **README**: documents cross-request coalescing (`FD_COALESCE_ENABLED`,
  `FD_COALESCE_WINDOW_MS`), the rate-limit knobs (`FD_RATE_LIMIT_IP_RPM`,
  `FD_RATE_LIMIT_USER_RPM`), the cache-control and queue endpoints, the repository
  layout, and the current verified test, lint and vulnerability counts.

- **L2 Redis key fast path (`REDIS_CACHE_KEY_FASTPATH`, default `true`)**:
  `RedisCache.key()` uses string literals for the closed dimensions set
  (1024/512) instead of `strconv.Itoa`, saving one heap allocation per key
  (~4 B). Key format is identical to the generic branch — verified by
  `TestRedisCacheKeyFastPathMatchesGeneric` — so toggling never splits or
  invalidates the cache population. `false` forces the generic branch.
  Wired through `.env`/`.env.example` and `docker-compose.override.yaml`,
  documented in README and the same-host contract.

## [1.0.0] - 2026-07-03

First tagged release. fd is a same-host Go embedding API service for
Russian/legal-domain workloads with OpenAI-compatible endpoints, two-tier
caching, and lifecycle observability.

### Added

- **Lifecycle warmup auto-recovery (M051)**: background goroutine retries
  model warmup after startup-time TEI unreachability. Env-configurable via
  `FD_WARMUP_START_MAX_ATTEMPTS`, `FD_WARMUP_START_BACKOFF_SEC`,
  `FD_WARMUP_RECOVERY_INTERVAL_SEC`, `FD_WARMUP_RECOVERY_ENABLED`.
  Eliminates manual `docker restart fd_api` after compose-restart races.

- **Phase 0 metrics coverage (M052, Issue #9)**: 13 new Prometheus series
  at `/metrics` — cache hit-rate by tier (`fd_cache_hits_total{result,tier}`),
  TEI per-stage latency (`fd_tei_request_duration_seconds`), TEI saturation
  (`fd_tei_requests_in_flight`, `fd_tei_errors_total{reason}`), batch-fill
  ratio, cache occupancy (`fd_cache_entries{tier}`, `fd_cache_memory_bytes`),
  cache lookup duration. Observer callback patterns in cache and embed
  packages.

- **Env-tunable L1 cache (M053, Issue #9 Phase 1a)**: `FD_CACHE_MAX_SIZE`
  and `FD_CACHE_LOCAL_TTL` env vars replace hardcoded values.
  `envutil.DurationOrDefault` helper. Backward-compatible defaults.

- **Bulk ingestion queue (M054, Issue #9 Phase 2)**: async `POST /v1/queue`
  + `GET /v1/queue/:id` polling for burst workloads. Time-windowed batched
  worker (10ms × 32 inputs). In-memory result store with TTL eviction.
  Backpressure via bounded channel + 503 + `Retry-After`. Feature gated by
  `FD_QUEUE_ENABLED` (default `false`). 5 new queue metrics.

- **Cross-request embedding coalescer (M055, Issue #9 Phase 1b)**:
  `CoalescingEmbedder` wraps `embed.Embedder` and merges concurrent
  `/v1/embeddings` calls within `FD_COALESCE_WINDOW_MS` (default 5ms).
  Capped at 32 texts per batch to respect TEI `max_client_batch_size`.
  Feature gated by `FD_COALESCE_ENABLED` (default `false`). Synthetic
  baseline on 44-FZ corpus proves 96% reduction in TEI calls under burst.

- **`envutil.DurationOrDefault` and `envutil.BoolOrDefault` helpers** in
  `api/internal/envutil` — reusable env-parsing primitives with safe
  fallbacks.

### Fixed

- `fd_api` no longer stays stuck in `degraded` after a `docker compose
  restart` race where fd starts before TEI finishes loading the BERT model
  on CPU. The lifecycle warmup recovery loop (M051) brings `/health` back
  to `ok` automatically once TEI becomes reachable.

### Changed

- **Request duration histogram buckets** (`fd_request_duration_seconds`)
  expanded from 4 to 7 buckets (5ms–5s) to cover both cache-hot and
  cold-miss latency ranges. Additive — existing dashboards keep working.

- **Cache hits counter** (`fd_cache_hits_total`) gained a new `tier` label
  (`l1`/`l2`/`miss`/`all`). Additive — existing dashboards with
  `by(result)` keep working.

- **L1 cache construction** in `main.go` now reads `FD_CACHE_MAX_SIZE`
  and `FD_CACHE_LOCAL_TTL` instead of hardcoded `10000` entries / `30s`
  TTL. Defaults unchanged — production deploys without env override see
  identical behavior.

### Security

- No security vulnerabilities were found in this release scope.
  Auth middleware remains fail-closed when `FD_API_KEY` is unset.

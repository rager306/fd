# FD Embedding Service

[![Go Quality](https://github.com/rager306/fd/actions/workflows/go-quality.yml/badge.svg?branch=master)](https://github.com/rager306/fd/actions/workflows/go-quality.yml)
[![Go](https://img.shields.io/badge/Go-1.27.5-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](./LICENSE)
[![Version](https://img.shields.io/badge/version-1.0.3-blue)](./CHANGELOG.md)
[![Contributor Covenant](https://img.shields.io/badge/Contributor%20Covenant-3.0-4baaaa.svg)](./CODE_OF_CONDUCT.md)

FD is a same-host text embedding service for Russian and legal-domain workloads. It exposes an OpenAI-compatible `POST /v1/embeddings` API, calls Hugging Face Text Embeddings Inference (TEI) for inference, and caches canonical 1024-dimensional vectors in two tiers: a 32-shard in-process L1 LRU and a Valkey L2 binary cache.

The runtime is **TEI-only** with `deepvk/USER-bge-m3`. Vectors are 1024-dimensional; callers can request `dimensions: 512` to get the first 512 components. ONNX is not part of the current deployment path; the remaining ONNX files are historical research artifacts.

| Area | Current value |
|------|---------------|
| Inference backend | TEI (`ghcr.io/huggingface/text-embeddings-inference:cpu-1.9.4`, base64 wire protocol) |
| Model | `deepvk/USER-bge-m3` |
| Dimensions | `1024` default, `512` on request |
| Cache | 32-shard in-process L1 LRU + Valkey L2 binary cache (`valkey/valkey:8.1-alpine`) |
| Runtime image | Non-root shell-less `scratch` container (`USER 65532:65532`), single loopback Compose entrypoint `127.0.0.1:8000` (fd_api); TEI/Valkey internal-only |
| Cross-request coalescing | Enabled in Compose, binary default `false` (`FD_COALESCE_ENABLED`) |
| Async bulk queue | Opt-in, `FD_QUEUE_ENABLED` (default `false`) |
| Persistent Batch API | Opt-in, `FD_BATCH_ENABLED` (default `false`), disk Claim-Check + idle-aware local worker + external GPU burst (native `api/cmd/fd-burst`; legacy `tools/burst/fd_burst.py`) |
| Auth | Bearer `FD_API_KEY`, fail-closed |
| Observability & docs | Prometheus at `/metrics`, trace ring at `/v1/traces`, public `/help`, `/docs`, `/openapi.json` |

[CONTRIBUTING.md](./CONTRIBUTING.md) covers setup and the gates a change must pass; [SECURITY.md](./SECURITY.md) explains private vulnerability reporting.

## Contents

- [Quick Start](#quick-start)
- [What It Provides](#what-it-provides)
- [Architecture](#architecture)
- [API](#api)
- [Configuration](#configuration)
- [Operations](#operations)
- [Troubleshooting](#troubleshooting)
- [Development](#development)
- [Native Go Burst CLI](#native-go-burst-cli)
- [Performance](#performance)
- [Repository Layout](#repository-layout)
- [Documentation Map](#documentation-map)
- [Limitations and Non-Goals](#limitations-and-non-goals)
- [Contributing](#contributing)
- [Security](#security)
- [License](#license)

## Quick Start

Prerequisites: Docker with Compose v2. On a new host, populate the TEI model volume first (skip this if the volume already has the snapshot):

```bash
docker compose run --rm tei \
  --model-id deepvk/USER-bge-m3 \
  --revision 0cc6cfe48e260fb0474c753087a69369e88709ae \
  --max-batch-tokens 8192
# Wait for the model download to finish, then press Ctrl-C.
```

Then start the stack:

```bash
cp .env.example .env
# Edit .env and set FD_API_KEY to a local random value, for example:
#   openssl rand -hex 32
docker compose up -d
```

`docker-compose.override.yaml` loads `.env` when it exists and explicitly passes the tuning keys through the `api` environment, while `FD_API_KEY` remains `env_file`-only so the secret is never interpolated into Compose config. `FD_API_KEY` fails closed: with an empty or missing key, every protected endpoint returns `401`. Compose pins `GIN_MODE=release`. TEI and Valkey are internal to the Docker network; raw host access (`127.0.0.1:30080`, `127.0.0.1:6379`) requires the opt-in local debugging overlay, e.g. `docker compose -f docker-compose.yaml -f docker-compose.override.yaml -f docker-compose.debug.yaml up -d tei`.

Wait until the API is ready. TEI loads the BERT model on CPU at first start and can take several minutes; fd retries warmup in the background, reporting `503` on `/ready` and `503` (`status: degraded`) on `/health` until TEI answers.

```bash
until curl -fsS http://127.0.0.1:8000/ready >/dev/null; do sleep 5; done

# Inspect live capabilities, limits, endpoints, and copy-paste examples (public):
curl -s http://127.0.0.1:8000/help?format=text
```

Export the same key and run a smoke request:

```bash
export FD_API_KEY="$(grep -E '^FD_API_KEY=' .env | cut -d= -f2-)"

curl -s http://127.0.0.1:8000/v1/embeddings \
  -H "Authorization: Bearer $FD_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"deepvk/USER-bge-m3","input":"short non-sensitive smoke text"}'
```

A valid response has `object: "list"`, one `data[0].embedding` array of 1024 floats, and `X-Cache: MISS` on the first call.

The compose files pin TEI to a snapshot inside the `tei_data` volume:

```text
/data/models--deepvk--USER-bge-m3/snapshots/0cc6cfe48e260fb0474c753087a69369e88709ae
```

The volume must contain that snapshot; the population step above downloads it. See [documents/tei-startup-mitigation-m045.md](documents/tei-startup-mitigation-m045.md) for the inventory and rollback.

## What It Provides

- OpenAI-compatible embeddings, with `input` as a string or an array of strings.
- `dimensions` 1024 (default) or 512, and `encoding_format` `float` (default) or `base64`.
- Two-tier caching with namespace isolation and cache-control endpoints.
- Optional coalescing of concurrent inputs and an optional bounded async queue.
- Bearer auth (fail-closed), CORS, and per-IP/per-user rate limiting.

## Architecture

```text
client
  |
  v
fd API (Go, Gin)
  |-- recovery, security headers, CORS, traces, metrics, API-key auth, per-IP rate limit, cache headers
  |-- route validation, per-user rate limit, and lifecycle gate
  |-- L1 cache (32-shard LRU: entry and byte budgets, TTL with jitter)
  |-- L2 cache (Valkey, binary blobs, namespace + TTL)
  |-- optional coalescer (FD_COALESCE_ENABLED)
  |-- optional queue worker (FD_QUEUE_ENABLED)
  v
TEI (CPU) -- deepvk/USER-bge-m3, local snapshot under /data
```

Request flow for `POST /v1/embeddings`:

1. Middleware recovers panics into JSON envelopes, sets `Server`, `X-Content-Type-Options`, and `X-Request-Id` (including on `OPTIONS` preflight), applies CORS, records traces and metrics, authenticates the bearer token, and enforces the per-IP limit using the direct peer IP (trusted proxies are disabled). The route then validates shape and limits, applies the shared per-user rate limit, and checks the lifecycle gate (`FD_MAX_IN_FLIGHT` when set).
2. The handler computes a deterministic request-derived SHA-256 `ETag` from the inputs, `dimensions`, `encoding_format`, `model`, and active cache namespace. If `If-None-Match` matches, it returns `304 Not Modified` immediately before any cache or TEI work.
3. Inputs are looked up in L1 by `[32]byte` SHA-256 digest of the text; remaining unique misses are fetched from L2 (single-key `GET` or chunked Valkey `MGET` of at most 128 keys) against canonical `:d1024` entries shared by both 512- and 1024-dimensional requests, with batched L1 backfill.
4. Remaining unique misses are stably sorted by byte length and sent to TEI in adaptive sub-batch chunks (auto-discovered from TEI `GET /info` `max_batch_requests`, e.g. `4` on CPU TEI 1.9.4, or overridden via `FD_TEI_SUB_BATCH_SIZE`, capped at `32`) using TEI's `encoding_format: "base64"` wire protocol (with JSON float-array fallback) and strict vector-count, 1024-dimension, and finite-value (`NaN`/`±Inf`) validation; the optional coalescer can merge concurrent calls. Each completed chunk immediately backfills immutable 1024-d entries into L1 and flushes one pipelined L2 `SET` batch. The `200 OK` response streams in original caller order (slicing to 512 when requested) without full-body buffering, and `X-Cache` is `HIT` only when every input came from cache.

L1 uses 32 cache-line-padded LRU shards keyed by digest byte 0 to keep lock contention low and avoid stop-the-world TTL sweeps; budgets below 1024 entries or 1 MiB collapse to a single shard to preserve exact global LRU semantics. Independent entry-count and payload-byte budgets bound memory. Each entry maps a 32-byte SHA-256 text digest to an immutable 1024-dimensional `[]float32` slice (`32 + 4 * 1024 = 4128` payload bytes per entry, not Go heap), so raw input text is never held in L1 keys and L1 hits perform zero binary decoding. Each entry lives for `FD_CACHE_LOCAL_TTL` with ±10% jitter. L2 stores canonical 1024-dimensional entries (`:d1024`) with a 2-byte dimension prefix plus `4 * 1024` bytes of little-endian float32; both 512- and 1024-dimensional reads share the same canonical entry. The cache namespace is part of every L2 key. Changing the model, tokenizer, or chunking behavior without changing the namespace can serve incompatible vectors from the old population.

## API

### Authentication and public routes

Authentication uses `Authorization: Bearer <FD_API_KEY>` and compares SHA-256 digests in constant time. When `FD_API_KEY` is empty, protected routes reject every request with `401 unauthorized`; they never fall open. `OPTIONS` bypasses auth so CORS preflight completes.

Public routes: `GET /live`, `/ready`, `/health`, `/v1/healthcheck`, `/help`, `/docs` and `/docs/*`, `/openapi.json`. Everything else is protected, including `/version`, `/info`, `/warmup`, `/metrics`, `/v1/traces`, `/v1/cache/*`, `/v1/embeddings`, both batch endpoints, and `/v1/queue`.

### Endpoints

| Method | Path | Purpose |
|--------|------|---------|
| `GET` | `/live`, `/ready`, `/health`, `/v1/healthcheck` | Liveness, readiness, deep health, and its alias. |
| `GET` | `/info`, `/version` | Model metadata; build hash, date, and uptime. |
| `GET` | `/metrics` | Prometheus text. Protected. |
| `GET` | `/v1/traces` | Ring buffer of the last 100 non-probe requests (excludes `/live`, `/ready`, `/health`, `/v1/healthcheck`, `/metrics`, `/v1/traces`), including route template, cache outcome, canonical error code, input count, and per-request TEI attempt/duration context. |
| `GET` / `POST` | `/warmup` | Warmup status, or start warmup in the background. |
| `POST` | `/v1/embeddings` | OpenAI-compatible embeddings. |
| `POST` | `/v1/batch` | Up to 100 groups of up to 32 inputs each. |
| `POST` | `/embeddings/batch` | Legacy batch shape for an in-product client; base64 by default; max 128 inputs. |
| `POST` | `/v1/cache/flush` | Drop L1 and the L2 namespace. |
| `POST` | `/v1/cache/delete` | Delete one input or an array; evicts canonical L1 plus both `:d1024` and legacy `:d512` L2 keys. |
| `POST` | `/v1/queue` | Async submission; `202`, or `503` with `Retry-After: 5` when full. |
| `GET` | `/v1/queue/:id` | Poll: `202` pending, `200` done, `500` failed, `404` unknown or expired. |
| `POST` / `GET` / `DELETE` | `/v1/files`, `/v1/files/:id`, `/v1/files/:id/content` | Persistent batch JSONL file upload (multipart or raw/gzip), listing (`limit` 1..100, default 20; invalid values `400 invalid_json` with `param=limit`; `purpose` filter applies before `limit`; response includes `object`, `data`, `limit`, `has_more`, `first_id`, `last_id`), metadata, streaming download, delete (`FD_BATCH_ENABLED=true`). |
| `POST` / `GET` | `/v1/batches`, `/v1/batches/:id`, `/v1/batches/:id/cancel` | Persistent OpenAI-compatible async batch jobs with L1/L2 cache dedup, `fd_estimate`, and crash-safe WAL recovery (`FD_BATCH_ENABLED=true`). |
| `GET` / `POST` | `/v1/batches/:id/misses`, `/v1/batches/:id/ingest` | Vendor-agnostic external GPU burst miss export and Golden-Vector Parity-gated vector ingest (`FD_BATCH_ENABLED=true`). |
| `GET` | `/help` | Public self-describing guide (JSON default; `?format=text` or `Accept: text/plain` for terminal view). |
| `GET` | `/openapi.json`, `/docs` | OpenAPI 3.1 document and Swagger UI. |

Unknown paths return `404 not_found`. A known path with the wrong method returns `405 method_not_allowed` plus an `Allow` header.

### `POST /v1/embeddings`

```json
{
  "model": "deepvk/USER-bge-m3",
  "input": ["first text", "second text"],
  "dimensions": 1024,
  "encoding_format": "float",
  "user": "consumer-1",
  "priority": "normal"
}
```

Only `input` is required. It may be a string or an array of up to 128 strings. `dimensions` must be `512` or `1024`. `encoding_format` must be `float` or `base64`; base64 is the raw little-endian float32 bytes. `user` feeds per-user rate limiting. `priority` accepts `low`, `normal`, or `high` and is validated but not used for scheduling.

`model` is compatibility metadata: requests are not routed by it. The response `model` and `/health.runtime.model` are authoritative.

```json
{
  "object": "list",
  "model": "deepvk/USER-bge-m3",
  "data": [{"object": "embedding", "index": 0, "dimensions": 1024, "embedding": [0.01, -0.02]}],
  "usage": {"prompt_tokens": 8, "total_tokens": 8}
}
```

`usage.prompt_tokens` is an estimate of the sum of Unicode code points across all input texts divided by 4 (minimum 1), identical across `/v1/embeddings`, queue, and persistent batch paths; it is not an exact tokenizer count. With `dimensions: 512`, fd returns the first 512 components of the 1024-dimensional vector; it is a truncation, not a separately trained 512-dimensional space.

### Limits

| Limit | Value | Notes |
|-------|-------|-------|
| Request body | 10 MiB (10,485,760 bytes) | A larger declared `Content-Length` is rejected before reading. |
| Inputs per `/v1/embeddings` | 128 | Sub-batched to TEI by `max_batch_requests` (4 on CPU TEI 1.9.4, capped at 32). |
| Total input characters | 1,200,000 | Sum across all inputs. |
| Per-input tokens (`/v1/embeddings`) | 8192 | Model context limit; TEI truncates longer inputs (auto-truncate is on). |
| `dimensions` | 512 or 1024 | Default 1024. |
| `encoding_format` | `float` or `base64` | Default `float`. |
| `user` (`/v1/embeddings`, `/v1/queue`) | 256 bytes | Longer values return `413 input_too_long`. |
| Batch endpoints | 100 groups × 32 inputs, or 128 inputs | 2048 characters per input. |
| `POST /v1/cache/delete` | 128 inputs | Larger arrays return `413 batch_too_large`. |

### Response headers

| Header | When | Value |
|--------|------|-------|
| `Server`, `X-Content-Type-Options` | All responses (incl. `OPTIONS`) | `fd/<version>` (`fd/dev` locally); `nosniff`. |
| `X-Request-Id` | All responses | Echoed request value, or a generated UUID. |
| `Vary` | All responses | `Origin` everywhere; `GET /help` also adds `Accept`. |
| `X-Model-Id`, `X-Dimensions`, `X-Cache` | `/v1/embeddings` | Model ID, `1024`/`512`, `HIT`/`MISS`. |
| `ETag`, `Cache-Control` | `/v1/embeddings`, `/info` | `private, max-age=86400`; `If-None-Match` returns `304` (pre-cache/TEI on `/v1/embeddings`, response-body on `/info`). |
| `X-RateLimit-Limit/Remaining/Reset` | Rate-limited routes | `Reset` is seconds until the bucket is full. |
| `Retry-After` | `429`, warmup/overload `503`, queue full, shutdown, `504` timeout | Seconds to wait. |
| `Allow` | `405` | Methods registered for the path. |

### Errors

Errors use one envelope; `param` is omitted when no field applies:

```json
{
  "error": {"code": "input_required", "type": "invalid_request_error",
            "param": "input", "message": "input is required (non-empty array of strings)"}
}
```

| Status | Codes |
|--------|-------|
| `400` | `invalid_json`, `input_required`, `dimensions_invalid`, `encoding_format_invalid`, `priority_invalid` |
| `401` | `unauthorized` |
| `404`, `405` | `not_found`, `method_not_allowed` |
| `409` | `conflict` |
| `413` | `batch_too_large`, `payload_too_large`, `input_too_long` |
| `422` | `parity_mismatch` |
| `429` | `rate_limit_exceeded` |
| `500` | `internal_error` |
| `503` | `model_not_loaded`, `model_overloaded`, `shutting_down` |
| `504` | `request_timeout` |

Rate-limited responses carry `Retry-After` with the seconds until the next token refills; `X-RateLimit-Reset` reports the seconds until the bucket is full.

### Batch, cache, and queue behaviour

`POST /v1/batch` takes `{"batches":[["a","b"],["c"]]}` and returns `{"batches":[[[...]],[[...]]]}` in group order. `POST /embeddings/batch` takes `{"inputs":["a"],"dimensions":1024,"encoding_format":"base64"}` and returns `{"embeddings":["..."],"count":1,"dimensions":1024}`; `encoding_format: "float"` returns each element as a JSON-encoded array string (for example `"[0.01,-0.02]"`), not a nested JSON array.

`POST /v1/cache/flush` ignores its body and returns `{"flushed":true,"deleted":N}`, where `deleted` is the number of L2 namespace keys removed. `POST /v1/cache/delete` accepts `{"input":"text"}` or `{"input":["a","b"]}` (up to 128 inputs, exact whitespace preserved to match `/v1/embeddings` keys, optional `dimensions` 512 or 1024) and evicts the canonical L1 entry plus both `:d1024` and legacy `:d512` L2 keys for each text regardless of the requested dimension; it reports how many inputs it processed, not how many keys existed. Existing `VALKEY_CACHE_NO_EXPIRE=true` (or legacy `REDIS_CACHE_NO_EXPIRE=true`) deployments upgrading from pre-canonical caches should run `/v1/cache/flush` once to reclaim unreferenced legacy `:d512` keys.

The queue is enabled only with `FD_QUEUE_ENABLED=true`. `POST /v1/queue` accepts the same body as `/v1/embeddings`, enforces readiness/shutdown gating (`503 model_not_loaded` during warmup, `503 shutting_down` during shutdown, independent of `FD_MAX_IN_FLIGHT`) and shares the per-user rate limiter with `/v1/embeddings`, and returns `202` with `X-Request-Id`. `GET /v1/queue/:id` stays ungated so callers can poll existing jobs during shutdown. The queue worker integrates with the shared canonical 1024-d L1/L2 cache: each drain cycle collects up to `FD_QUEUE_BATCH_MAX_SIZE` items and 128 texts (still admitting an oversized single item), completes 100%-cache-hit items immediately without waiting on TEI, sends remaining unique misses in `<=32`-text length-sorted TEI chunks with per-chunk cache backfill, and isolates non-context TEI errors to only the items referencing the failed chunk. Terminal results are retained for five minutes after completion; pending requests reserve capacity until they finish. Results are lost on restart; items still queued at shutdown are marked failed when the worker drains them.

Both queue result limits must be positive integers when configured; invalid values prevent startup when the queue is enabled.

Each accepted request reserves space for its maximum vector payload and one result entry before enqueueing. When either result limit or the submission channel is full, new requests return `503 model_overloaded` with `Retry-After: 5`. Already accepted results are not evicted early to admit new requests. Failed results keep their one-entry slot for five minutes with error text capped at 1024 bytes, and immediately release their reserved vector payload bytes down to the stored error string length. For 512 dimensions, backend vectors must contain at least 512 elements; for 1024 dimensions they must contain exactly 1024. Other lengths fail the queued request. These budgets do not limit process RSS: map and allocation overhead, in-flight requests, backend responses, HTTP responses, and caches consume additional memory. With the defaults, 4096 single-input 1024-dimensional results reserve 16 MiB, while 256 maximum-size requests reserve 128 MiB.

## Configuration

Variables are read at startup. `.env.example` lists the local compose values; the real `.env` is gitignored. `docker-compose.override.yaml` explicitly declares every `.env.example` tuning key in the `api` environment with matching Compose defaults, except `FD_API_KEY`, which stays `env_file`-only so the secret is not rendered into `docker compose config` output or process argv.

### Runtime and HTTP server

| Variable | Default | Purpose |
|----------|---------|---------|
| `EMBEDDING_BACKEND` | `tei` | Only `tei` is supported; any other value fails startup. |
| `MODEL_ID` | `deepvk/USER-bge-m3` | Model identity in responses and `/health`. |
| `TEI_URL` | `http://tei:80` | TEI base URL. |
| `FD_TEI_TIMEOUT` | `120s` | TEI HTTP client timeout and `/v1/embeddings` handler deadline, and the startup/recovery/manual `POST /warmup` warmup attempt budget (Go duration, minimum `5s`). |
| `FD_TEI_MAX_CONCURRENCY` | `1` | Maximum simultaneous `fd_api` -> `fd_tei` embedding calls. Excess calls wait in the embedder instead of contending for CPU; values above `32` are clamped. |
| `FD_TEI_SUB_BATCH_SIZE` | `0` (auto) | Texts per TEI sub-batch call (`1..32`); `0` auto-discovers TEI `GET /info` `max_batch_requests`. |
| `FD_TEI_RETRY_ATTEMPTS` | `3` | Maximum upstream TEI attempts per call (positive integer; invalid configured values fail startup). |
| `FD_TEI_RETRY_BACKOFF` | `10ms` | Base retry backoff (positive Go duration; invalid configured values fail startup). |
| `FD_TEI_CIRCUIT_THRESHOLD` | `3` | Consecutive TEI failures that open the circuit breaker (positive integer; invalid configured values fail startup). |
| `FD_TEI_CIRCUIT_COOLDOWN` | `5s` | Circuit-breaker open cooldown (positive Go duration; invalid configured values fail startup). |
| `PORT` | `8000` | API listen port. |
| `BIND_HOST` | `0.0.0.0` | API bind address. |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error`; JSON logs to stdout. |
| `GIN_MODE` | unset | Compose pins `release`; `debug` enables Gin debug output. |
| `FD_HTTP_READ_TIMEOUT` | `35s` | Request-body read deadline; clients must send headers and body within this window. |
| `FD_HTTP_WRITE_TIMEOUT` | `165s` | Write deadline: 35s read + 120s handler + 10s response margin. |
| `FD_HTTP_IDLE_TIMEOUT` | `75s` | Keep-alive idle timeout. |

Zero, negative, or unparseable values for any of the HTTP deadlines or `FD_TEI_TIMEOUT` fall back to the default. Configured `FD_TEI_RETRY_*` and `FD_TEI_CIRCUIT_*` values are validated at startup: invalid, malformed, or non-positive values fail startup, while unset keys use the defaults. `ReadHeaderTimeout` is fixed at 10s. fd does not set `GOMAXPROCS`: the runtime sizes itself from the container CPU limit, and the resolved value is logged as `gomaxprocs`.

### Cache

| Variable | Default | Purpose |
|----------|---------|---------|
| `VALKEY_HOST` | `valkey:6379` | L2 Valkey address (falls back to legacy `REDIS_HOST`). |
| `VALKEY_POOL_SIZE` | `50` | Valkey connection pool size (falls back to legacy `REDIS_POOL_SIZE`). |
| `VALKEY_CACHE_TTL` | `24h` | L2 TTL; Go duration, must be positive (falls back to legacy `REDIS_CACHE_TTL`). |
| `VALKEY_CACHE_NO_EXPIRE` | `false` | Disable L2 expiry. Mutually exclusive with a set `VALKEY_CACHE_TTL` (falls back to legacy `REDIS_CACHE_NO_EXPIRE`). |
| `VALKEY_CACHE_KEY_FASTPATH` | `true` | String literals for 1024/512 dims; key format unchanged (falls back to legacy `REDIS_CACHE_KEY_FASTPATH`). |
| `EMBEDDING_CACHE_VERSION` | `v2` | Primary namespace component. |
| `EMBEDDING_MODEL_ID` | active `MODEL_ID` | Model namespace component, hashed into the key; defaults to `MODEL_ID` when unset. |
| `EMBEDDING_MODEL_REVISION`, `EMBEDDING_TOKENIZER_VERSION`, `EMBEDDING_CHUNKING_VERSION` | empty | Optional namespace components, hashed into the key. |
| `FD_CACHE_MAX_SIZE` | `200000` | L1 entry budget; `0` disables it. |
| `FD_CACHE_MAX_BYTES` | `536870912` | L1 payload budget (512 MiB); `0` disables it. |
| `FD_CACHE_LOCAL_TTL` | `30s` | L1 entry TTL with ±10% jitter. |
| `VALKEY_MAXMEMORY`, `VALKEY_MAXMEMORY_POLICY`, `VALKEY_RDB_SAVE`, `VALKEY_AOF_ENABLED` | `2gb`, `allkeys-lru`, `300 1`, `no` | Compose-only Valkey settings (fall back to legacy `REDIS_*` names). |

### Auth, CORS, and capacity

| Variable | Default | Purpose |
|----------|---------|---------|
| `FD_API_KEY` | unset | Bearer key for protected routes. Unset means fail-closed `401`. |
| `FD_CORS_ORIGINS` | unset, effective `*` | Comma-separated allowlist. Empty or `*` allows any origin. |
| `FD_MAX_IN_FLIGHT` | `0` | Concurrent embedding requests; `0` unlimited. |
| `FD_RATE_LIMIT_ENABLED` | `false` | Enables the token-bucket limiters. The value must be `true`. |
| `FD_RATE_LIMIT_IP_RPM` | `100` | Per-IP requests per minute. |
| `FD_RATE_LIMIT_USER_RPM` | `1000` | Per-`user` requests per minute. |

CORS allows `GET,POST,DELETE,OPTIONS` and the `Content-Type,Authorization,X-Request-Id` request headers; preflight returns `204`. Trusted proxies are disabled (`SetTrustedProxies(nil)`), so the per-IP limiter keys on the direct peer IP rather than `X-Forwarded-For` and applies to every route when enabled. The per-user limiter uses a single shared token bucket across `POST /v1/embeddings` and `POST /v1/queue` when the request carries `user`; `/v1/batch` and `/embeddings/batch` carry no `user` field and remain governed by per-IP rate limiting.

### Coalescing, queue, warmup, observability

| Variable | Default | Purpose |
|----------|---------|---------|
| `FD_COALESCE_ENABLED` | `false` (Compose `true`) | Merge concurrent calls into fewer TEI requests; enabled by default in Compose, binary default `false`. |
| `FD_COALESCE_WINDOW_MS` | `5ms` | Collection window before a batch is flushed (Go duration like `5ms` or bare integer milliseconds like `5`). |
| `FD_QUEUE_ENABLED` | `false` | Registers `/v1/queue` and starts the worker. |
| `FD_QUEUE_MAX_SIZE` | `1024` | Bounded in-memory channel capacity. |
| `FD_QUEUE_RESULT_MAX_BYTES` | `134217728` (128 MiB) | Maximum reserved float32 vector payload across pending and retained results; not an RSS limit. |
| `FD_QUEUE_RESULT_MAX_ENTRIES` | `4096` | Maximum pending and retained results. |
| `FD_QUEUE_BATCH_MAX_SIZE` | `32` | Maximum items per worker batch. |
| `FD_QUEUE_BATCH_WINDOW_MS` | `10ms` | Time the worker waits to fill a batch (Go duration like `10ms` or bare integer milliseconds like `10`). |
| `FD_BATCH_ENABLED` | `false` | Enables persistent `/v1/files` and `/v1/batches` endpoints, disk Claim-Check storage, and background batch worker. |
| `FD_BATCH_STORAGE_DIR` | `/var/lib/fd/batches` | Directory for persistent batch files, metadata, and chunk WAL checkpoints (`batch_data` volume in Compose). |
| `FD_BATCH_MAX_FILE_BYTES` | `209715200` (200 MiB) | Maximum streamed upload size per JSONL batch input file. |
| `FD_BATCH_MAX_STORAGE_BYTES` | `2147483648` (2 GiB) | Global disk quota across stored batch files and vector WALs (`413 payload_too_large` when exceeded). |
| `FD_BATCH_MAX_INGEST_BYTES` | derived | Optional `POST /v1/batches/:id/ingest` request-stream ceiling in bytes. Unset/empty derives `max(4 * FD_BATCH_MAX_FILE_BYTES, 512 MiB)` when the file limit is `>=128 MiB`, otherwise `max(4 * FD_BATCH_MAX_FILE_BYTES, 64 KiB)`; streams above the resolved ceiling return `413 payload_too_large`, and invalid configured values fail startup. |
| `FD_BATCH_MAX_REQUESTS` | `50000` | Maximum JSONL request lines per batch. |
| `FD_BATCH_RETENTION` | `24h` | Default retention TTL for uploaded/generated batch files and jobs (Go duration). |
| `FD_BATCH_LOCAL_WORKER_ENABLED` | `true` | Enables the idle-aware local CPU worker (yields while live `/v1/embeddings` calls are in flight). |
| `FD_BATCH_LOCAL_AUTO_MAX_TEXTS` | `5000` | In `execution_mode: "auto"`, unique cache misses above this threshold wait for an external GPU burst runner (native `api/cmd/fd-burst`, or legacy `tools/burst/fd_burst.py`). |
| `FD_BATCH_IO_TIMEOUT` | `10m` | Per-request read/write deadline extension for streaming `/v1/files`, `/misses`, and `/ingest` endpoints. |
| `FD_WARMUP_START_MAX_ATTEMPTS` | `5` | Startup attempts before the recovery loop takes over. |
| `FD_WARMUP_START_BACKOFF_SEC` | `5` | Fixed wait between startup attempts. |
| `FD_WARMUP_RECOVERY_INTERVAL_SEC` | `30` | Background retry interval. |
| `FD_WARMUP_RECOVERY_ENABLED` | `true` | Set `false` for manual-restart-only behavior. |
| `FD_TRACES_ENABLED` | `true` | Trace ring for `/v1/traces`; set `false` to disable. |

When batch is enabled, `/help` exposes the resolved ingest ceiling as `limits.batch_max_ingest_bytes`. The coalescer flushes when it has collected the effective TEI sub-batch size (auto-discovered from TEI `/info` and capped at `32`; `32` when `/info` is unavailable) or the window expires; callers block until their batch returns. `fd_api` -> `fd_tei` embedding calls are additionally capped by `FD_TEI_MAX_CONCURRENCY` (default `1`): callers beyond the cap wait at the limiter until a slot is free or their request context ends, so cold CPU misses queue instead of thrashing TEI. Shutdown cancels the in-flight batch and fails pending jobs instead of dropping them.

## Operations

### TEI startup

TEI starts from the local snapshot path shown in [Quick Start](#quick-start), not from a Hub repo ID. This avoids the Hub resolution path but makes the `tei_data` volume a prerequisite. TEI CPU thread pinning is intentionally left unset in Compose; candidate thread settings remain pending a measured A/B before adoption. Keep `docker-compose.yaml` and `docker-compose.override.yaml` aligned: a compose `command` replacement is total, not merged. A local ORT/ONNX warning at TEI startup is expected because the ONNX files are intentionally absent; TEI falls back to its Candle backend. A long remote `Downloading onnx/model.onnx` phase means the local path is missing or wrong.

### Health, readiness, and warmup recovery

`/health` returns lifecycle state, the `runtime` block, in-flight counts, and concurrent lightweight reachability probes under `dependencies.tei` and `dependencies.valkey` (renamed from `dependencies.redis` during the Valkey migration) with a shared 750ms budget. It does not run inference. `/health` is `503` with `status: degraded` while warming up and `status: down` during shutdown; `last_error` keeps the latest failure visible. `/ready` is `200` only after warmup.

The `runtime` block reports `backend`, `model`, `dimensions`, `production_default`, `cache_namespace`, `max_batch_requests`, `max_client_batch_size`, `max_batch_tokens`, `recommended_batch_size`, and `upstream_timeout_seconds`:

```bash
curl -s http://127.0.0.1:8000/health
```

Startup warmup makes up to `FD_WARMUP_START_MAX_ATTEMPTS` attempts with `FD_WARMUP_START_BACKOFF_SEC` between them. A background loop also retries every `FD_WARMUP_RECOVERY_INTERVAL_SEC` until TEI answers, the process shuts down, or the loop is disabled. No operator action is needed.

```bash
curl -s http://127.0.0.1:8000/ready
docker compose logs --follow api | grep -E 'warmup recovery|model warmup'
```

### Logs, rebuild, and Valkey

```bash
docker compose logs --tail=100 api
docker compose logs --tail=100 tei

docker compose build --no-cache api
docker compose up -d api
```

The `api` container is a minimal shell-less non-root `FROM scratch` image (`USER 65532:65532`) with CA certificates and a built-in `/api -healthcheck` probe (which reads `PORT`/`BIND_HOST`, or accepts `-healthcheck-url`, and exits `0` on HTTP 200). Logs are structured JSON on stdout; request bodies and secrets are never logged. `docker compose up -d --force-recreate api` re-reads `.env`: if the file is missing or `FD_API_KEY` is empty, protected routes start returning `401`, so verify the key after a recreate. Never commit the key. Compose publishes only the API on `127.0.0.1:8000`; TEI and Valkey are internal to the Docker network (raw host ports require the opt-in `docker-compose.debug.yaml` overlay, which binds them to `127.0.0.1`); L2 survives API restarts in the `valkey_data` volume.

### Metrics

`GET /metrics` returns Prometheus text and is protected by the API key. The series are:

- HTTP: `fd_requests_total{status="success|error|timeout"}`, `fd_request_duration_seconds`, `fd_batch_size` (buckets through 128), `fd_errors_total{code}`.
- Lifecycle: `fd_model_loaded` (derived from lifecycle readiness at scrape time), `fd_in_flight_requests`, `fd_in_flight_capacity`.
- Cache: `fd_cache_hits_total{result="hit|miss",tier="l1|l2|miss|all"}`, `fd_cache_entries{tier}`, `fd_cache_memory_bytes{tier}`, `fd_cache_lookup_duration_seconds`, `fd_cache_evictions_total` (capacity evictions only, not TTL expiry), `fd_cache_l2_cooldown_total{scope="read|write"}`, `fd_cache_l2_cooldown_active{scope="read|write"}`.
- TEI: `fd_tei_request_duration_seconds`, `fd_tei_requests_in_flight`, `fd_tei_errors_total{reason="timeout|http_error|circuit_open|model_mismatch|transport"}`, `fd_tei_batch_fill_ratio`.
- Coalescer: `fd_coalesce_batches_total`, `fd_coalesce_batch_size`, `fd_coalesce_dedup_saved_total`. Active when `FD_COALESCE_ENABLED=true`.
- Queue: `fd_queue_depth` (sampled at scrape time from the channel buffer), `fd_queue_drain_total`, `fd_queue_submit_total{result="accepted|rejected"}`, `fd_queue_batch_size` (items per worker batch cycle), `fd_queue_process_duration_seconds`. Active when `FD_QUEUE_ENABLED=true`.
- Persistent batch: `fd_batch_jobs_total{status}`, `fd_batch_active_jobs` (scrape-time gauge), `fd_batch_chunks_total{runner="local|external",result="success|error"}`, `fd_batch_cache_saved_total`, `fd_batch_parity_checks_total{result="passed|failed"}`. Active when `FD_BATCH_ENABLED=true`.

`fd_cache_entries` and `fd_cache_memory_bytes` are cheap O(1) reads at scrape time: L1 reads the in-process count directly, and L2 reads a cached count refreshed asynchronously in a background goroutine (immediate startup scan, 30s interval, 5s per-scan timeout, flush-epoch guarded on `/v1/cache/flush`) so `/metrics` scrapes never execute synchronous Valkey `SCAN`. Namespace flushes use non-blocking Valkey `UNLINK`.

## Troubleshooting

| Symptom | Likely cause | Fix |
|---------|--------------|-----|
| `401`, `api key is not configured` or a bearer error | Key empty, missing, or different | Set `FD_API_KEY` in `.env`, recreate api, send `Authorization: Bearer <key>`. |
| `413 payload_too_large` | Body above 10 MiB, total input characters above 1,200,000, or batch upload/storage quota/ingest ceiling exceeded (`FD_BATCH_MAX_FILE_BYTES`, `FD_BATCH_MAX_STORAGE_BYTES`, `FD_BATCH_MAX_INGEST_BYTES`) | Split the request or delete expired/completed batch files. |
| `413 batch_too_large` | More than 128 inputs, 100 groups, or 32 per group | Split into smaller batches. |
| `413 input_too_long` | A batch input above 2048 characters, or `user` above 256 bytes | Shorten or split the input / shorten `user`. |
| `429 rate_limit_exceeded` | IP or user bucket empty | Read `Retry-After`, then retry after that many seconds. |
| `503 model_overloaded` | `FD_MAX_IN_FLIGHT` reached, or queue full (`Retry-After: 5`) | Lower concurrency or raise the limit. |
| `503 model_not_loaded` | Warmup not complete | Wait for `/ready`; inspect warmup logs. |
| `504 request_timeout` | CPU TEI call exceeded `FD_TEI_TIMEOUT` (oversized batch or very long text) | Retry after `Retry-After` (completed sub-batches are already cached); reduce batch size to `runtime.recommended_batch_size` or split long inputs. |
| `/health` stays `503 degraded` | TEI still loading or unreachable | Check `docker compose logs tei`; recovery retries automatically. |
| Embeddings look wrong after a model change | Explicit `EMBEDDING_MODEL_ID` kept the old L2 namespace (when unset, `MODEL_ID` is hashed into the namespace automatically) | Update or unset `EMBEDDING_MODEL_ID`, bump `EMBEDDING_CACHE_VERSION`, or flush the namespace. |
| `/metrics` returns `401` | It is a protected route | Add the bearer key. |

## Development

The module lives in `api/` and, along with `tests/integration/go.mod`, declares minimum `go 1.27.5`; CI reads `api/go.mod` via `go-version-file`, and both Docker builders (`api/Dockerfile`, `api/Dockerfile.tests`) track `golang:1.27.5-alpine` (`make toolchain-check` enforces `Dockerfile == go.mod` and CI tool pin parity). Run the full local CI gate from the repository root with `make check`:

```bash
make check          # fmt, toolchain-check, vet, vet-integration, lint (18 linters), test (-short -race), test-python, vuln
make test-full      # full Go test suite (-race -count=1 -tags=go_json)
make test-python    # offline Python unit tests (tools/burst, tools/model_ab)
make fd-burst       # build the native Go burst CLI -> api/dist/fd-burst (gitignored)
make bench          # Go benchmarks under api/ (-benchmem -count=3)
make docker-build   # build the production scratch fd-api image
```

Individual targets (`make fmt`, `make fmt-fix`, `make toolchain-check`, `make vet`, `make vet-integration`, `make lint`, `make test`, `make test-python`, `make vuln`) mirror `.github/workflows/go-quality.yml` using `-tags=go_json`, `golangci-lint@v2.16.0` with `.golangci.yml`, and `govulncheck@v1.10.0`. `make fd-burst` is the local build target for the dependency-free CLI. Use `-race` for changes that touch `cache`, `embed` (the coalescer), `lifecycle`, or `queue`. TEI on CPU can take minutes for the first load, so do not restart the API repeatedly during that window.

Run black-box integration and contract checks against a running local stack:

```bash
set -a && source .env && set +a
python3 tools/verify_fd_v2_contract.py
(cd tests/integration && FD_BASE_URL=http://127.0.0.1:8000 FD_INTEGRATION_API_KEY="$FD_API_KEY" go test -v .)
```

Without `FD_INTEGRATION_API_KEY`, the Go integration suite checks public diagnostics and auth fail-closed behavior and skips protected happy paths. `verify_fd_v2_contract.py` prints its report to stdout by default (pass `--out <path>` to write a Markdown file). `docker compose config` validates both compose files after an edit. Additional host-side checks live in `tools/` (`verify_fd_v2_perf.sh`, `verify_warmup_recovery.sh`); `benchmark.py` reproduces the latency/cache snapshot.

### CI and review

- `Go Quality` runs on every pull request to `master` and on pushes to `master`. Its job `Go tests and lint` is a required check: `gofmt` on `api` and `tests/integration`, `go test -tags=go_json ./... -short -race -count=1`, `go vet -tags=go_json`, `tests/integration` vet and compile check, `golangci-lint@v2.16.0` (`--build-tags=go_json`), offline Python unit tests (`tools/burst`, `tools/model_ab`), and `govulncheck@v1.10.0 -tags=go_json`. There are no path filters, so a documentation-only PR still reports the check.
- `Release notes` runs on a `v*` tag and generates the GitHub release notes with `cliff.toml`; `CHANGELOG.md` stays authoritative.
- CodeRabbit is configured in `.coderabbit.yaml` and checks diffs against `CODING_STANDARDS.md`, `REVIEW.md`, and `AGENTS.md`. Comment `@coderabbitai review` on a pull request to request a review if automatic review is skipped.

## Native Go Burst CLI

`api/cmd/fd-burst` is the native Go burst worker for persistent batches (`/v1/batches`). It is a pure Go stdlib program (zero third-party imports; `api/go.mod` and `api/go.sum` stay unchanged). The Python worker in `tools/burst/fd_burst.py` remains documented as a legacy/alternative zero-dependency implementation.

Build it from the repository root (the output stays under gitignored `dist/`):

```bash
make fd-burst              # -> api/dist/fd-burst
# or directly:
cd api && go build -tags=go_json -o dist/fd-burst ./cmd/fd-burst
```

For live local runs, enable persistent batches only in the gitignored local `.env` and restart `fd_api`; never commit `.env`:

```bash
FD_BATCH_ENABLED=true      # local .env only
export FD_API_KEY="$(grep -E '^FD_API_KEY=' .env | cut -d= -f2-)"
api/dist/fd-burst --batch-id "$BATCH_ID" --dry-run
```

`FD_API_KEY` is required and read from the environment only (never in argv or logs); the HTTP provider also accepts optional `TEI_API_KEY`.

### Flags

| Flag | Default | Purpose |
|------|---------|---------|
| `--provider` | `http` | `http` (external TEI/OpenAI-compatible endpoint) or `colab` (ephemeral Colab GPU). |
| `--fd-url` | `http://127.0.0.1:8000` | `fd` base URL. |
| `--batch-id` | required | Persistent batch to drain (`/v1/batches/:id/misses`, `/ingest`). |
| `--tei-url` | required for `http` unless `--dry-run` | Embedding endpoint for the HTTP provider. |
| `--tei-api` | `tei` | `tei` (`/embed`) or `openai` (`/v1/embeddings`). |
| `--model` | `deepvk/USER-bge-m3` | Model ID sent where the API accepts it. |
| `--chunk-size` | `32` | Texts per embedding request (clamped to `1..64`). |
| `--concurrency` | `4` | Bounded in-flight embedding windows. |
| `--ingest-every` | `2000` | Misses per gzipped NDJSON ingest chunk (minimum `1`). |
| `--timeout` | `60` | Per-request timeout in seconds. |
| `--no-gzip` | `false` | Send plain NDJSON instead of gzip-compressed chunks. |
| `--dry-run` | `false` | Print batch/canary/miss counts without calling an embedding provider or ingesting. |
| `--gpu` | `L4` | `colab` GPU: `L4`, `T4`, or `A100`; `auto` tries `L4` then `T4`; other values are rejected. |
| `--max-cu` | `2.0` | Colab CU budget (`> 0`): pre-flight requires balance >= `--max-cu`; post-stop rejects CU spent above `--max-cu` (small rounding tolerance). |
| `--min-misses` | `1` | Skip the Colab VM cleanly when total misses are below this threshold unless `--force`. |
| `--force` | `false` | Run the Colab provider even below `--min-misses`. |
| `--classification` | empty | Must be exactly `public_normative_only` for `colab`; any other value fails closed before VM allocation or upload. |
| `--colab-binary` | `FD_COLAB_BINARY`, else `colab` | `colab` CLI binary resolved via `PATH` or explicit path. |
| `--colab-adc-path` | `FD_COLAB_ADC_PATH` (required for `colab`) | ADC JSON injected only into `colab` subprocesses via `GOOGLE_APPLICATION_CREDENTIALS`; empty or missing values fail closed. |
| `--colab-lock` | `/var/lock/colab-gpu.lock` | Exclusive host `flock` held for the VM lifetime. |
| `--colab-session` | generated | Explicit Colab session name. |
| `--colab-timeout` | `900` | Per-Colab-command timeout in seconds. |

### Providers and safety gates

- **Streaming spool and retries:** `GET /v1/batches/:id/misses` NDJSON is streamed into an auto-deleted temp spool (O(1) RAM relative to miss count); only the 32 canary records stay in memory. Transient `429`/`502`/`503`/`504` and transport errors retry with bounded backoff; error bodies are sanitized to `error.type`/`error.code`.
- **HTTP provider (`--provider http`):** parity with `tools/burst/fd_burst.py`. Embeds canaries first (concurrency `1`, chunk size `<= 32`), then spooled miss windows with bounded concurrency; encodes float32 little-endian base64 and POSTs gzipped NDJSON to `/v1/batches/:id/ingest` every `--ingest-every` misses. `--tei-api tei` calls `/embed` with `inputs`, `normalize: true`, `truncate: true`; `--tei-api openai` calls `/v1/embeddings` with `encoding_format: base64` and validates the `index` permutation. `409` fetches batch status and treats `completed` as success. A zero exit requires final `status == "completed"` and `remaining_misses == 0`.
- **Colab provider (`--provider colab`):**
  - **Classification fail-closed:** requires `--classification` exactly `public_normative_only`; otherwise the `colab` runner is never invoked and nothing is uploaded. PII, judicial, and internal-evaluation texts must never be sent to Colab.
  - **Pre-flight:** validates the GPU (`L4`/`T4`/`A100`, or `auto` for `L4` then `T4` fallback), requires ADC via `--colab-adc-path`/`FD_COLAB_ADC_PATH`, acquires the exclusive host `flock` on `--colab-lock`, parses `colab --auth=adc usage` (`Current balance`, `Active assignments`), and refuses when `Active assignments > 0` or balance < `--max-cu`. Below `--min-misses` it skips cleanly without launching a VM unless `--force`.
  - **Transport:** creates an explicitly named session, uploads a self-contained remote Python script once, then per canary+miss window uploads gzipped NDJSON, runs the script via `colab exec`, and downloads gzipped NDJSON vectors for order/count validation and ingest. It never uses `colab ssh` or ngrok. The remote script pins `deepvk/USER-bge-m3` revision `0cc6cfe48e260fb0474c753087a69369e88709ae`, disables TF32, uses the fast tokenizer and CUDA `torch.float32` with CLS pooling and L2 normalization, preserves exact input text bytes, truncates at 8192 tokens, and emits `{type, digest, embedding}` base64 little-endian float32 records.
  - **Always-stop and budget enforcement:** `signal.NotifyContext(SIGINT, SIGTERM)` and context timeouts bound all work; a deferred `colab stop -s <session>` runs on success, error, and cancellation with a fresh background context. Usage is parsed again after stop: `Active assignments: 0` is required, and CU spent above `--max-cu` (within a small rounding tolerance) fails the run. `GOOGLE_APPLICATION_CREDENTIALS` is set only on `colab` subprocesses and is not inherited by others.
- **Output:** progress prints batch/canary/miss counts, per-window progress/rate, final parity `min_cosine`/`max_l2_diff`, `texts/s`, CU spent, and `Active assignments` without raw texts or secrets. On error the CLI prints one sanitized line and exits non-zero.

## Performance

These are local snapshots from committed runs, not production SLOs. They move with CPU, TEI version, batch shape, and cache temperature.

| Measurement | Value | Source |
|-------------|------:|--------|
| Cache-hot single input, p95 | 2.008 ms | `benchmark-results/fd-v2-validation-m041.md` |
| Cache-hot 10 inputs, p95 | 5.783 ms | `benchmark-results/fd-v2-validation-m041.md` |
| TEI warm latency, mean | 2.25 ms | `documents/te-perf-root-cause-m042.md` |
| TEI best cold latency | 59.0 ms | `documents/te-perf-root-cause-m042.md` |
| TEI throughput, controlled run | about 750 req/s | `documents/te-perf-root-cause-m042.md` |
| Direct TEI cold p50, batch=1 / 8 / 32 | 199 ms / 1.35 s / 5.34 s | `documents/te-perf-root-cause-m042.md` |
| L2 blob per 1024-dim vector | 4098 bytes | `api/cache/valkey.go` |

Cold latency grows steeply with batch size and concurrent load because TEI schedules and queues internally. Cache-hot latency is the number that matters for repeated same-host traffic; do not compare a warm-cache p95 with a cold TEI p95. `benchmark.py` reproduces a snapshot from the host against a local stack.

## Repository Layout

```text
api/                     Go service: batch/, buildinfo/, cache/, cmd/fd-burst/, embed/,
                         handlers/, internal/, lifecycle/, middleware/, observability/,
                         openapi/, queue/
tests/integration/       black-box Go module for a running stack
tools/                   contract, perf, model verification scripts, and legacy burst/ Python GPU CLI
docs/                    consumer contract and design notes
documents/               investigation and closeout reports
benchmark-results/       committed local benchmark snapshots
.github/                 workflows, issue forms, PR template, CODEOWNERS, dependabot
Makefile                 single-command local CI gates (make check, bench, docker-build)
benchmark.py             host-side latency and cache benchmark
docker-compose.yaml      tei + api + valkey (only fd_api loopback port published)
docker-compose.override.yaml  local env, explicit tuning-key passthrough, Compose defaults, TEI health grace
docker-compose.debug.yaml    opt-in local debugging overlay for raw TEI/Valkey loopback ports
.env.example             local environment template
.golangci.yml            lint configuration
.coderabbit.yaml         CodeRabbit review configuration
AGENTS.md                rules for AI coding agents
CODING_STANDARDS.md      repository defect-class rules
REVIEW.md                code review policy and required evidence
CITATION.cff             citation metadata
cliff.toml               release-note configuration
CONTRIBUTING.md          setup, gates, PR expectations
SECURITY.md              supported versions, private reporting
CODE_OF_CONDUCT.md       Contributor Covenant 3.0
CHANGELOG.md             release history
```

Only `api/` is compiled into the service. Everything else is tooling, documentation, or evidence.

## Documentation Map

| Document | Purpose |
|----------|---------|
| [`docs/same-host-embedding-service-contract.md`](docs/same-host-embedding-service-contract.md) | Canonical HTTP and runtime contract for same-host consumers. |
| [`docs/solutions/architecture-patterns/shared-embedding-runner-invariants.md`](docs/solutions/architecture-patterns/shared-embedding-runner-invariants.md) | Invariants for the shared `api/internal/embedkit` cache-aside runner used by `/v1/embeddings`, `/v1/queue`, and local batch drains. |
| [`docs/fd-v2.md`](docs/fd-v2.md) | Requirements and error catalog behind the current API. |
| [`documents/te-perf-root-cause-m042.md`](documents/te-perf-root-cause-m042.md) | TEI queue-time and startup analysis, with direct-TEI timings. |
| [`documents/tei-startup-mitigation-m045.md`](documents/tei-startup-mitigation-m045.md) | Local snapshot startup mode, inventory, and rollback. |
| [`benchmark-results/fd-v2-validation-m041.md`](benchmark-results/fd-v2-validation-m041.md) | Contract validation run and cache-hot latency. |
| [`benchmark-results/m045-tei-local-path-startup-proof.md`](benchmark-results/m045-tei-local-path-startup-proof.md) | Controlled proof of the local snapshot startup. |
| [`api/openapi/openapi.json`](api/openapi/openapi.json) | Embedded OpenAPI 3.1.0 specification (served via [`api/openapi/spec.go`](api/openapi/spec.go)). |
| [`CODING_STANDARDS.md`](CODING_STANDARDS.md), [`REVIEW.md`](REVIEW.md) | Defect-class standards and code review evidence policy. |
| [`CONTRIBUTING.md`](CONTRIBUTING.md) | Setup, required gates, PR expectations. |
| [`SECURITY.md`](SECURITY.md), [`CODE_OF_CONDUCT.md`](CODE_OF_CONDUCT.md) | Private vulnerability reporting; Contributor Covenant 3.0. |
| [`CHANGELOG.md`](CHANGELOG.md) | Release history and the `[Unreleased]` section. |
| [`AGENTS.md`](AGENTS.md) | Rules for AI coding agents in this repository. |

## Limitations and Non-Goals

- The service targets same-host consumers. It has no TLS, no multi-tenant key management, and no public-internet hardening.
- ONNX is not an active runtime; historical artifacts and benchmarks are not a deployment path.
- `/health` is not an inference probe. Use `/ready` plus a small embedding request.
- The TEI snapshot path is pinned; changing the model revision needs a compose change and a fresh startup proof.
- The async queue is in-memory: results do not survive a restart and are retained for about five minutes.
- `dimensions: 512` truncates the vector; it does not renormalize or project it.
- Benchmark numbers are environment-specific snapshots. A single Valkey namespace is shared by every caller of one deployment; isolation is an operator responsibility.

## Contributing

Read [CONTRIBUTING.md](./CONTRIBUTING.md) before opening a pull request. One logical change per PR; `make check` (`gofmt`, `toolchain-check`, `go vet -tags=go_json`, `tests/integration` vet/compile, `golangci-lint@v2.16.0`, `go test -tags=go_json ./... -short -race -count=1`, `test-python`, and `govulncheck@v1.10.0`) must be clean; user-visible changes need a `CHANGELOG.md` entry under `[Unreleased]`; new configuration must be documented here and in `.env.example`. The [issue chooser](https://github.com/rager306/fd/issues/new/choose) has forms for bugs and feature requests.

## Security

Report vulnerabilities privately through [GitHub security advisories](https://github.com/rager306/fd/security/advisories/new) or by email as described in [SECURITY.md](./SECURITY.md). Do not open a public issue, and do not include real API keys or customer text in a report.

## License

[MIT License](./LICENSE). Copyright (c) 2026 rager306.

See [CHANGELOG.md](./CHANGELOG.md) and [GitHub Releases](https://github.com/rager306/fd/releases) for release history.

# Same-Host Embedding Service Contract

**Version:** 1.0
**Date:** 2026-05-21
**Scope:** Local HTTP consumers on the same host as `fd`

This document is the canonical consumer contract for local services calling `fd`'s HTTP API on the same machine. It covers endpoint shapes, status and error codes, encoding caveats, runtime identification via `/health`, timeout and retry guidance, cache namespace expectations, and explicit non-goals.

---

## 1. Endpoints

### `GET /health`

Returns a JSON object with a `status` field and optional `runtime` metadata block.

**Response shape:**

```json
{
  "status": "ok",
  "time": "2026-05-21T10:00:00Z",
  "runtime": {
    "backend": "tei",
    "model": "deepvk/USER-bge-m3",
    "dimensions": 1024,
    "production_default": true,
    "cache_namespace": "embed:cache:v2:",
    "max_batch_requests": 4,
    "max_client_batch_size": 32,
    "max_batch_tokens": 8192,
    "recommended_batch_size": 4,
    "upstream_timeout_seconds": 30
  }
}
```

The current fd build is TEI-only. ONNX-specific runtime metadata fields are reserved historical/schema fields and must not appear for the TEI runtime. ONNX is not a current operator-selectable backend.

---

### Optional async queue

When `FD_QUEUE_ENABLED=true`, `POST /v1/queue` accepts the embeddings request body and returns `202` with an ID to poll at `GET /v1/queue/{id}`. `POST /v1/queue` enforces readiness and shutdown gating (`503 model_not_loaded` with `Retry-After: 5` during warmup, `503 shutting_down` with `Retry-After: 30` during shutdown) without being blocked by the synchronous `FD_MAX_IN_FLIGHT` limit, and shares the per-user rate limiter (`429 rate_limit_exceeded`) with `POST /v1/embeddings` (while `/v1/batch` and `/embeddings/batch` carry no `user` field and remain governed by per-IP rate limiting). `GET /v1/queue/{id}` stays ungated so pollers can retrieve existing results during shutdown.

The queue worker checks the shared canonical 1024-d L1/L2 cache per batch cycle (capped at `FD_QUEUE_BATCH_MAX_SIZE` items and 128 texts per cycle, while still admitting a single item larger than 128 texts), completes 100%-cache-hit items immediately before calling TEI, sorts remaining unique misses stably by byte length into TEI chunks of at most 32 texts, backfills L1/L2 per completed chunk, and isolates non-context TEI chunk failures to only the queued items referencing texts in the failed chunk. Pending requests reserve capacity until completion; terminal results expire five minutes after completion and are lost on restart. The channel, reserved vector payload (default 128 MiB), and result count (default 4096) have separate limits. If any is full, submissions return `503 model_overloaded` with `Retry-After: 5`; accepted results are not evicted early. Failed results reserve capacity until expiry, and their error text is limited to 1024 bytes. Queue result limits do not cap process RSS. Set positive integers in `FD_QUEUE_RESULT_MAX_BYTES` and `FD_QUEUE_RESULT_MAX_ENTRIES` to adjust them; invalid configured values prevent startup when the queue is enabled.

For a 512-dimensional request, the queue accepts a backend vector of at least 512 elements and retains the first 512. For 1024 dimensions it requires exactly 1024 elements; a malformed vector fails that queued request.

---

## 2. Runtime and Environment

### Production default: TEI

The production and default runtime is **TEI** (Text Embeddings Inference, Hugging Face) served at `TEI_URL`. TEI runs as a separate container or process and is called by the Go API over HTTP.

- Set `TEI_URL` to point at the TEI service (default: `http://tei:80`).
- Set `MODEL_ID` to the target Hugging Face model (default: `deepvk/USER-bge-m3`).
- Set `TEI_URL` and `MODEL_ID` for the active runtime.
- `EMBEDDING_BACKEND` may be omitted or set to `tei`; any other value is rejected. `EMBEDDING_BACKEND=onnx` is intentionally disabled in the current product scope.

### Historical: ONNX research

Earlier milestones evaluated ONNX as a local performance candidate, but ONNX did not pass the packaging and operational-readiness gates required for the current product path. ONNX artifacts and benchmark files are retained only as historical research evidence. Reintroducing ONNX requires a separate milestone with artifact distribution, tokenizer/runtime-library packaging, Docker/CI, cache-isolation, quality, and performance gates.

---

## 3. Health Metadata Semantics

### What `/health` proves

| Runtime | What `/health` confirms |
|---------|------------------------|
| TEI (current/default) | API lifecycle readiness state (`ok`, `degraded`, `down`), runtime metadata, in-flight capacity, and concurrent lightweight TEI (`GET /health` with bounded body drain) and Valkey (`PING`) reachability probes under a shared 750 ms timeout budget. |

### What `/health` does NOT prove

- **Live inference health.** `/health` probes TEI's lightweight `/health` endpoint concurrently with Valkey `PING`, but it does not run embedding inference.
- **Vector correctness.** `/health` does not return or validate embedding values.
- **Full cache integrity.** Valkey reachability is checked via `PING`, not by scanning keys or validating stored vectors.

### Recommended client pattern

1. Call `GET /health` and verify `status: ok`.
2. Read `runtime.backend` and expect `tei` for the current product build.
3. For full end-to-end readiness, send a smoke `POST /v1/embeddings` request with a short non-sensitive string and verify the response shape.

---

## 4. Timeout and Retry Guidance

### Request timeouts

| Endpoint | Timeout | Reason |
|----------|---------|--------|
| `/v1/embeddings` | 30 s | Per-request context deadline; catches hung TEI calls |
| `/embeddings/batch`, `/v1/batch` | 120 s | Larger payloads and multiple TEI calls accumulate; covered by default `FD_HTTP_WRITE_TIMEOUT=165s` (35 s read + 120 s handler + 10 s margin) |
| `/health`, `/v1/healthcheck` | 750 ms dependency probe budget | Runs concurrent TEI `/health` and Valkey `PING` probes; does not run inference |

### Retry rules

Clients should retry only on:

- **Transport errors** (`ECONNREFUSED`, `ETIMEDOUT`, HTTP 5xx) — transient networking or service startup issues.
- **HTTP 503** — service is starting, overloaded, or restarting.
- **HTTP 504** (`request_timeout`) — upstream TEI timed out; honor `Retry-After` and prefer `runtime.recommended_batch_size` or shorter inputs (completed sub-batches are already cached in L1/L2).

Clients should **NOT** retry on:

- **HTTP 400** — bad request (invalid `dimensions`, empty `input`, etc.). Fix the request before retrying.
- **HTTP 500** — inference failure. Retry is unlikely to help without a service restart.
- **HTTP 4xx** — client error. Do not retry without fixing the request.

### Bounded retry example (pseudocode)

```
for attempt in [1, 2, 3]:
    try:
        response = POST /v1/embeddings with 30s timeout
        return response
    catch (transport error or HTTP 503) and attempt < 3:
        sleep(100ms * attempt)  # simple back-off
raise "embedding request failed after 3 attempts"
```

---

## 5. Cache Behavior

### Two-tier cache (L1 + L2)

| Tier | Technology | Typical latency | Notes |
|------|------------|-----------------|-------|
| L1 | Exact in-process LRU (`[32]byte` SHA-256 digest → immutable `1024`-d `[]float32`) | ~150 ns | Per-process, not shared across API instances; entry and payload-byte budgets (`32 + 4*1024 = 4128` bytes per canonical entry), TTL with ±10% jitter |
| L2 | Valkey binary | ~0.5–3 ms | Shared; survives API restarts; `embed:cache:<version>:` prefix, canonical `:d1024` entries (`[dim:uint16][float32*1024]`) |

Both `dimensions: 1024` and `dimensions: 512` requests are served from the same canonical 1024-dimensional entry in L1 and L2 (512-dimensional reads return the leading 512 elements without re-calling TEI). Multi-input requests across `/v1/embeddings`, `/embeddings/batch`, and flattened `/v1/batch` groups perform one whole-request L1/L2 cache peek (using bounded Valkey `MGET` chunks of at most 128 keys), deduplicate remaining misses, sort unique misses stably by byte length into TEI chunks of at most 32 texts, and backfill each completed chunk with one pipelined Valkey `SET` batch.

`POST /v1/cache/delete` invalidates the canonical L1 entry and deletes both `:d1024` and legacy `:d512` Valkey keys regardless of the `dimensions` value passed in the request, so deleting a text invalidates both 512- and 1024-dimensional views. `POST /v1/cache/flush` clears L1 and removes namespace keys from Valkey using non-blocking `UNLINK` batches (never `FLUSHDB`). L2 occupancy metrics (`fd_cache_entries{tier="l2"}`, `fd_cache_memory_bytes{tier="l2"}`) are refreshed asynchronously in the background (30 s interval, 5 s per-scan timeout, flush-epoch guarded) so `/metrics` scrapes never execute synchronous `SCAN`. Existing `VALKEY_CACHE_NO_EXPIRE=true` (or legacy `REDIS_CACHE_NO_EXPIRE=true`) deployments upgrading from pre-canonical caches should run `POST /v1/cache/flush` once to reclaim any unreferenced legacy `:d512` keys.

Cache lookups are transparent to the consumer API contract: a `POST /v1/embeddings` response after a cache hit is byte-for-byte identical to a response after a cache miss. The embedding values do not change based on cache state.

### Cache namespace

Valkey keys are namespaced by:

| Env var | Purpose |
|---------|---------|
| `EMBEDDING_CACHE_VERSION` | Schema/version namespace (default: `v2`) |
| `EMBEDDING_MODEL_ID` | Optional model namespace component |
| `EMBEDDING_MODEL_REVISION` | Optional revision namespace component |
| `EMBEDDING_TOKENIZER_VERSION` | Optional tokenizer namespace component |
| `EMBEDDING_CHUNKING_VERSION` | Optional chunking/splitting namespace component |

The effective namespace string appears in `/health` as `runtime.cache_namespace`. Clients sharing a Valkey instance with other services should verify they use compatible or disjoint namespaces to avoid key collisions.

### Cache TTL and expiry

| Env var | Behavior |
|---------|---------|
| `VALKEY_CACHE_TTL` | Expiry for L2 cache entries (Go duration, e.g. `24h`). Default: `24h` (falls back to legacy `REDIS_CACHE_TTL`). |
| `VALKEY_CACHE_NO_EXPIRE` | `true` disables expiry on L2 entries. Use for long-lived research caches. Do not set both `VALKEY_CACHE_TTL` and `VALKEY_CACHE_NO_EXPIRE`; the API rejects this at startup (falls back to legacy `REDIS_CACHE_NO_EXPIRE`). |
| `VALKEY_CACHE_KEY_FASTPATH` | L2 key fast path for dims 1024/512 (string literals instead of `strconv.Itoa`, one less heap allocation per key). Key format is unchanged, so toggling never splits the cache population. Default: `true` (falls back to legacy `REDIS_CACHE_KEY_FASTPATH`). |

### Cache contamination risk

Current product builds use TEI only, so normal operation does not mix runtime backends. Historical TEI/ONNX research showed that different runtimes can produce different vectors for the same input text; any future backend comparison must isolate `EMBEDDING_CACHE_VERSION` or namespace env vars so stale cached vectors cannot contaminate evidence.

Benchmark artifacts record the effective namespace configuration to make research isolation auditable.

---

## 6. No-Silent-Fallback Rules

The service enforces a TEI-only current runtime:

1. **Backend selection is effectively fixed to TEI.** `EMBEDDING_BACKEND` may be omitted or set to `tei`; any other value is rejected at startup.
2. **No per-request backend fallback.** A running instance does not switch runtimes mid-flight. A request either goes to TEI or returns an error.
3. **TEI internal fallback is not fd behavior.** TEI's own CPU/Candle fallback warnings (logged by TEI itself) are a TEI runtime concern, not an fd-level fallback. fd sends a request to the configured TEI URL and reports any TEI error as a `500`.
4. **Cache miss path is not fallback.** Fetching from L2 or L1 on a cache miss is a cache behavior detail, not a backend or model fallback.
5. **TEI local snapshot mode is startup mitigation only.** TEI is started with the cached USER-bge-m3 snapshot directory as `--model-id` so TEI takes its local-model branch instead of the Hugging Face Hub repo path that probes missing ONNX artifacts. It does not add an fd fallback backend; if the snapshot path changes, re-run a controlled startup proof.

Any change to `EMBEDDING_BACKEND` requires a service restart.

---

## 7. Status and Error Codes

### Common responses

| HTTP code | Body | When |
|-----------|------|------|
| `200` | Embeddings or batch response | Success |
| `400` | Error envelope (`invalid_json`, `input_required`, `dimensions_invalid`, `encoding_format_invalid`, `priority_invalid`) | Invalid JSON, `dimensions`, `encoding_format`, `priority`, or empty `input`/`inputs` |
| `429` | Error envelope (`rate_limit_exceeded`) + `Retry-After` | Per-IP or shared per-user (`/v1/embeddings`, `/v1/queue`) token bucket exhausted |
| `500` | Error envelope (`internal_error`) | TEI inference error; cache error |
| `503` | Error envelope (`model_not_loaded`, `model_overloaded`, `shutting_down`) + `Retry-After` | Warmup incomplete (`Retry-After: 5`), synchronous `FD_MAX_IN_FLIGHT` or queue capacity exhausted (`Retry-After: 5`), or server shutting down (`Retry-After: 30`) |
| `504` | Error envelope (`request_timeout`) + `Retry-After` | Upstream TEI call or handler deadline exceeded (`Retry-After: 5`); completed sub-batches are already backfilled into L1/L2 cache |

### `embedding generation failed` (500)

This error means the TEI inference call or cache path returned an error. It does not distinguish between:

- TEI service unreachable.
- TEI runtime/backend error.
- Tokenizer/model mismatch inside TEI.
- Out-of-memory condition.

Check TEI service logs and Go API logs for the underlying error message.

---

## 8. Encoding Caveats

### `encoding_format=base64` (batch, default)

Binary little-endian float32. To decode in Python:

```python
import base64, struct

def decode_base64_embedding(b64_str: str) -> list[float]:
    raw = base64.b64decode(b64_str)
    return list(struct.unpack(f"<{len(raw)//4}f", raw))
```

### `encoding_format=float` (batch)

JSON-encoded string containing a float array literal. The `embeddings` array contains **strings**, not JSON arrays. Each element is a quoted JSON array literal:

```json
{
  "embeddings": ["[0.0123,-0.0456]"],
  "count": 1,
  "dimensions": 1024
}
```

To decode, parse each string element as JSON — do not expect a top-level JSON array.

> **Breaking change risk:** The batch response shape (`embeddings` as `[]string`) is stable. However, `encoding_format=float` returning a string-ified JSON array rather than a nested array is a known shape quirk. Clients expecting a fully nested JSON array should use `encoding_format=base64`.

---

## 9. Non-Goals

The following are explicitly **out of scope** for the `fd` same-host embedding service:

| Non-goal | Reason |
|----------|--------|
| Request-level TEI ↔ ONNX fallback | Violates reproducibility and cache isolation guarantees |
| Per-request model selection | Model is a deployment-time configuration |
| Automatic tokenizer switching | Tokenizer is bound to the backend at startup |
| Live TEI/ONNX inference health probing via `/health` | Adds complexity and latency; smoke embedding is the correct readiness probe |
| Hosted or remote deployment proof | Scope is same-host local operation |
| Open-ended alternative model evaluation | Bounded by M040 S03 evidence gates; not a general model registry |
| Library/embedded integration surface | HTTP API only |
| INT8, NUMA, or OpenVINO runtime variants | Not in current evidence envelope |

---

## 10. Operational Summary for Local Clients

| Concern | Guidance |
|---------|---------|
| Endpoint base | `http://localhost:8000` (or the host's fd service address) |
| Backend detection | `GET /health` → `runtime.backend` (`"tei"` for current product builds) |
| Full readiness | Smoke `POST /v1/embeddings` → verify `data[0].dimensions` in response |
| Request timeout | 30 s for `/v1/embeddings`; 120 s for `/embeddings/batch` and `/v1/batch`; 10 s minimum for health |
| Retry on | Transport errors, HTTP 503 |
| Do not retry on | HTTP 400, HTTP 500 |
| Cache compatibility | Verify `runtime.cache_namespace` matches your expected namespace |
| TEI startup cache | Compose points TEI `--model-id` at the cached USER-bge-m3 snapshot path under `/data`; keep the volume populated and update the path if the snapshot revision changes |
| Future backend research | Use a separate milestone and isolated `EMBEDDING_CACHE_VERSION`; current product builds are TEI-only |
| Logging | Set `LOG_LEVEL=debug` to see cache hit/miss events (short key hashes only, no raw text) |

---

## 11. Related Documents

- [README.md](../README.md) — Quick start, configuration reference, and Docker Compose setup
- [M040 S04 runtime recommendation](../benchmark-results/fd-runtime-recommendation-m040-s04.md) — Final TEI-vs-ONNX same-host runtime recommendation and evidence envelope
- [docs/onnx-artifacts/OPERATIONS.md](./onnx-artifacts/OPERATIONS.md) — ONNX-specific preflight, health, and rollback contract
- [docs/onnx-artifacts/PROVISIONING.md](./onnx-artifacts/PROVISIONING.md) — ONNX artifact build and provisioning
- [benchmark.py](../benchmark.py) — Benchmark harness; uses `BENCHMARK_API_RESTART_COMMAND` for restart/cache proof

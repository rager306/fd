# `fd` External GPU Burst CLI

The recommended worker is the native Go CLI at `api/cmd/fd-burst` (pure Go stdlib, zero new dependencies). It drains large `fd` persistent batches (`/v1/batches`) either against any temporary HTTP GPU endpoint running Hugging Face **Text Embeddings Inference (TEI)** (`deepvk/USER-bge-m3`) or on an ephemeral Google Colab GPU, then streams verified vectors back into `fd` (which backfills Valkey L2 and materializes `output_file_id`).

The original zero-dependency Python 3 worker, `fd_burst.py`, remains in this directory as a legacy/alternative implementation with the same HTTP provider behavior.

## Native Go CLI (recommended)

Build from the repository root (output stays in gitignored `api/dist/`):

```bash
make fd-burst          # -> api/dist/fd-burst
```

For live runs, enable persistent batches in the gitignored local `.env` (`FD_BATCH_ENABLED=true`) and restart `fd_api`; never commit `.env`. `FD_API_KEY` is read only from the environment (never argv or logs); the HTTP provider also accepts optional `TEI_API_KEY`.

```bash
export FD_API_KEY="<your-key>"

# Inspect batch/canary/miss counts without launching any provider:
api/dist/fd-burst --batch-id "$BATCH_ID" --dry-run

# HTTP provider (TEI /embed or OpenAI-compatible /v1/embeddings):
api/dist/fd-burst \
  --provider http \
  --batch-id "$BATCH_ID" \
  --tei-url "https://<your-endpoint>" \
  --tei-api tei \
  --chunk-size 32 \
  --concurrency 4 \
  --ingest-every 2000

# Colab provider: mandatory exact classification, GPU check, lock, CU budget, and deferred stop.
# Set FD_COLAB_BINARY / FD_COLAB_ADC_PATH or pass --colab-binary / --colab-adc-path; ADC is required.
export FD_COLAB_BINARY="colab"
export FD_COLAB_ADC_PATH="/path/to/colab-adc.json"
api/dist/fd-burst \
  --provider colab \
  --batch-id "$BATCH_ID" \
  --classification public_normative_only \
  --gpu auto \
  --max-cu 2.0 \
  --min-misses 1
```

Safety gates (see the repository `README.md` for the full flag table):

- **HTTP provider:** retries transient `429`/`502`/`503`/`504` and transport errors, embeds the 32 canaries first, stores only the canary records in memory, sends gzipped NDJSON ingests every `--ingest-every` misses, validates OpenAI `index` permutations, treats `409` + `completed` status as success, and requires final `status == "completed"` with `remaining_misses == 0`.
- **Colab provider:** fails closed unless `--classification` is exactly `public_normative_only` and requires explicit ADC configuration via `--colab-adc-path` or `FD_COLAB_ADC_PATH`; accepts GPU values `L4`/`T4`/`A100` or `auto` (`L4` then `T4` fallback) and rejects other values; injects ADC only into `colab` subprocesses; holds an exclusive host `flock`; parses `colab --auth=adc usage` before and after the VM; refuses when `Active assignments > 0` or balance < `--max-cu`; skips cleanly below `--min-misses` unless `--force`; always runs deferred `colab stop -s <session>` on success, error, or cancellation; requires `Active assignments: 0` and CU spent <= `--max-cu` after stop; and uses gzipped upload/exec/download rather than `colab ssh` or ngrok.

## Legacy Python worker (`fd_burst.py`)

`fd_burst.py` is a zero-dependency Python 3 stdlib worker that offloads large `fd` persistent batches (`/v1/batches`) to any temporary GPU endpoint running Hugging Face **Text Embeddings Inference (TEI)** (`deepvk/USER-bge-m3`), then streams verified vectors back into `fd` (which backfills Valkey L2 and materializes `output_file_id`).

## Safety Guarantees

- **Zero vendor lock-in:** works with any GPU provider (RunPod, Modal, Vast.ai, Lambda, or an internal GPU server) exposing TEI `/embed` or OpenAI `/v1/embeddings`.
- **Golden-Vector Parity Gate:** `fd` prepends 32 deterministic Russian/legal canary texts to `GET /v1/batches/:id/misses` and rejects `POST /v1/batches/:id/ingest` with `422 parity_mismatch` if `min_cosine < 0.9995` or `max_l2_diff > 0.002` — preventing silent vector-space corruption from FP16/ONNX/tokenizer mismatches.
- **Preemption-safe checkpoints:** `--ingest-every` (default `2000`) spools `/misses` to a temporary file (O(1) Python RAM even for 500K+ misses, closing the `/misses` HTTP socket before GPU work), retries transient `429/502/503/504`/transport errors, checkpoints vectors incrementally to `fd`'s WAL and Valkey, and verifies `status == "completed"` (`remaining_misses == 0`) before exiting `0`. If a spot GPU stops mid-job, simply re-run `fd_burst.py` and `/misses` only emits remaining texts.
- **No secrets in argv or logs:** `FD_API_KEY` (and optional `TEI_API_KEY`) are read strictly from environment variables.

## Quick Start

1. Enable persistent batches in `fd` (`FD_BATCH_ENABLED=true`).
2. Upload your JSONL file and create an external batch:

```bash
export FD_API_KEY="<your-key>"

FILE_ID=$(curl -sS -X POST http://127.0.0.1:8000/v1/files \
  -H "Authorization: Bearer $FD_API_KEY" \
  -F purpose=batch \
  -F file=@corpus.jsonl | jq -r .id)

BATCH_ID=$(curl -sS -X POST http://127.0.0.1:8000/v1/batches \
  -H "Authorization: Bearer $FD_API_KEY" \
  -H "Content-Type: application/json" \
  -d "{\"input_file_id\":\"$FILE_ID\",\"endpoint\":\"/v1/embeddings\",\"fd_options\":{\"execution_mode\":\"external\"}}" | jq -r .id)
```

3. Dry-run to inspect cache-deduplicated miss count:

```bash
python3 tools/burst/fd_burst.py --batch-id "$BATCH_ID" --dry-run
```

4. Start an ephemeral GPU TEI container using **matching TEI 1.9.4 + `--dtype float32`** (or verify BF16 parity; avoid raw FP16 if parity rejects it):

### Recipe A: RunPod GPU Pod (RTX 4090 / L4, Ada `89-1.9.4`)

```bash
# Container image on RunPod (Ada Lovelace RTX 4090 / L4):
#   ghcr.io/huggingface/text-embeddings-inference:89-1.9.4
# Start command:
#   --model-id deepvk/USER-bge-m3 --revision 0cc6cfe48e260fb0474c753087a69369e88709ae --dtype float32 --auto-truncate --max-batch-tokens 32768 --max-client-batch-size 64

python3 tools/burst/fd_burst.py \
  --fd-url http://127.0.0.1:8000 \
  --batch-id "$BATCH_ID" \
  --tei-url "https://<your-pod>-80.proxy.runpod.net" \
  --tei-api tei \
  --chunk-size 64 \
  --concurrency 8 \
  --ingest-every 2000
```

### Recipe B: Local / Internal TEI Verification

Raw `localhost:30080` is not exposed by the default stack. Start the opt-in local debugging overlay first:

```bash
docker compose -f docker-compose.yaml -f docker-compose.override.yaml -f docker-compose.debug.yaml up -d tei
```

```bash
python3 tools/burst/fd_burst.py \
  --fd-url http://127.0.0.1:8000 \
  --batch-id "$BATCH_ID" \
  --tei-url http://127.0.0.1:30080 \
  --tei-api tei \
  --chunk-size 4 \
  --concurrency 1
```

5. Download materialized OpenAI Batch JSONL results:

```bash
OUT_ID=$(curl -sS -H "Authorization: Bearer $FD_API_KEY" "http://127.0.0.1:8000/v1/batches/$BATCH_ID" | jq -r .output_file_id)
curl -sS -H "Authorization: Bearer $FD_API_KEY" "http://127.0.0.1:8000/v1/files/$OUT_ID/content" -o output.jsonl
```

## Offline Unit Tests

```bash
python3 -m unittest discover -s tools/burst -p 'test_*.py' -v
```

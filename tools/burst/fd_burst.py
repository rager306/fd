#!/usr/bin/env python3
"""Vendor-agnostic GPU burst worker CLI for fd persistent batches (/v1/batches).

Workflow:
  1. Streams golden canary texts + uncached unique texts from
     GET <fd-url>/v1/batches/<batch-id>/misses (NDJSON).
  2. Embeds them against any GPU TEI (or OpenAI-compatible) endpoint using
     identical deepvk/USER-bge-m3 weights (FP32 / BF16 parity-checked).
  3. Streams gzipped base64 float32 vectors back to
     POST <fd-url>/v1/batches/<batch-id>/ingest in checkpointed chunks.
     fd verifies the Golden-Vector Parity Gate before writing anything to Valkey.

Security:
  - Reads FD_API_KEY (and optional TEI_API_KEY) strictly from environment
    variables — never from CLI arguments.
  - Never logs secrets or raw input texts.
"""

from __future__ import annotations

import argparse
import base64
from concurrent.futures import ThreadPoolExecutor, as_completed
import gzip
import http.client
import json
import os
import random
import struct
import sys
import tempfile
import time
from typing import IO, Any, Iterator
import urllib.error
import urllib.request


def encode_float32_base64(vec: list[float]) -> str:
    """Encode a 1024-d float list to little-endian IEEE-754 float32 base64."""
    raw = struct.pack(f"<{len(vec)}f", *vec)
    return base64.b64encode(raw).decode("ascii")


def _retry_delay(attempt: int, base_delay: float = 0.5) -> float:
    return (base_delay * (2**attempt)) + random.uniform(0.0, base_delay * 0.5)


class _HTTPError(RuntimeError):
    """Sanitized HTTP failure carrying the upstream status code."""

    def __init__(self, message: str, status_code: int) -> None:
        super().__init__(message)
        self.status_code = status_code


def _error_metadata(body: str) -> str:
    """Extract bounded, non-sensitive structured error metadata only."""
    try:
        parsed = json.loads(body)
    except (ValueError, TypeError):
        return ""
    if not isinstance(parsed, dict):
        return ""
    err = parsed.get("error")
    if not isinstance(err, dict):
        return ""
    parts: list[str] = []
    for key in ("type", "code"):
        value = err.get(key)
        if isinstance(value, bool):
            continue
        if isinstance(value, (str, int)) and value != "":
            parts.append(f"error.{key}={str(value)[:64]}")
    return " ".join(parts)


def _sanitized_http_error(prefix: str, status_code: int, body: str) -> _HTTPError:
    meta = _error_metadata(body)
    suffix = f" ({meta})" if meta else ""
    return _HTTPError(f"{prefix} (HTTP {status_code}){suffix}", status_code)


def _build_request(
    url: str,
    *,
    method: str,
    headers: dict[str, str] | None = None,
    data: bytes | None = None,
    bearer_token: str = "",
) -> urllib.request.Request:
    req = urllib.request.Request(url, data=data, headers=dict(headers or {}), method=method)
    if bearer_token:
        req.add_unredirected_header("Authorization", f"Bearer {bearer_token}")
    return req


def _urlopen_with_retry(
    req: urllib.request.Request,
    timeout: float,
    max_retries: int = 3,
) -> bytes:
    last_err: Exception | None = None
    for attempt in range(max_retries + 1):
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return resp.read()
        except urllib.error.HTTPError as exc:
            try:
                body = exc.read().decode("utf-8", errors="replace")
            finally:
                exc.close()
            if exc.code in (429, 502, 503, 504) and attempt < max_retries:
                time.sleep(_retry_delay(attempt))
                last_err = _sanitized_http_error(f"HTTP {exc.code} from {req.full_url}", exc.code, body)
                continue
            raise _sanitized_http_error(f"HTTP {exc.code} from {req.full_url}", exc.code, body) from exc
        except (urllib.error.URLError, http.client.HTTPException, TimeoutError, OSError) as exc:
            if attempt < max_retries:
                time.sleep(_retry_delay(attempt))
                last_err = exc
                continue
            raise RuntimeError(f"Transport error calling {req.full_url}: {exc}") from exc
    raise RuntimeError(f"Request failed after retries: {last_err}")


def spool_misses(
    fd_url: str,
    batch_id: str,
    fd_api_key: str,
    timeout: float,
    max_retries: int = 3,
    retry_base_delay: float = 0.5,
) -> tuple[list[dict[str, str]], IO[str], int]:
    """Stream GET /v1/batches/<id>/misses with retry into an auto-deleted temp file.

    Returns (canaries, spooled_file, miss_count) so callers never hold 500K+
    misses in RAM and never keep the HTTP /misses socket open during GPU work.
    """
    url = f"{fd_url.rstrip('/')}/v1/batches/{batch_id}/misses"
    spool = tempfile.TemporaryFile(mode="w+t", encoding="utf-8")
    last_err: Exception | None = None
    try:
        for attempt in range(max_retries + 1):
            canaries: list[dict[str, str]] = []
            miss_count = 0
            spool.seek(0)
            spool.truncate(0)
            req = _build_request(
                url,
                method="GET",
                headers={"Accept": "application/x-ndjson"},
                bearer_token=fd_api_key,
            )
            try:
                with urllib.request.urlopen(req, timeout=timeout) as resp:
                    for raw_line in resp:
                        line = raw_line.decode("utf-8").strip()
                        if not line:
                            continue
                        rec = json.loads(line)
                        if rec.get("type") == "canary":
                            canaries.append(rec)
                        else:
                            spool.write(line + "\n")
                            miss_count += 1
                spool.flush()
                spool.seek(0)
                return canaries, spool, miss_count
            except urllib.error.HTTPError as exc:
                try:
                    body = exc.read().decode("utf-8", errors="replace")
                finally:
                    exc.close()
                if exc.code in (429, 502, 503, 504) and attempt < max_retries:
                    time.sleep(_retry_delay(attempt, retry_base_delay))
                    last_err = _sanitized_http_error("GET /misses failed", exc.code, body)
                    continue
                raise _sanitized_http_error("GET /misses failed", exc.code, body) from exc
            except (
                urllib.error.URLError,
                http.client.HTTPException,
                TimeoutError,
                OSError,
                json.JSONDecodeError,
                UnicodeDecodeError,
            ) as exc:
                if attempt < max_retries:
                    time.sleep(_retry_delay(attempt, retry_base_delay))
                    last_err = exc
                    continue
                raise RuntimeError(f"Stream/transport error calling {url}: {exc}") from exc
        raise RuntimeError(f"GET /misses failed after retries: {last_err}")
    except BaseException:
        spool.close()
        raise


def iter_spooled_windows(spool: IO[str], window_size: int) -> Iterator[list[dict[str, str]]]:
    """Yield bounded windows of miss records from a spooled NDJSON file."""
    step = max(window_size, 1)
    window: list[dict[str, str]] = []
    for raw_line in spool:
        line = raw_line.strip()
        if not line:
            continue
        window.append(json.loads(line))
        if len(window) >= step:
            yield window
            window = []
    if window:
        yield window


def embed_chunk_tei(
    tei_url: str,
    texts: list[str],
    tei_api: str,
    tei_api_key: str,
    model_id: str,
    timeout: float,
) -> list[str]:
    base = tei_url.rstrip("/")
    headers = {"Content-Type": "application/json"}

    if tei_api == "tei":
        endpoint = f"{base}/embed"
        payload: dict[str, Any] = {"inputs": texts, "normalize": True, "truncate": True}
    else:
        endpoint = f"{base}/v1/embeddings"
        payload = {"input": texts, "encoding_format": "base64"}
        if model_id:
            payload["model"] = model_id

    data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    req = _build_request(endpoint, method="POST", headers=headers, data=data, bearer_token=tei_api_key)
    raw = _urlopen_with_retry(req, timeout=timeout)
    parsed = json.loads(raw.decode("utf-8"))

    if tei_api == "tei":
        if not isinstance(parsed, list) or len(parsed) != len(texts):
            raise RuntimeError(f"TEI /embed returned {len(parsed) if isinstance(parsed, list) else type(parsed).__name__}, expected {len(texts)} vectors")
        return [encode_float32_base64(v) for v in parsed]

    items = parsed.get("data") if isinstance(parsed, dict) else None
    if not isinstance(items, list) or len(items) != len(texts):
        raise RuntimeError(f"OpenAI /v1/embeddings returned {len(items) if isinstance(items, list) else 'invalid'} items, expected {len(texts)}")
    indexed: list[tuple[int, dict[str, Any]]] = []
    for item in items:
        if not isinstance(item, dict):
            raise RuntimeError("OpenAI /v1/embeddings returned a non-object item")
        idx = item.get("index")
        if isinstance(idx, bool) or not isinstance(idx, int):
            raise RuntimeError("OpenAI /v1/embeddings returned an item with a missing or invalid index")
        indexed.append((idx, item))
    indexes = [idx for idx, _ in indexed]
    if len(set(indexes)) != len(indexes):
        raise RuntimeError("OpenAI /v1/embeddings returned duplicate item indexes")
    if any(idx < 0 or idx >= len(texts) for idx in indexes):
        raise RuntimeError("OpenAI /v1/embeddings returned an out-of-range item index")
    indexed.sort(key=lambda pair: pair[0])
    sorted_indexes = [idx for idx, _ in indexed]
    if sorted_indexes != list(range(len(texts))):
        raise RuntimeError("OpenAI /v1/embeddings returned a non-permutation index set")
    out: list[str] = []
    for item in (item for _, item in indexed):
        emb = item.get("embedding")
        if isinstance(emb, str):
            out.append(emb)
        elif isinstance(emb, list):
            out.append(encode_float32_base64(emb))
        else:
            raise RuntimeError("Unexpected embedding type in /v1/embeddings response")
    return out


def embed_records(
    records: list[dict[str, str]],
    tei_url: str,
    tei_api: str,
    tei_api_key: str,
    model_id: str,
    chunk_size: int,
    concurrency: int,
    timeout: float,
) -> list[dict[str, str]]:
    if not records:
        return []
    chunks = [records[i : i + chunk_size] for i in range(0, len(records), chunk_size)]
    results: list[list[dict[str, str]]] = [[] for _ in chunks]

    def _run_chunk(idx: int, chunk: list[dict[str, str]]) -> tuple[int, list[dict[str, str]]]:
        texts = [rec["text"] for rec in chunk]
        b64_vecs = embed_chunk_tei(tei_url, texts, tei_api, tei_api_key, model_id, timeout)
        out_chunk = [
            {
                "type": rec.get("type", "miss"),
                "digest": rec["digest"],
                "embedding": b64,
            }
            for rec, b64 in zip(chunk, b64_vecs, strict=True)
        ]
        return idx, out_chunk

    workers = max(1, min(concurrency, len(chunks)))
    with ThreadPoolExecutor(max_workers=workers) as pool:
        futures = [pool.submit(_run_chunk, idx, ch) for idx, ch in enumerate(chunks)]
        for fut in as_completed(futures):
            idx, out_chunk = fut.result()
            results[idx] = out_chunk

    merged: list[dict[str, str]] = []
    for part in results:
        merged.extend(part)
    return merged


def fetch_batch_status(
    fd_url: str,
    batch_id: str,
    fd_api_key: str,
    timeout: float,
) -> dict[str, Any]:
    url = f"{fd_url.rstrip('/')}/v1/batches/{batch_id}"
    req = _build_request(
        url,
        method="GET",
        headers={"Accept": "application/json"},
        bearer_token=fd_api_key,
    )
    resp_bytes = _urlopen_with_retry(req, timeout=timeout)
    parsed = json.loads(resp_bytes.decode("utf-8"))
    if not isinstance(parsed, dict):
        raise RuntimeError("GET /v1/batches returned a non-object response")
    return parsed


def post_ingest(
    fd_url: str,
    batch_id: str,
    fd_api_key: str,
    canary_vectors: list[dict[str, str]],
    miss_vectors: list[dict[str, str]],
    use_gzip: bool,
    timeout: float,
) -> dict[str, Any]:
    lines = [json.dumps(rec, separators=(",", ":")) for rec in (*canary_vectors, *miss_vectors)]
    raw = ("\n".join(lines) + "\n").encode("utf-8")
    headers = {"Content-Type": "application/x-ndjson"}
    body = raw
    if use_gzip:
        body = gzip.compress(raw, compresslevel=6)
        headers["Content-Encoding"] = "gzip"

    url = f"{fd_url.rstrip('/')}/v1/batches/{batch_id}/ingest"
    req = _build_request(url, method="POST", headers=headers, data=body, bearer_token=fd_api_key)
    try:
        resp_bytes = _urlopen_with_retry(req, timeout=timeout, max_retries=1)
    except _HTTPError as exc:
        if exc.status_code != 409:
            raise
        batch = fetch_batch_status(fd_url, batch_id, fd_api_key, timeout)
        if batch.get("status") == "completed":
            return {
                "status": "completed",
                "remaining_misses": 0,
                "output_file_id": batch.get("output_file_id", ""),
                "vectors_ingested": 0,
            }
        raise
    return json.loads(resp_bytes.decode("utf-8"))


def parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Run a vendor-agnostic GPU burst pass for an fd persistent batch (/v1/batches)."
    )
    parser.add_argument("--fd-url", default="http://127.0.0.1:8000", help="Base URL of fd API (default: http://127.0.0.1:8000)")
    parser.add_argument("--batch-id", required=True, help="Target batch_<hex> ID")
    parser.add_argument("--tei-url", default="", help="GPU TEI or OpenAI-compatible embeddings base URL (required unless --dry-run)")
    parser.add_argument("--tei-api", choices=("tei", "openai"), default="tei", help="Backend protocol: native TEI /embed (default) or OpenAI /v1/embeddings")
    parser.add_argument("--model", default="deepvk/USER-bge-m3", help="Model ID for --tei-api=openai")
    parser.add_argument("--chunk-size", type=int, default=32, help="Texts per GPU backend request (default: 32)")
    parser.add_argument("--concurrency", type=int, default=4, help="Parallel GPU requests (default: 4)")
    parser.add_argument("--ingest-every", type=int, default=2000, help="Checkpoint and ingest every N misses (default: 2000)")
    parser.add_argument("--timeout", type=float, default=60.0, help="HTTP timeout per request in seconds (default: 60)")
    parser.add_argument("--no-gzip", action="store_true", help="Disable gzip compression on POST /ingest")
    parser.add_argument("--dry-run", action="store_true", help="Fetch /misses counts only without calling GPU or ingesting")
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv if argv is not None else sys.argv[1:])
    fd_api_key = os.environ.get("FD_API_KEY", "").strip()
    if not fd_api_key:
        print("error: FD_API_KEY environment variable is required", file=sys.stderr)
        return 2
    if not args.dry_run and not args.tei_url.strip():
        print("error: --tei-url is required unless --dry-run is set", file=sys.stderr)
        return 2

    tei_api_key = os.environ.get("TEI_API_KEY", "").strip()
    started = time.monotonic()

    try:
        canaries, spool, total_misses = spool_misses(
            args.fd_url,
            args.batch_id,
            fd_api_key,
            timeout=max(args.timeout, 120.0),
        )
    except RuntimeError as exc:
        print(f"error: {' '.join(str(exc).split())}", file=sys.stderr)
        return 1
    try:
        try:
            print(f"[fd-burst] batch={args.batch_id} canaries={len(canaries)} misses={total_misses}")
            if args.dry_run:
                return 0
            if not canaries:
                print("error: /misses stream returned zero golden canaries", file=sys.stderr)
                return 1

            canary_vecs = embed_records(
                canaries,
                tei_url=args.tei_url,
                tei_api=args.tei_api,
                tei_api_key=tei_api_key,
                model_id=args.model,
                chunk_size=min(max(args.chunk_size, 1), 32),
                concurrency=1,
                timeout=args.timeout,
            )

            if total_misses == 0:
                last_summary = post_ingest(
                    args.fd_url,
                    args.batch_id,
                    fd_api_key,
                    canary_vecs,
                    [],
                    not args.no_gzip,
                    timeout=max(args.timeout, 120.0),
                )
                return _verify_completed_status(args.batch_id, last_summary)

            step = max(args.ingest_every, 1)
            total_ingested = 0
            last_summary = {}
            for window in iter_spooled_windows(spool, step):
                miss_vecs = embed_records(
                    window,
                    tei_url=args.tei_url,
                    tei_api=args.tei_api,
                    tei_api_key=tei_api_key,
                    model_id=args.model,
                    chunk_size=max(args.chunk_size, 1),
                    concurrency=max(args.concurrency, 1),
                    timeout=args.timeout,
                )
                last_summary = post_ingest(
                    args.fd_url,
                    args.batch_id,
                    fd_api_key,
                    canary_vecs,
                    miss_vecs,
                    not args.no_gzip,
                    timeout=max(args.timeout, 180.0),
                )
                total_ingested += int(last_summary.get("vectors_ingested", len(miss_vecs)))
                parity = last_summary.get("parity", {})
                elapsed = max(time.monotonic() - started, 0.001)
                print(
                    f"[fd-burst] progress={total_ingested}/{total_misses} "
                    f"rate={total_ingested/elapsed:.1f} texts/s "
                    f"parity_min_cos={parity.get('min_cosine', 0):.6f} "
                    f"remaining={last_summary.get('remaining_misses', '?')} "
                    f"status={last_summary.get('status', '?')}"
                )
                if last_summary.get("status") == "completed":
                    return _verify_completed_status(args.batch_id, last_summary)

            return _verify_completed_status(args.batch_id, last_summary)
        except RuntimeError as exc:
            print(f"error: {' '.join(str(exc).split())}", file=sys.stderr)
            return 1
    finally:
        spool.close()


def _verify_completed_status(batch_id: str, summary: dict[str, Any]) -> int:
    final_status = summary.get("status")
    remaining = summary.get("remaining_misses")
    if final_status != "completed" or (remaining is not None and int(remaining) != 0):
        print(
            f"error: batch {batch_id} did not complete "
            f"(status={final_status}, remaining_misses={remaining})",
            file=sys.stderr,
        )
        return 1
    print(
        f"[fd-burst] completed batch={batch_id} "
        f"status={final_status} "
        f"output_file_id={summary.get('output_file_id', '')}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

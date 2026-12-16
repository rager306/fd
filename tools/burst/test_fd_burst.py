#!/usr/bin/env python3
"""Offline unit tests for tools/burst/fd_burst.py using local loopback mock servers."""

from __future__ import annotations

import base64
import contextlib
import gzip
from http.server import BaseHTTPRequestHandler, HTTPServer
import io
import json
import os
import struct
import threading
import unittest

import fd_burst


def _det_vec(text: str, dim: int = 1024) -> list[float]:
    seed = sum(ord(c) for c in text) % 97 + 1
    val = 1.0 / (dim**0.5)
    return [val if (i + seed) % 2 == 0 else -val for i in range(dim)]


class BurstCLITest(unittest.TestCase):
    def setUp(self) -> None:
        self.ingested_batches: list[list[dict[str, str]]] = []
        self.fail_misses_first = 0
        self.truncate_misses_first = 0
        self.misses_attempts = 0
        self.expected_total_misses = 3
        self.serve_zero_misses = False
        outer = self

        class MockHandler(BaseHTTPRequestHandler):
            def log_message(self, fmt: str, *args: object) -> None:  # noqa: ARG002
                return

            def do_GET(self) -> None:  # noqa: N802
                if self.path == "/v1/batches/batch_test1234567890/misses":
                    if self.headers.get("Authorization") != "Bearer test-secret":
                        self.send_response(401)
                        self.end_headers()
                        return
                    outer.misses_attempts += 1
                    if outer.misses_attempts <= outer.fail_misses_first:
                        self.send_response(503)
                        self.end_headers()
                        self.wfile.write(b'{"error":{"code":"model_overloaded"}}')
                        return
                    if outer.misses_attempts <= outer.truncate_misses_first:
                        self.send_response(200)
                        self.send_header("Content-Type", "application/x-ndjson")
                        self.end_headers()
                        self.wfile.write(b'{"type":"canary","digest":"c1","text":"truncated')
                        return
                    lines = [{"type": "canary", "digest": "c1", "text": "canary text 1"}]
                    if not outer.serve_zero_misses:
                        lines.extend([
                            {"type": "miss", "digest": "m1", "text": "miss text 1"},
                            {"type": "miss", "digest": "m2", "text": "miss text 2"},
                            {"type": "miss", "digest": "m3", "text": "miss text 3"},
                        ])
                    payload = ("\n".join(json.dumps(x) for x in lines) + "\n").encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/x-ndjson")
                    self.end_headers()
                    self.wfile.write(payload)
                    return
                self.send_response(404)
                self.end_headers()

            def do_POST(self) -> None:  # noqa: N802
                length = int(self.headers.get("Content-Length", "0"))
                raw = self.rfile.read(length)
                if self.headers.get("Content-Encoding") == "gzip":
                    raw = gzip.decompress(raw)

                if self.path == "/embed":
                    body = json.loads(raw.decode("utf-8"))
                    vecs = [_det_vec(t) for t in body["inputs"]]
                    resp = json.dumps(vecs).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(resp)
                    return

                if self.path == "/v1/embeddings":
                    body = json.loads(raw.decode("utf-8"))
                    data = [
                        {"index": i, "embedding": fd_burst.encode_float32_base64(_det_vec(t))}
                        for i, t in enumerate(body["input"])
                    ]
                    resp = json.dumps({"data": data}).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(resp)
                    return

                if self.path == "/v1/batches/batch_test1234567890/ingest":
                    records = [json.loads(line) for line in raw.decode("utf-8").splitlines() if line.strip()]
                    outer.ingested_batches.append(records)
                    miss_seen = sum(
                        1
                        for batch in outer.ingested_batches
                        for rec in batch
                        if rec.get("type") == "miss"
                    )
                    remaining = max(outer.expected_total_misses - miss_seen, 0)
                    summary = {
                        "batch_id": "batch_test1234567890",
                        "status": "completed" if remaining == 0 else "in_progress",
                        "parity": {"checked": 1, "min_cosine": 1.0, "max_l2_diff": 0.0, "passed": True},
                        "vectors_ingested": sum(1 for r in records if r.get("type") == "miss"),
                        "remaining_misses": remaining,
                        "output_file_id": "file_out1234567890ab" if remaining == 0 else "",
                    }
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(json.dumps(summary).encode("utf-8"))
                    return

                self.send_response(404)
                self.end_headers()

        self.srv = HTTPServer(("127.0.0.1", 0), MockHandler)
        self.port = self.srv.server_port
        self.thread = threading.Thread(target=self.srv.serve_forever, daemon=True)
        self.thread.start()
        self.prev_key = os.environ.get("FD_API_KEY")
        os.environ["FD_API_KEY"] = "test-secret"

    def tearDown(self) -> None:
        self.srv.shutdown()
        self.srv.server_close()
        if self.prev_key is None:
            os.environ.pop("FD_API_KEY", None)
        else:
            os.environ["FD_API_KEY"] = self.prev_key

    def test_encode_float32_base64_roundtrip(self) -> None:
        vec = [0.25, -0.5, 1.0, 0.0]
        encoded = fd_burst.encode_float32_base64(vec)
        decoded = list(struct.unpack("<4f", base64.b64decode(encoded)))
        self.assertEqual(decoded, vec)

    def test_tei_chunked_ingest_with_gzip(self) -> None:
        base = f"http://127.0.0.1:{self.port}"
        rc = fd_burst.main([
            "--fd-url", base,
            "--batch-id", "batch_test1234567890",
            "--tei-url", base,
            "--tei-api", "tei",
            "--chunk-size", "2",
            "--ingest-every", "2",
            "--concurrency", "2",
        ])
        self.assertEqual(rc, 0)
        self.assertEqual(len(self.ingested_batches), 2)
        # Every partial ingest must include the golden canary header records.
        for chunk in self.ingested_batches:
            self.assertTrue(any(r["type"] == "canary" for r in chunk))

    def test_openai_protocol_and_dry_run(self) -> None:
        base = f"http://127.0.0.1:{self.port}"
        self.assertEqual(
            fd_burst.main(["--fd-url", base, "--batch-id", "batch_test1234567890", "--dry-run"]),
            0,
        )
        self.assertEqual(self.ingested_batches, [])

        rc = fd_burst.main([
            "--fd-url", base,
            "--batch-id", "batch_test1234567890",
            "--tei-url", base,
            "--tei-api", "openai",
            "--no-gzip",
        ])
        self.assertEqual(rc, 0)
        self.assertEqual(len(self.ingested_batches), 1)

    def test_spool_misses_retries_transient_503(self) -> None:
        self.fail_misses_first = 1
        base = f"http://127.0.0.1:{self.port}"
        rc = fd_burst.main([
            "--fd-url", base,
            "--batch-id", "batch_test1234567890",
            "--tei-url", base,
            "--tei-api", "tei",
            "--ingest-every", "2",
        ])
        self.assertEqual(rc, 0)
        self.assertEqual(self.misses_attempts, 2)
        self.assertEqual(len(self.ingested_batches), 2)

    def test_incomplete_final_status_returns_nonzero(self) -> None:
        # Simulate a batch where 4 misses were expected but /misses only yielded 3.
        self.expected_total_misses = 4
        base = f"http://127.0.0.1:{self.port}"
        err_buf = io.StringIO()
        with contextlib.redirect_stderr(err_buf):
            rc = fd_burst.main([
                "--fd-url", base,
                "--batch-id", "batch_test1234567890",
                "--tei-url", base,
                "--tei-api", "tei",
            ])
        self.assertEqual(rc, 1)
        self.assertIn("did not complete", err_buf.getvalue())

    def test_spool_misses_retries_truncated_ndjson_stream(self) -> None:
        self.truncate_misses_first = 1
        base = f"http://127.0.0.1:{self.port}"
        rc = fd_burst.main([
            "--fd-url", base,
            "--batch-id", "batch_test1234567890",
            "--tei-url", base,
            "--tei-api", "tei",
        ])
        self.assertEqual(rc, 0)
        self.assertEqual(self.misses_attempts, 2)

    def test_total_misses_zero_completes_via_canary_ingest(self) -> None:
        self.serve_zero_misses = True
        self.expected_total_misses = 0
        base = f"http://127.0.0.1:{self.port}"
        rc = fd_burst.main([
            "--fd-url", base,
            "--batch-id", "batch_test1234567890",
            "--tei-url", base,
            "--tei-api", "tei",
        ])
        self.assertEqual(rc, 0)
        self.assertEqual(len(self.ingested_batches), 1)
        self.assertEqual([r["type"] for r in self.ingested_batches[0]], ["canary"])


if __name__ == "__main__":
    unittest.main()

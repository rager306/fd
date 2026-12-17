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
from unittest import mock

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
        self.openai_index_mode: str | None = None
        self.ingest_conflict = False
        self.batch_status_override = "completed"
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
                if self.path == "/v1/batches/batch_test1234567890":
                    if self.headers.get("Authorization") != "Bearer test-secret":
                        self.send_response(401)
                        self.end_headers()
                        return
                    status = outer.batch_status_override
                    payload = {
                        "batch_id": "batch_test1234567890",
                        "status": status,
                        "output_file_id": "file_out1234567890ab" if status == "completed" else "",
                    }
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(json.dumps(payload).encode("utf-8"))
                    return
                if self.path == "/upstream-error":
                    self.send_response(400)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(
                        b'{"error":{"code":"invalid_input","type":"invalid_request_error",'
                        b'"message":"RAW SENSITIVE CUSTOMER TEXT 400"}}'
                    )
                    return
                if self.path == "/upstream-error-plain":
                    self.send_response(500)
                    self.end_headers()
                    self.wfile.write(b"RAW SENSITIVE CUSTOMER TEXT 500")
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
                    if outer.openai_index_mode == "reverse":
                        data = list(reversed(data))
                    elif outer.openai_index_mode == "missing_index":
                        del data[0]["index"]
                    elif outer.openai_index_mode == "duplicate_index":
                        data[1]["index"] = data[0]["index"]
                    elif outer.openai_index_mode == "bool_index":
                        data[0]["index"] = True
                    elif outer.openai_index_mode == "out_of_range":
                        data[0]["index"] = len(data)
                    resp = json.dumps({"data": data}).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(resp)
                    return

                if self.path == "/v1/batches/batch_test1234567890/ingest":
                    if outer.ingest_conflict:
                        self.send_response(409)
                        self.send_header("Content-Type", "application/json")
                        self.end_headers()
                        self.wfile.write(
                            b'{"error":{"code":"batch_already_completed","type":"conflict",'
                            b'"message":"SENSITIVE_INPUT_TEXT_LEAK"}}'
                        )
                        return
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

    def test_openai_embeddings_rejects_invalid_index_set(self) -> None:
        base = f"http://127.0.0.1:{self.port}"
        texts = ["text a", "text b", "text c"]
        for mode in ("missing_index", "duplicate_index", "bool_index", "out_of_range"):
            with self.subTest(mode=mode):
                self.openai_index_mode = mode
                with self.assertRaises(RuntimeError):
                    fd_burst.embed_chunk_tei(base, texts, "openai", "", "model", 5.0)

    def test_openai_embeddings_accepts_out_of_order_permutation(self) -> None:
        self.openai_index_mode = "reverse"
        base = f"http://127.0.0.1:{self.port}"
        texts = ["text a", "text b", "text c"]
        result = fd_burst.embed_chunk_tei(base, texts, "openai", "", "model", 5.0)
        expected = [fd_burst.encode_float32_base64(_det_vec(t)) for t in texts]
        self.assertEqual(result, expected)

    def test_post_ingest_409_completed_returns_completed_summary(self) -> None:
        self.ingest_conflict = True
        self.batch_status_override = "completed"
        base = f"http://127.0.0.1:{self.port}"
        canary = [{"type": "canary", "digest": "c1", "embedding": "AAAA"}]
        summary = fd_burst.post_ingest(
            base, "batch_test1234567890", "test-secret", canary, [], False, 5.0
        )
        self.assertEqual(
            summary,
            {
                "status": "completed",
                "remaining_misses": 0,
                "output_file_id": "file_out1234567890ab",
                "vectors_ingested": 0,
            },
        )

    def test_post_ingest_409_cancelled_reraises(self) -> None:
        self.ingest_conflict = True
        self.batch_status_override = "cancelled"
        base = f"http://127.0.0.1:{self.port}"
        canary = [{"type": "canary", "digest": "c1", "embedding": "AAAA"}]
        with self.assertRaises(fd_burst._HTTPError) as ctx:
            fd_burst.post_ingest(
                base, "batch_test1234567890", "test-secret", canary, [], False, 5.0
            )
        self.assertEqual(ctx.exception.status_code, 409)

    def test_urlopen_error_sanitizes_upstream_body(self) -> None:
        base = f"http://127.0.0.1:{self.port}"
        json_req = fd_burst.urllib.request.Request(f"{base}/upstream-error", method="GET")
        with self.assertRaises(RuntimeError) as ctx:
            fd_burst._urlopen_with_retry(json_req, timeout=5.0, max_retries=0)
        msg = str(ctx.exception)
        self.assertIn("HTTP 400", msg)
        self.assertIn("error.code=invalid_input", msg)
        self.assertIn("error.type=invalid_request_error", msg)
        self.assertNotIn("RAW SENSITIVE CUSTOMER TEXT 400", msg)

        plain_req = fd_burst.urllib.request.Request(f"{base}/upstream-error-plain", method="GET")
        with self.assertRaises(RuntimeError) as plain_ctx:
            fd_burst._urlopen_with_retry(plain_req, timeout=5.0, max_retries=0)
        plain_msg = str(plain_ctx.exception)
        self.assertIn("HTTP 500", plain_msg)
        self.assertNotIn("RAW SENSITIVE CUSTOMER TEXT 500", plain_msg)

    def test_main_catches_runtime_error_without_traceback_or_body_leak(self) -> None:
        self.ingest_conflict = True
        self.batch_status_override = "cancelled"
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
        stderr = err_buf.getvalue()
        self.assertNotIn("Traceback", stderr)
        self.assertNotIn("SENSITIVE_INPUT_TEXT_LEAK", stderr)
        self.assertEqual(len(stderr.strip().splitlines()), 1)

    def _run_two_window_completion(
        self, summary: dict[str, object]
    ) -> tuple[int, list[list[str]], int, str]:
        spool = io.StringIO(
            json.dumps({"type": "miss", "digest": "m1", "text": "miss one"}) + "\n"
            + json.dumps({"type": "miss", "digest": "m2", "text": "miss two"}) + "\n"
        )
        canaries = [{"type": "canary", "digest": "c1", "text": "canary one"}]
        embed_calls: list[list[str]] = []

        def fake_embed(records: list[dict[str, str]], **kwargs: object) -> list[dict[str, str]]:
            del kwargs
            embed_calls.append([r["digest"] for r in records])
            if len(embed_calls) > 2:
                raise RuntimeError("should not embed stale window")
            return [
                {
                    "type": r.get("type", "miss"),
                    "digest": r["digest"],
                    "embedding": "AAAA",
                }
                for r in records
            ]

        post_calls = 0

        def fake_post(*args: object, **kwargs: object) -> dict[str, object]:
            nonlocal post_calls
            del args, kwargs
            post_calls += 1
            return dict(summary)

        err_buf = io.StringIO()
        with (
            mock.patch.object(fd_burst, "spool_misses", return_value=(canaries, spool, 2)),
            mock.patch.object(fd_burst, "embed_records", side_effect=fake_embed),
            mock.patch.object(fd_burst, "post_ingest", side_effect=fake_post),
            contextlib.redirect_stderr(err_buf),
        ):
            rc = fd_burst.main([
                "--fd-url", "http://timeout.invalid",
                "--batch-id", "batch_test1234567890",
                "--tei-url", "http://timeout.invalid",
                "--tei-api", "tei",
                "--ingest-every", "1",
            ])
        return rc, embed_calls, post_calls, err_buf.getvalue()

    def test_main_stops_after_completed_summary_before_stale_window(self) -> None:
        rc, embed_calls, post_calls, _ = self._run_two_window_completion({
            "status": "completed",
            "remaining_misses": 0,
            "output_file_id": "file-out",
            "vectors_ingested": 0,
            "parity": {},
        })
        self.assertEqual(rc, 0)
        self.assertEqual(embed_calls, [["c1"], ["m1"]])
        self.assertEqual(post_calls, 1)

    def test_main_stops_after_completed_summary_with_remaining_misses_and_fails(self) -> None:
        rc, embed_calls, post_calls, stderr = self._run_two_window_completion({
            "status": "completed",
            "remaining_misses": 1,
        })
        self.assertEqual(rc, 1)
        self.assertEqual(embed_calls, [["c1"], ["m1"]])
        self.assertEqual(post_calls, 1)
        self.assertIn("did not complete", stderr)

    def test_cross_origin_redirect_does_not_forward_authorization(self) -> None:
        received_auth: list[str | None] = []

        class TargetHandler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:  # noqa: N802
                received_auth.append(self.headers.get("Authorization"))
                body = json.dumps({"status": "completed"}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, format: str, *args: object) -> None:
                del format, args

        target_srv = HTTPServer(("127.0.0.1", 0), TargetHandler)
        target_port = target_srv.server_address[1]
        target_thread = threading.Thread(target=target_srv.serve_forever, daemon=True)
        target_thread.start()

        class RedirectHandler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:  # noqa: N802
                self.send_response(302)
                self.send_header("Location", f"http://127.0.0.1:{target_port}/redirected")
                self.end_headers()

            def log_message(self, format: str, *args: object) -> None:
                del format, args

        redirect_srv = HTTPServer(("127.0.0.1", 0), RedirectHandler)
        redirect_port = redirect_srv.server_address[1]
        redirect_thread = threading.Thread(target=redirect_srv.serve_forever, daemon=True)
        redirect_thread.start()
        try:
            status = fd_burst.fetch_batch_status(
                f"http://127.0.0.1:{redirect_port}",
                "batch_test1234567890",
                "secret-fd-token",
                timeout=5.0,
            )
            self.assertEqual(status.get("status"), "completed")
            self.assertEqual(received_auth, [None])
        finally:
            redirect_srv.shutdown()
            redirect_srv.server_close()
            target_srv.shutdown()
            target_srv.server_close()


if __name__ == "__main__":
    unittest.main()

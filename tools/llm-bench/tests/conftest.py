"""Shared fixtures: a small tokenizer and corpus, and a mock control plane."""

from __future__ import annotations

import hashlib
import json
import random
import threading
import urllib.parse
from collections import Counter
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest
import zstandard
from tokenizers import Regex, Tokenizer, models, pre_tokenizers

WORDS = [f"{a}{b}{c}" for a in "bdfgklmnprst" for b in "aeiou" for c in "bdglmnprst"]


@pytest.fixture(scope="session")
def data_dir(tmp_path_factory):
    """The image data directory, with a word-level tokenizer: one token per word or blank line."""
    directory = tmp_path_factory.mktemp("data")
    vocab = {w: i for i, w in enumerate(["[UNK]", "\n\n", *WORDS])}
    tokenizer = Tokenizer(models.WordLevel(vocab, unk_token="[UNK]"))
    # "\n\n" is one token, like in the reference tokenizer
    tokenizer.pre_tokenizer = pre_tokenizers.Sequence(
        [pre_tokenizers.Split(Regex(r"\n+"), "isolated"), pre_tokenizers.Split(" ", "removed")]
    )
    tokenizer.save(str(directory / "tokenizer.json"))
    rng = random.Random(1)
    lines = []
    for _ in range(300):
        paragraphs = [" ".join(rng.choices(WORDS, k=rng.randint(20, 200))) for _ in range(20)]
        lines.append(json.dumps("\n\n".join(paragraphs)) + "\n")
    (directory / "corpus.jsonl.zst").write_bytes(zstandard.compress("".join(lines).encode()))
    return directory


class ControlPlane:
    """The source record endpoint, the inputs of a benchmark and the job artifact upload."""

    token = "job-token"
    page_size = 50

    def __init__(self):
        self.records: list[dict] = []  # newest first
        self.source_errors: list[int] = []  # statuses of the next source requests
        self.upload_errors: list[int] = []
        self.cut_pages = 0  # the next pages stop in the middle
        self.repeat_last = 0  # each page repeats this many records of the page before
        self.inputs: dict[str, bytes] = {}  # served by the last part of the path
        self.artifacts: dict[str, bytes] = {}
        self.uploads: list[bytes] = []
        self.upload_order: list[str] = []
        self.calls = Counter()
        plane = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def _reply(self, status: int, body: bytes = b"{}", send: int | None = None):
                self.send_response(status)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body[:send])

            def do_GET(self):
                url = urllib.parse.urlsplit(self.path)
                query = urllib.parse.parse_qs(url.query, strict_parsing=True) if url.query else {}
                plane.calls["source"] += 1
                if self.headers["Authorization"] != f"Bearer {plane.token}":
                    return self._reply(401)
                if plane.source_errors:
                    return self._reply(plane.source_errors.pop(0))
                if data := plane.inputs.get(url.path.rsplit("/", 1)[1]):
                    return self._reply(200, data)
                # an opaque cursor with characters that must be URL-encoded
                start = int(query["before"][0].removeprefix("c+&= ")) if query else 0
                end = start + plane.page_size
                page = {"items": plane.records[max(0, start - plane.repeat_last) : end]}
                if end < len(plane.records):
                    page["next_before"] = f"c+&= {end}"
                body = json.dumps(page).encode()
                if plane.cut_pages:
                    plane.cut_pages -= 1
                    return self._reply(200, body, send=len(body) * 2 // 3)
                self._reply(200, body)

            def do_PUT(self):
                data = self.rfile.read(int(self.headers["Content-Length"]))
                name = self.path.rsplit("/", 1)[1]
                plane.calls["upload"] += 1
                if self.headers["Authorization"] != f"Bearer {plane.token}":
                    return self._reply(401)
                if plane.upload_errors:
                    return self._reply(plane.upload_errors.pop(0))
                if self.headers["Content-SHA256"] != hashlib.sha256(data).hexdigest():
                    return self._reply(400)
                plane.artifacts[name] = data
                plane.uploads.append(data)
                plane.upload_order.append(name)
                self._reply(200)

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()


@pytest.fixture
def plane():
    p = ControlPlane()
    yield p
    p.server.shutdown()
    p.server.server_close()

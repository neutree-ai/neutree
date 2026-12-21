"""`llm-bench dataset extract`: the shape of real requests, filled with public text.

Request bodies are read one at a time, stay in memory, and are only used to compute salted hashes. Nothing from a
record except its token counts, its time and its position among shared prefixes leaves this module.
"""

from __future__ import annotations

import hashlib
import json
import os
import random
import tempfile
from array import array
from collections.abc import Iterable
from dataclasses import dataclass
from datetime import UTC, datetime

from llm_bench.common import EXIT_CONTENT_TOO_LARGE, EXIT_NO_MATCHING_REQUESTS, BenchError, log
from llm_bench.content import BLOCK_TOKENS, MAX_EXPANDED_BYTES, read_content, summarize, write_content
from llm_bench.controlplane import read_source, upload
from llm_bench.corpus import Filler, load_tokenizer, read_image_corpus
from llm_bench.fill import Shape, fill

DATA_DIR = "/opt/llm-bench/data"
BENCHMARK_USER_AGENT = "llm-bench/"  # sent by the platform's own benchmarks

# Prompts are hashed in small units. A block is a whole number of units, and that number is only known after the
# average characters per token is known, when the prompts themselves are gone.
UNIT_CHARS = 64
MAX_CHARS_PER_TOKEN = 16


# --- prompts --------------------------------------------------------------------------------------------------------


def _compact(value):
    """Replace long strings without spaces (images, files) by a digest: they are not text for the tokenizer."""
    if isinstance(value, dict):
        return {k: _compact(v) for k, v in value.items()}
    if isinstance(value, list):
        return [_compact(v) for v in value]
    if isinstance(value, str) and len(value) > 1024 and not any(c.isspace() for c in value[:1024]):
        return hashlib.sha256(value.encode("utf-8", "surrogatepass")).hexdigest()
    return value


def _dump(value) -> str:
    return json.dumps(_compact(value), sort_keys=True, ensure_ascii=False)


def _content_text(content) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        texts = (p.get("text") if isinstance(p, dict) else None for p in content)
        return "".join(t if isinstance(t, str) else _dump(p) for t, p in zip(texts, content, strict=True))
    return "" if content is None else _dump(content)


def render_prompt(body: str | None) -> str | None:
    """The prompt of a request body as one string, in the order a chat template uses. None: there is no prompt."""
    try:
        request = json.loads(body or "")
    except (ValueError, RecursionError):
        return None
    if not isinstance(request, dict):
        return None
    turns = next((request[k] for k in ("messages", "input", "prompt") if request.get(k)), None)
    if turns is None:
        return None
    parts = [_dump(request[k]) for k in ("tools", "functions") if request.get(k)]
    parts += [_content_text(request[k]) for k in ("system", "instructions") if request.get(k)]
    if isinstance(turns, list) and all(isinstance(t, dict) for t in turns):
        for turn in turns:
            rest = {k: v for k, v in turn.items() if k not in ("role", "content") and v}
            parts.append(f"<|{turn.get('role')}|>{_content_text(turn.get('content'))}{_dump(rest) if rest else ''}")
    else:
        parts.append(_content_text(turns))
    return "".join(parts)


def unit_hashes(text: str, salt: bytes, limit: int) -> array:
    """Hash i covers all text up to the end of unit i, so equal hashes mean equal prefixes."""
    hashes, previous = array("Q"), b""
    for i in range(min(len(text) // UNIT_CHARS, limit)):
        unit = text[i * UNIT_CHARS : (i + 1) * UNIT_CHARS].encode("utf-8", "surrogatepass")
        previous = hashlib.blake2b(previous + unit, key=salt, digest_size=8).digest()
        hashes.append(int.from_bytes(previous))
    return hashes


# --- records --------------------------------------------------------------------------------------------------------


@dataclass
class Row:
    time: datetime
    input_tokens: int
    output_tokens: int
    prompt_chars: int
    hashes: array | None  # None: nothing is known about the prefix


@dataclass
class Selection:
    rows: list[Row]  # oldest first
    truncated: bool
    excluded: int


def _row(record: dict, salt: bytes) -> Row:
    tokens = record["prompt_tokens"]
    prompt = None
    if not record.get("body_truncated") and not record.get("body_incomplete"):
        prompt = render_prompt(record.get("request_body"))
    return Row(
        time=datetime.fromisoformat(record["time"]).astimezone(UTC),
        input_tokens=tokens,
        output_tokens=record["completion_tokens"],
        prompt_chars=len(prompt or ""),
        hashes=None if prompt is None else unit_hashes(prompt, salt, tokens * MAX_CHARS_PER_TOKEN // UNIT_CHARS + 1),
    )


def select(records: Iterable[dict], max_requests: int) -> Selection:
    """The newest max_requests usable records. records are newest first."""
    salt = os.urandom(32)  # never stored, so the hashes cannot be linked to text or to another run
    rows: list[Row] = []
    excluded = tokens = 0
    truncated = False
    for record in records:
        if (record.get("user_agent") or "").startswith(BENCHMARK_USER_AGENT):
            excluded += 1
        elif (record.get("prompt_tokens") or 0) > 0 and (record.get("completion_tokens") or 0) > 0:
            if len(rows) == max_requests:
                truncated = True
                break
            rows.append(_row(record, salt))
            tokens += rows[-1].input_tokens
            if tokens > MAX_EXPANDED_BYTES:  # a token is at least one byte
                raise BenchError(
                    "The requests are too long for one dataset. Reduce the maximum number of requests.",
                    EXIT_CONTENT_TOO_LARGE,
                )
    rows.reverse()
    rows.sort(key=lambda r: r.time)
    return Selection(rows, truncated, excluded)


def to_shapes(rows: list[Row]) -> list[Shape]:
    known = [r for r in rows if r.hashes is not None]
    chars_per_token = sum(r.prompt_chars for r in known) / max(1, sum(r.input_tokens for r in known))
    units = max(1, round(BLOCK_TOKENS * chars_per_token / UNIT_CHARS))

    def block_ids(row: Row) -> list[int] | None:
        """The hash at the end of a block stands for all text up to there. Only full blocks can be shared."""
        if row.hashes is None:
            return None
        return list(row.hashes[units - 1 :: units][: row.input_tokens // BLOCK_TOKENS])

    return [
        Shape(r.input_tokens, r.output_tokens, block_ids(r), round((r.time - rows[0].time).total_seconds() * 1000))
        for r in rows
    ]


# --- command --------------------------------------------------------------------------------------------------------


def _iso(time: datetime) -> str:
    return time.isoformat(timespec="milliseconds").replace("+00:00", "Z")


def _env(name: str) -> str:
    value = os.environ.get(name, "").strip()
    if not value:
        raise BenchError(f"The environment variable {name} is not set.")
    return value


def extract_from_env() -> None:
    source_url, max_requests = _env("CONTROL_PLANE_DATASET_SOURCE_URL"), _env("DATASET_MAX_REQUESTS")
    artifact_url, token = _env("CONTROL_PLANE_ARTIFACT_URL"), _env("CONTROL_PLANE_ARTIFACT_TOKEN")
    if not max_requests.isdecimal() or int(max_requests) < 1:
        raise BenchError("DATASET_MAX_REQUESTS must be a positive number.")
    data_dir = os.environ.get("LLM_BENCH_DATA_DIR", DATA_DIR)

    selection = select(read_source(source_url, token), int(max_requests))
    rows = selection.rows
    log(f"read {len(rows)} requests, skipped {selection.excluded} benchmark requests")
    if not rows:
        raise BenchError("The time range has no usable request.", EXIT_NO_MATCHING_REQUESTS)

    # A random start: datasets extracted at different times should not contain the same text.
    corpus = read_image_corpus(os.path.join(data_dir, "corpus.jsonl.zst"), random.random())
    filler = Filler(load_tokenizer(os.path.join(data_dir, "tokenizer.json")), corpus)
    with tempfile.TemporaryDirectory() as directory:
        path = os.path.join(directory, "content")
        write_content(path, fill(to_shapes(rows), filler))
        summary = summarize(read_content(path), selection.excluded) | {
            "covered_start": _iso(rows[0].time),
            "covered_end": _iso(rows[-1].time),
            "truncated": selection.truncated,
        }
        with open(path, "rb") as f:
            upload(artifact_url, token, "content", f.read(), "application/zstd")
    upload(artifact_url, token, "dataset.json", json.dumps(summary).encode(), "application/json")

"""The content file of a dataset (zstd-compressed JSON lines, one request per line) and its summary."""

from __future__ import annotations

import bisect
import hashlib
import json
import math
import os
import tempfile
from collections.abc import Iterable, Iterator
from dataclasses import asdict, dataclass

import zstandard

from llm_bench.common import EXIT_CONTENT_TOO_LARGE, BenchError

BLOCK_TOKENS = 512
MAX_CONTENT_BYTES = 20 << 20
MAX_EXPANDED_BYTES = 128 << 20

_TOO_LARGE = "The dataset content is larger than {} MiB{}. Reduce the maximum number of requests."


@dataclass
class Request:
    text: str
    input_tokens: int
    output_tokens: int
    shared_prefix_tokens: int | None = None
    timestamp_ms: int | None = None


def write_content(path: str, requests: Iterable[Request]) -> None:
    """Write the requests one by one. The same requests always give the same bytes."""
    with tempfile.TemporaryFile() as expanded, open(path, "wb") as out:
        size = 0
        for request in requests:
            line = (json.dumps(asdict(request), ensure_ascii=False, separators=(",", ":")) + "\n").encode()
            size += len(line)
            if size > MAX_EXPANDED_BYTES:
                raise BenchError(
                    _TOO_LARGE.format(MAX_EXPANDED_BYTES >> 20, " before compression"), EXIT_CONTENT_TOO_LARGE
                )
            expanded.write(line)
        expanded.seek(0)
        # The long window finds a shared prefix again far back in the file.
        params = zstandard.ZstdCompressionParameters.from_level(19, source_size=size, window_log=27, enable_ldm=True)
        zstandard.ZstdCompressor(compression_params=params).copy_stream(expanded, out, size=size)
    if os.path.getsize(path) > MAX_CONTENT_BYTES:
        raise BenchError(_TOO_LARGE.format(MAX_CONTENT_BYTES >> 20, ""), EXIT_CONTENT_TOO_LARGE)


def read_content(path: str) -> Iterator[Request]:
    with open(path, "rb") as f, zstandard.ZstdDecompressor(max_window_size=1 << 27).stream_reader(f) as reader:
        pending = b""
        while chunk := reader.read(1 << 20):
            *lines, pending = (pending + chunk).split(b"\n")
            for line in lines:
                yield Request(**json.loads(line))


def file_identity(path: str) -> dict:
    with open(path, "rb") as f:
        return {"content_sha256": hashlib.file_digest(f, "sha256").hexdigest(), "content_size": os.path.getsize(path)}


def token_stats(values: list[int]) -> dict:
    """Percentiles are nearest-rank: pN is the ceil(n * N / 100)-th smallest value."""
    ordered = sorted(values)
    return {
        "mean": round(sum(ordered) / len(ordered), 1),
        "p50": ordered[math.ceil(len(ordered) * 50 / 100) - 1],
        "p90": ordered[math.ceil(len(ordered) * 90 / 100) - 1],
        "max": ordered[-1],
    }


def histogram(values: list[int]) -> dict:
    """counts[i] is the number of values in [edges[i], edges[i+1]).

    The edges are round(2 ** (k / 4)), so four bins per doubling, from the bin of the smallest value to the bin of the
    largest. The grid does not depend on the data, so the histograms of two datasets can be compared.
    """
    grid = sorted({round(2 ** (k / 4)) for k in range(4 * max(values).bit_length() + 1)})
    first, last = (bisect.bisect_right(grid, v) - 1 for v in (min(values), max(values)))
    counts = [0] * (last - first + 1)
    for v in values:
        counts[bisect.bisect_right(grid, v) - 1 - first] += 1
    return {"edges": grid[first : last + 2], "counts": counts}


def summarize(requests: Iterable[Request], excluded_requests: int = 0) -> dict:
    """The dataset summary. The builtin and the extracted datasets both use this function."""
    rows = [(r.input_tokens, r.output_tokens, r.shared_prefix_tokens) for r in requests]
    inputs, outputs = [r[0] for r in rows], [r[1] for r in rows]
    shared = [r[2] for r in rows if r[2] is not None]
    return {
        "requests": len(rows),
        "input_tokens": token_stats(inputs),
        "output_tokens": token_stats(outputs),
        "input_histogram": histogram(inputs),
        "output_histogram": histogram(outputs),
        "shared_prefix_ratio": round(sum(shared) / sum(inputs), 4) if shared else None,
        "prefix_unknown_requests": len(rows) - len(shared),
        "excluded_requests": excluded_requests,
    }

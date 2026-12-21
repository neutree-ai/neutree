"""One AIPerf process per level, and the metrics from the request records that it writes."""

from __future__ import annotations

import json
import math
import os
import re
import signal
import subprocess
import time
from collections import Counter
from collections.abc import Callable
from dataclasses import dataclass

from llm_bench import aiperf_launch
from llm_bench.common import BenchError, data_dir, log
from llm_bench.target import USER_AGENT, Target, error_message

AIPERF_PYTHON = "/opt/llm-bench/aiperf/bin/python"
KILL_AFTER_SECONDS = 600  # on top of the level timeout: start, dataset load and export of AIPerf
POLL_SECONDS = 1
PROGRESS_SECONDS = 5
CONCURRENCY_PER_WORKER = 128  # one process falls behind at high rates, and that would look like a slow endpoint


@dataclass
class Record:
    start_ns: int
    end_ns: int
    ttft_ms: float | None = None
    tpot_ms: float | None = None
    input_tokens: int | None = None
    output_tokens: int | None = None
    cached_tokens: int | None = None
    error: tuple[int | None, str] | None = None  # HTTP status and message


def _error(error: dict) -> tuple[int | None, str]:
    """HTTP status and message. Without a status, AIPerf reports the Python exception of its HTTP client."""
    code, kind = error.get("code"), error.get("type") or ""
    if isinstance(code, int) and 400 <= code <= 599:
        return code, error_message(error.get("message") or kind)
    if "Timeout" in kind:
        return None, "The endpoint did not answer in time."
    if kind.startswith("ClientConnector"):
        return None, "Could not connect to the endpoint."
    if kind.startswith(("Client", "Server", "Connection")):
        return None, "The connection was closed before the answer was complete."
    return None, error_message(error.get("message") or kind)


class RecordFile:
    """The request records of a level. AIPerf appends to the file about once per second while it runs."""

    def __init__(self, path: str, target: Target, records: list[Record]):
        self._path, self._target, self._records = path, target, records
        self._offset = 0

    def read_new(self) -> None:
        try:
            with open(self._path, "rb") as f:
                f.seek(self._offset)
                for line in f:
                    if not line.endswith(b"\n"):  # still being written
                        break
                    self._offset += len(line)
                    if record := self._parse(json.loads(line)):
                        self._records.append(record)
        except FileNotFoundError:
            pass

    def _parse(self, line: dict) -> Record | None:
        meta, metrics, error = line["metadata"], line.get("metrics") or {}, line.get("error")
        if meta.get("was_cancelled"):  # in flight when the time of the level was over
            return None
        record = Record(meta["request_start_ns"], meta["request_end_ns"])
        if error:
            status, message = _error(error)
            record.error = status, self._target.scrub(message)[:300]
            return record

        def value(name: str):
            return (metrics.get(name) or {}).get("value")

        record.ttft_ms = value("time_to_first_token")
        # (last token - first token) / (output tokens - 1)
        record.tpot_ms = value("inter_token_latency")
        record.input_tokens = value("usage_prompt_tokens")
        record.output_tokens = value("usage_completion_tokens")
        record.cached_tokens = value("usage_prompt_cache_read_tokens")
        return record


def percentile(ordered: list[float], p: float) -> float:
    """Linear interpolation, as in AIPerf."""
    position = (len(ordered) - 1) * p / 100
    low = int(position)
    high = min(low + 1, len(ordered) - 1)
    return ordered[low] + (ordered[high] - ordered[low]) * (position - low)


def _latency(values: list[float | None]) -> dict | None:
    ordered = sorted(v for v in values if v is not None)
    if not ordered:
        return None
    stats = {"mean": sum(ordered) / len(ordered)} | {f"p{p}": percentile(ordered, p) for p in (50, 90, 99)}
    return {k: round(v, 3) for k, v in stats.items()}


def _sum_and_mean(values: list[int | None]) -> tuple[int | None, float | None]:
    known = [v for v in values if v is not None]
    return (sum(known), round(sum(known) / len(known), 1)) if known else (None, None)


def most_common_error(records: list[Record]) -> dict | None:
    """Messages that differ only in numbers count as the same error."""
    errors = [r.error for r in records if r.error]
    if not errors:
        return None
    kinds = Counter((status, re.sub(r"\d+", "0", message)) for status, message in errors)
    kind, count = kinds.most_common(1)[0]
    status, message = next(e for e in errors if (e[0], re.sub(r"\d+", "0", e[1])) == kind)
    return {"status": status, "message": message, "count": count}


def metrics(records: list[Record]) -> dict:
    """The metric fields of a finished level."""
    done = [r for r in records if not r.error]
    result = {"error": most_common_error(records)}
    if not done:
        return result
    seconds = (max(r.end_ns for r in records) - min(r.start_ns for r in records)) / 1e9
    _, input_mean = _sum_and_mean([r.input_tokens for r in done])
    output_sum, output_mean = _sum_and_mean([r.output_tokens for r in done])
    cache_reported = [r for r in done if r.cached_tokens is not None and r.input_tokens]
    return result | {
        "duration_seconds": round(seconds, 3),
        "output_tokens_per_second": round(output_sum / seconds, 3) if output_sum is not None and seconds else None,
        "requests_per_second": round(len(done) / seconds, 3) if seconds else None,
        "ttft_ms": _latency([r.ttft_ms for r in done]),
        "tpot_ms": _latency([r.tpot_ms for r in done]),
        "input_tokens_mean": input_mean,
        "output_tokens_mean": output_mean,
        "cache_hit_ratio": round(
            sum(r.cached_tokens for r in cache_reported) / sum(r.input_tokens for r in cache_reported), 4
        )
        if cache_reported
        else None,
    }


def _command(target: Target, requests_file: str, output: str, concurrency: int, requests: int, timeout: int) -> list:
    workers = math.ceil(concurrency / CONCURRENCY_PER_WORKER)
    # -I: a Ray job can have a PYTHONPATH with other versions of the packages.
    return [
        *(os.environ.get("LLM_BENCH_AIPERF_PYTHON", AIPERF_PYTHON), "-I", aiperf_launch.__file__, "profile"),
        *("--url", target.base_url, "--model", target.model, "--api-key", aiperf_launch.KEY_PLACEHOLDER),
        *("--endpoint-type", "chat", "--streaming", "--header", f"User-Agent:{USER_AGENT}"),
        *("--use-server-token-count", "--extra-inputs", "ignore_eos:true", "--use-legacy-max-tokens"),
        *("--input-file", requests_file, "--custom-dataset-type", "single_turn"),
        *("--dataset-sampling-strategy", "sequential", "--tokenizer", data_dir()),
        *("--concurrency", str(concurrency), "--request-count", str(requests), "--workers-max", str(workers)),
        *("--benchmark-duration", str(timeout), "--benchmark-grace-period", "0"),
        *("--artifact-dir", output, "--export-level", "records", "--ui-type", "none"),
        *("--no-server-metrics", "--no-gpu-telemetry"),
    ]


def _environment(target: Target, directory: str) -> dict:
    env = {k: v for k, v in os.environ.items() if not k.startswith(("CONTROL_PLANE_", "AIPERF_"))}
    return env | {
        aiperf_launch.KEY_VARIABLE: target.api_key,
        # All files of AIPerf, also its caches, are deleted with the directory of the level.
        "HOME": directory,
        "TMPDIR": directory,
        "AIPERF_DATASET_MMAP_CACHE_ENABLED": "false",
        # AIPerf would stop when nothing arrives for 10 minutes. The level timeout is the only limit.
        "AIPERF_RECORD_PROGRESS_STALL_TIMEOUT": "0",
        "HF_HUB_OFFLINE": "1",
        "TRANSFORMERS_OFFLINE": "1",
    }


def _log_errors(path: str, target: Target) -> None:
    with open(path, encoding="utf-8", errors="replace") as f:
        lines = [target.scrub(line.strip())[:300] for line in f if " ERROR " in line or "Reason:" in line]
    for line in lines[:10]:
        log(f"aiperf: {line}")


def _kill(process: subprocess.Popen) -> int:
    try:
        os.killpg(process.pid, signal.SIGKILL)  # also the child processes that a crash leaves behind
    except (ProcessLookupError, PermissionError):  # macOS returns EPERM for a group that has already ended
        pass
    return process.wait()


def _check_access(records: list[Record]) -> None:
    """The gateway accepted the key before, so a rejection means that the benchmark was ended from outside. All other
    requests would be rejected too, at full speed."""
    for record in records:
        if record.error and record.error[0] in (401, 403):
            raise BenchError(f"The gateway no longer accepts the key of this benchmark: HTTP {record.error[0]}.")


def run_level(
    target: Target,
    requests_file: str,
    concurrency: int,
    requests: int,
    timeout: int,
    records: list[Record],
    on_progress: Callable[[], None],
) -> None:
    """Run one level to its end or its timeout. Finished requests are added to records, also when this raises."""
    directory = os.path.dirname(requests_file)
    output, log_file = os.path.join(directory, "out"), os.path.join(directory, "aiperf.log")
    file = RecordFile(os.path.join(output, "profile_export.jsonl"), target, records)
    command = _command(target, requests_file, output, concurrency, requests, timeout)
    start = last_progress = time.monotonic()
    with open(log_file, "wb") as out:
        process = subprocess.Popen(
            command, env=_environment(target, directory), stdout=out, stderr=out, start_new_session=True
        )
    try:
        while process.poll() is None:
            if time.monotonic() - start > timeout + KILL_AFTER_SECONDS:
                log(f"AIPerf did not stop {KILL_AFTER_SECONDS} seconds after the level timeout, stopping it")
                break
            try:
                process.wait(POLL_SECONDS)
            except subprocess.TimeoutExpired:
                file.read_new()
                _check_access(records)
                if time.monotonic() - last_progress >= PROGRESS_SECONDS:
                    last_progress = time.monotonic()
                    on_progress()
    finally:
        code = _kill(process)
        file.read_new()
    _check_access(records)
    if len(records) < requests and time.monotonic() - start < timeout:
        _log_errors(log_file, target)
        memory = " It may have run out of memory." if code == -signal.SIGKILL else ""
        raise BenchError(f"The load generator stopped unexpectedly at concurrency {concurrency}.{memory}")

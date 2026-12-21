"""`llm-bench run`: benchmark an endpoint at several concurrencies with the requests of a dataset."""

from __future__ import annotations

import hashlib
import json
import os
import secrets
import shutil
import signal
import sys
import tempfile
from dataclasses import dataclass

from llm_bench.common import (
    EXIT_DATASET_UNAVAILABLE,
    EXIT_NO_SUCCESSFUL_REQUESTS,
    EXIT_REQUESTS_TOO_LONG,
    BenchError,
    env,
    log,
)
from llm_bench.content import read_content
from llm_bench.controlplane import read_input, upload
from llm_bench.load import Record, metrics, run_level
from llm_bench.target import Target

EXIT_STOPPED = 128 + signal.SIGTERM
# The engine also counts the marker line (at most 14 tokens) and the chat template (3 to about 75 tokens, gpt-oss has
# the longest known default).
EXTRA_INPUT_TOKENS = 128
MAX_REQUEST_FILE_BYTES = 256 << 20
PROGRESS_UPLOAD_TIMEOUT_SECONDS = 10
# Ray kills a job 3 seconds after SIGTERM.
STOP_UPLOAD_TIMEOUT_SECONDS = 2

REFUSED = BenchError("The control plane refused the benchmark job. The benchmark may have been cancelled or deleted.")

EMPTY_METRICS = dict.fromkeys(
    (
        "duration_seconds",
        "output_tokens_per_second",
        "requests_per_second",
        "ttft_ms",
        "tpot_ms",
        "input_tokens_mean",
        "output_tokens_mean",
        "cache_hit_ratio",
        "error",
    )
)


class Stopped(BaseException):
    """SIGTERM. Not an Exception, so no retry loop catches it."""


# --- requests -------------------------------------------------------------------------------------------------------


@dataclass
class Row:
    """A dataset row as the end of an AIPerf line. The line starts with the prefix marker, which changes per round."""

    rest: bytes
    tokens: int

    @classmethod
    def of(cls, text: str, input_tokens: int, output_tokens: int) -> Row:
        rest = f'{json.dumps(text, ensure_ascii=False)[1:]},"output_length":{output_tokens}}}\n'
        return cls(rest.encode(), input_tokens + output_tokens)


def _line_start(marker: str) -> bytes:
    return f'{{"text":"[{marker}]\\n'.encode()


def new_marker() -> str:
    return secrets.token_hex(6)


def request_file_size(rows: list[Row], count: int) -> int:
    rounds, rest = divmod(count, len(rows))
    sizes = [len(r.rest) for r in rows]
    return count * len(_line_start(new_marker())) + rounds * sum(sizes) + sum(sizes[:rest])


def write_requests(path: str, rows: list[Row], count: int) -> None:
    """The requests of one level: the rows in order, from the start again when they are used up."""
    with open(path, "wb") as f:
        for i in range(count):
            if i % len(rows) == 0:
                start = _line_start(new_marker())
            f.write(start + rows[i % len(rows)].rest)


# --- result ---------------------------------------------------------------------------------------------------------


class Report:
    """The content of result.json, which is status.levels of the benchmark: progress and result in one."""

    def __init__(self, levels: list[dict], artifact_url: str, token: str):
        self.levels = [
            {
                "concurrency": level["concurrency"],
                "requests": level["requests"],
                "state": "waiting",
                "succeeded": 0,
                "failed": 0,
                "skipped_too_long": 0,
                **EMPTY_METRICS,
            }
            for level in levels
        ]
        self._url, self._token = artifact_url, token
        self._running: tuple[dict, list[Record]] | None = None
        self._uploaded = b""
        self._problem = ""

    def start(self, index: int) -> list[Record]:
        level, records = self.levels[index], []
        level["state"] = "running"
        self._running = level, records
        return records

    def finish(self) -> dict:
        self._count()
        level, records = self._running
        self._running = None
        if len(records) < level["requests"]:
            level["state"] = "timed_out"
        else:
            level["state"] = "completed" if level["succeeded"] else "failed"
        level |= metrics(records)
        return level

    def _count(self) -> None:
        if self._running:
            level, records = self._running
            level["failed"] = sum(r.error is not None for r in records)
            level["succeeded"] = len(records) - level["failed"]

    def upload(self, attempts: int | None = None, timeout: float | None = None) -> None:
        self._count()
        data = json.dumps(self.levels).encode()
        if data != self._uploaded:
            limits = {"timeout": timeout} if timeout else {}
            upload(self._url, self._token, "result.json", data, "application/json", attempts, **limits)
            self._uploaded = data

    def try_upload(self, timeout: float = PROGRESS_UPLOAD_TIMEOUT_SECONDS) -> None:
        """An upload before the last one. The next one also contains this state, so a failure is only logged."""
        try:
            self.upload(1, timeout)
            self._problem = ""
        except BenchError as e:
            if str(e) != self._problem:
                log(str(e))
            self._problem = str(e)


# --- command --------------------------------------------------------------------------------------------------------


def _read_rows(url: str, token: str, sha256: str, directory: str) -> list[Row]:
    gone = BenchError("The dataset was deleted or its content has changed.", EXIT_DATASET_UNAVAILABLE)
    content = read_input(f"{url}/content", token, "read the dataset", {403: REFUSED, 410: gone})
    if hashlib.sha256(content).hexdigest() != sha256:
        raise BenchError("The dataset content does not have the expected sha256.")
    path = os.path.join(directory, "content")
    with open(path, "wb") as f:
        f.write(content)
    return [Row.of(r.text, r.input_tokens, r.output_tokens) for r in read_content(path)]


def _fitting_rows(report: Report, rows: list[Row], context_length: int | None) -> list[Row]:
    fitting = [r for r in rows if context_length is None or r.tokens + EXTRA_INPUT_TOKENS <= context_length]
    for level in report.levels:
        level["skipped_too_long"] = len(rows) - len(fitting)
    if not fitting:
        raise BenchError(
            f"No request of the dataset fits in the context length of the model, {context_length} tokens. "
            f"The shortest request needs {min(r.tokens for r in rows)} tokens for its input and output, "
            f"plus {EXTRA_INPUT_TOKENS} tokens for the chat template.",
            EXIT_REQUESTS_TOO_LONG,
        )
    return fitting


def _failure(level: dict, timeout: int) -> str:
    where = f"No request succeeded at concurrency {level['concurrency']}"
    if error := level["error"]:
        status = f"HTTP {error['status']}: " if error["status"] else ""
        return f"{where}. The most common error: {status}{error['message']}"
    return f"{where} within the level timeout of {timeout} seconds."


def _run_levels(report: Report, params: dict, rows: list[Row], directory: str) -> None:
    target = Target(params["base_url"].rstrip("/"), params["api_key"], params["model"])
    timeout = params["level_timeout_seconds"]
    # Some engines do not report the length, but the control plane can know it.
    fitting = _fitting_rows(report, rows, target.wait_until_ready() or params.get("max_model_len"))
    log(f"the endpoint is ready; {len(rows) - len(fitting)} of {len(rows)} dataset requests are too long")
    for level in report.levels:
        if request_file_size(fitting, level["requests"]) > MAX_REQUEST_FILE_BYTES:
            raise BenchError(
                f"The {level['requests']} requests at concurrency {level['concurrency']} are larger than "
                f"{MAX_REQUEST_FILE_BYTES >> 20} MiB. Reduce the number of requests."
            )

    for i, level in enumerate(report.levels):
        records = report.start(i)
        report.try_upload()
        log(f"concurrency {level['concurrency']}: {level['requests']} requests")
        level_directory = os.path.join(directory, str(i))
        os.mkdir(level_directory)
        path = os.path.join(level_directory, "requests.jsonl")
        write_requests(path, fitting, level["requests"])
        run_level(target, path, level["concurrency"], level["requests"], timeout, records, report.try_upload)
        report.finish()
        shutil.rmtree(level_directory, ignore_errors=True)
        log(f"concurrency {level['concurrency']}: {level['state']}, {level['succeeded']} ok, {level['failed']} failed")
        if not level["succeeded"]:
            if i == 0:
                raise BenchError(_failure(level, timeout), EXIT_NO_SUCCESSFUL_REQUESTS)
            break
        if i + 1 < len(report.levels):
            report.try_upload()


def run_from_env() -> None:
    url, token = env("CONTROL_PLANE_BENCHMARK_URL").rstrip("/"), env("CONTROL_PLANE_ARTIFACT_TOKEN")
    artifact_url = env("CONTROL_PLANE_ARTIFACT_URL")
    report = None

    def stop(*_):
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        raise Stopped

    signal.signal(signal.SIGTERM, stop)
    with tempfile.TemporaryDirectory(prefix="llm-bench-") as directory:
        try:
            params = json.loads(read_input(f"{url}/run", token, "read the benchmark parameters", {403: REFUSED}))
            report = Report(params["levels"], artifact_url, token)
            rows = _read_rows(url, token, params["content_sha256"], directory)
            try:
                _run_levels(report, params, rows, directory)
            except Exception:
                try:
                    report.upload()
                except BenchError as e:
                    log(str(e))
                raise
            report.upload()
        except Stopped:
            if report:
                report.try_upload(STOP_UPLOAD_TIMEOUT_SECONDS)
            log("The benchmark was stopped.")
            sys.exit(EXIT_STOPPED)

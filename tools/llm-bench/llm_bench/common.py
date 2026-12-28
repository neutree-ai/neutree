"""Exit codes, errors, logging and the environment."""

from __future__ import annotations

import os
import sys

DATA_DIR = "/opt/llm-bench/data"
BENCHMARK_USER_AGENT = "llm-bench/"  # sent by the platform's own benchmarks

# The control plane maps the exit code to the failure reason of the dataset or the benchmark.
EXIT_FAILED = 1
EXIT_NO_MATCHING_REQUESTS = 3
EXIT_CONTENT_TOO_LARGE = 4
EXIT_NOT_CONFIGURED = 5
EXIT_REQUESTS_TOO_LONG = 10
EXIT_ENDPOINT_UNREACHABLE = 11
EXIT_NO_SUCCESSFUL_REQUESTS = 12
EXIT_DATASET_UNAVAILABLE = 13


class BenchError(Exception):
    """A failure whose message is shown to the user."""

    def __init__(self, message: str, exit_code: int = EXIT_FAILED):
        super().__init__(message)
        self.exit_code = exit_code


def log(message: str) -> None:
    print(message, file=sys.stderr, flush=True)


def env(name: str) -> str:
    value = os.environ.get(name, "").strip()
    if not value:
        raise BenchError(f"The environment variable {name} is not set.")
    return value


def data_dir() -> str:
    return os.environ.get("LLM_BENCH_DATA_DIR", DATA_DIR)

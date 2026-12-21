"""Exit codes, errors and logging."""

from __future__ import annotations

import sys

# The control plane maps the exit code to the failure reason of the dataset.
EXIT_FAILED = 1
EXIT_NO_MATCHING_REQUESTS = 3
EXIT_CONTENT_TOO_LARGE = 4
EXIT_NOT_CONFIGURED = 5


class BenchError(Exception):
    """A failure whose message is shown to the user."""

    def __init__(self, message: str, exit_code: int = EXIT_FAILED):
        super().__init__(message)
        self.exit_code = exit_code


def log(message: str) -> None:
    print(message, file=sys.stderr, flush=True)

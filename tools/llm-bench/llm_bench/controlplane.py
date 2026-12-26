"""HTTP calls of a job to the control plane: read inputs, upload artifacts (docs/job-artifacts.md)."""

from __future__ import annotations

import hashlib
import http.client
import time
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Iterator

import ijson

from llm_bench.common import EXIT_NOT_CONFIGURED, BenchError

TIMEOUT_SECONDS = 120
ATTEMPTS = 8  # 1 + 2 + 4 + ... seconds between them, about 2 minutes: longer than a restart of the control plane
NOT_READY_WAIT_SECONDS = 300


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):  # a redirect would send the token to another address
        return None


_opener = urllib.request.build_opener(NoRedirect)


class _Retry:
    """The retry policy of all calls. failed() sleeps before the next attempt, or raises when no attempt can help."""

    def __init__(self, what: str, refusals: dict[int, BenchError] | None = None, attempts: int | None = None):
        self.what = what
        self.refusals = refusals or {}  # by HTTP status
        self.left = attempts or ATTEMPTS
        self.wait = 1

    def failed(self, e: Exception) -> None:
        problem = _connection_problem(e)
        if isinstance(e, urllib.error.HTTPError):
            problem = f"HTTP {e.code}"
            if e.code in self.refusals:
                raise self.refusals[e.code] from None
            if e.code < 500 and e.code not in (408, 429):
                self.left = 0
        self.left -= 1
        if self.left <= 0:
            raise BenchError(f"Could not {self.what}: {problem}.") from None
        time.sleep(self.wait)
        self.wait *= 2


class _JobRetry(_Retry):
    """For the inputs of a job. 409 means that the control plane has not recorded this job yet."""

    def __init__(self, what: str, refusals: dict[int, BenchError]):
        super().__init__(what, refusals)
        self.deadline = time.monotonic() + NOT_READY_WAIT_SECONDS

    def failed(self, e: Exception) -> None:
        if not isinstance(e, urllib.error.HTTPError) or e.code != 409:
            return super().failed(e)
        if time.monotonic() > self.deadline:
            raise BenchError(f"Could not {self.what}: the control plane did not become ready.") from None
        time.sleep(2)


def _connection_problem(e: Exception) -> str:
    return f"the connection to the control plane failed ({type(getattr(e, 'reason', e)).__name__})"


def read_source(url: str, token: str) -> Iterator[dict]:
    """All source records, newest first. A page is parsed as a stream, so only one record is in memory at a time."""
    seen: set[str] = set()
    cursor = ""
    while True:
        page_url = url + (f"?before={urllib.parse.quote(cursor, safe='')}" if cursor else "")
        next_cursor = yield from _read_page(page_url, token, seen)
        if not next_cursor:
            return
        if next_cursor == cursor:
            raise BenchError("Could not read the source requests: the control plane returned the same page twice.")
        cursor = next_cursor


def _read_page(url: str, token: str, seen: set[str]) -> Iterator[dict]:
    """Yield the records of a page that are not in seen, and return the cursor of the next page."""
    refused = "The control plane refused to return the source requests. The dataset may have been cancelled or deleted."
    no_storage = BenchError("The control plane has no access log storage.", EXIT_NOT_CONFIGURED)
    retry = _JobRetry("read the source requests", {403: BenchError(refused), 503: no_storage})
    while True:
        try:
            request = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}"})
            with _opener.open(request, timeout=TIMEOUT_SECONDS) as response:
                cursor, record = "", {}
                for prefix, event, value in ijson.parse(response):
                    if prefix == "next_before":
                        cursor = value or ""
                    elif prefix == "items.item" and event == "start_map":
                        record = {}
                    elif prefix == "items.item" and event == "end_map":
                        if record["request_id"] not in seen:
                            seen.add(record["request_id"])
                            yield record
                        record = {}
                    elif prefix.startswith("items.item."):
                        record[prefix.removeprefix("items.item.")] = value
                return cursor
        except (OSError, http.client.HTTPException, ijson.JSONError) as e:
            # Records that were already returned are in seen, so reading the page again is safe.
            retry.failed(e)


def read_input(url: str, token: str, what: str, refusals: dict[int, BenchError]) -> bytes:
    """An input of the job, read as a whole."""
    retry = _JobRetry(what, refusals)
    while True:
        try:
            request = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}"})
            with _opener.open(request, timeout=TIMEOUT_SECONDS) as response:
                return response.read()
        except (OSError, http.client.HTTPException) as e:
            retry.failed(e)


def upload(
    base_url: str,
    token: str,
    name: str,
    data: bytes,
    content_type: str,
    attempts: int | None = None,
    timeout: float = TIMEOUT_SECONDS,
) -> None:
    headers = {
        "Authorization": f"Bearer {token}",
        "Content-Type": content_type,
        "Content-SHA256": hashlib.sha256(data).hexdigest(),
    }
    retry = _Retry(f"upload {name}", attempts=attempts)
    while True:
        try:
            request = urllib.request.Request(f"{base_url.rstrip('/')}/{name}", data=data, headers=headers, method="PUT")
            with _opener.open(request, timeout=timeout):
                return
        except (OSError, http.client.HTTPException) as e:
            retry.failed(e)

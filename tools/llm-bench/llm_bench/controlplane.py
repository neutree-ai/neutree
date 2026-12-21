"""HTTP calls of a job to the control plane: read source records, upload artifacts (docs/job-artifacts.md)."""

from __future__ import annotations

import hashlib
import http.client
import time
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Iterator

import ijson

from llm_bench.common import EXIT_NOT_CONFIGURED, BenchError, log

TIMEOUT_SECONDS = 120
ATTEMPTS = 8  # 1 + 2 + 4 + ... seconds between them, about 2 minutes: longer than a restart of the control plane
NOT_READY_WAIT_SECONDS = 300


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):  # a redirect would send the token to another address
        return None


_opener = urllib.request.build_opener(_NoRedirect)


def _backoff(attempt: int, what: str, problem: str) -> None:
    """Sleep before the next attempt, or fail after the last one."""
    if attempt + 1 >= ATTEMPTS:
        raise BenchError(f"Could not {what}: {problem}.")
    time.sleep(2**attempt)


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
    what = "read the source requests"
    attempt = 0
    deadline = time.monotonic() + NOT_READY_WAIT_SECONDS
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
        except urllib.error.HTTPError as e:
            if e.code == 503:
                raise BenchError("The control plane has no access log storage.", EXIT_NOT_CONFIGURED) from None
            if e.code == 403:
                raise BenchError(
                    "The control plane refused to return the source requests. "
                    "The dataset may have been cancelled or deleted."
                ) from None
            if e.code == 409:  # the control plane has not recorded this job yet
                if time.monotonic() > deadline:
                    raise BenchError(f"Could not {what}: the control plane did not become ready.") from None
                time.sleep(2)
                continue
            if e.code < 500 and e.code not in (408, 429):
                raise BenchError(f"Could not {what}: HTTP {e.code}.") from None
            _backoff(attempt, what, f"HTTP {e.code}")
        except (OSError, http.client.HTTPException, ijson.JSONError) as e:
            # Records that were already returned are in seen, so reading the page again is safe.
            _backoff(attempt, what, _connection_problem(e))
        attempt += 1


def upload(base_url: str, token: str, name: str, data: bytes, content_type: str) -> None:
    what = f"upload {name}"
    headers = {
        "Authorization": f"Bearer {token}",
        "Content-Type": content_type,
        "Content-SHA256": hashlib.sha256(data).hexdigest(),
    }
    for attempt in range(ATTEMPTS):
        try:
            request = urllib.request.Request(f"{base_url.rstrip('/')}/{name}", data=data, headers=headers, method="PUT")
            with _opener.open(request, timeout=TIMEOUT_SECONDS):
                log(f"uploaded {name} ({len(data)} bytes)")
                return
        except urllib.error.HTTPError as e:
            if e.code < 500 and e.code not in (408, 429):
                raise BenchError(f"Could not {what}: HTTP {e.code}.") from None
            _backoff(attempt, what, f"HTTP {e.code}")
        except (OSError, http.client.HTTPException) as e:
            _backoff(attempt, what, _connection_problem(e))

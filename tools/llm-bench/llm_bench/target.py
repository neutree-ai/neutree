"""The endpoint under test, as seen through the gateway."""

from __future__ import annotations

import http.client
import json
import socket
import ssl
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field

from llm_bench import __version__
from llm_bench.common import BENCHMARK_USER_AGENT, EXIT_ENDPOINT_UNREACHABLE, BenchError, log
from llm_bench.controlplane import NoRedirect

USER_AGENT = BENCHMARK_USER_AGENT + __version__

READY_SECONDS = 120
READY_SUCCESSES = 10  # the gateway can have several nodes, and each one learns the key at a different time
SUCCESS_INTERVAL_SECONDS = 0.2
RETRY_INTERVAL_SECONDS = 1
MODELS_TIMEOUT_SECONDS = 10

# AIPerf does not use the proxies of the environment, so this check does not use them either.
_opener = urllib.request.build_opener(NoRedirect, urllib.request.ProxyHandler({}))


def error_message(body: str) -> str:
    """The message in the error body of an engine or a gateway, or the body itself."""
    try:
        message = json.loads(body)
    except ValueError:
        message = body
    while isinstance(message, dict):
        message = next((message[k] for k in ("error", "message", "detail") if message.get(k)), None)
    text = message if isinstance(message, str) else body
    # PostgreSQL refuses a JSON document that contains NUL or half of a surrogate pair.
    text = text.replace("\0", "").encode("utf-8", "ignore").decode()
    return " ".join(text.split())


def _connection_problem(e: Exception) -> str:
    reason = getattr(e, "reason", e)
    if isinstance(reason, ssl.SSLCertVerificationError):
        return "the TLS certificate is not trusted"
    if isinstance(reason, socket.gaierror):
        return "the host name cannot be resolved"
    if isinstance(reason, TimeoutError):
        return "no answer in time"
    return "could not connect"


@dataclass
class Target:
    base_url: str
    api_key: str = field(repr=False)
    model: str

    def scrub(self, text: str) -> str:
        return text.replace(self.api_key, "***")

    def _until_ok(self, path: str, body: dict | None, timeout: float, successes: int) -> bytes:
        """Send the request until it succeeds the given number of times in a row, and return the last response."""
        url = self.base_url + path
        headers = {
            "Authorization": f"Bearer {self.api_key}",
            "Content-Type": "application/json",
            "User-Agent": USER_AGENT,
        }
        data = None if body is None else json.dumps(body).encode()
        deadline = time.monotonic() + READY_SECONDS
        passed, logged = 0, None
        while True:
            try:
                # urllib opens a new connection for every request, so each one can reach another gateway node.
                with _opener.open(urllib.request.Request(url, data, headers), timeout=timeout) as response:
                    result = response.read()
                passed += 1
                if passed == successes:
                    return result
                time.sleep(SUCCESS_INTERVAL_SECONDS)
                continue
            except urllib.error.HTTPError as e:
                try:
                    message = error_message(e.read(4096).decode("utf-8", "replace"))
                except (OSError, http.client.HTTPException):
                    message = ""
                problem = f"HTTP {e.code}" + (f": {message}" if message else "")
                permanent = e.code < 500 and e.code not in (401, 403, 408, 429)
            except (OSError, http.client.HTTPException) as e:
                problem, permanent = _connection_problem(e), False
            passed = 0
            problem = self.scrub(problem)[:300]
            if permanent or time.monotonic() > deadline:
                raise BenchError(f"The endpoint cannot be used at {url}: {problem}", EXIT_ENDPOINT_UNREACHABLE)
            if problem != logged:
                log(f"waiting for {url}: {problem}")
                logged = problem
            time.sleep(RETRY_INTERVAL_SECONDS)

    def wait_until_ready(self) -> int | None:
        """Wait until the gateway accepts the key and the model answers. Returns the context length, if reported."""
        models = self._until_ok("/v1/models", None, MODELS_TIMEOUT_SECONDS, READY_SUCCESSES)
        body = {
            "model": self.model,
            "messages": [{"role": "user", "content": "Hi"}],
            "max_tokens": 1,
            "stream": True,
            "stream_options": {"include_usage": True},
            "ignore_eos": True,
        }
        self._until_ok("/v1/chat/completions", body, READY_SECONDS, 1)
        return self._context_length(models)

    def _context_length(self, response: bytes) -> int | None:
        try:
            models = json.loads(response)["data"]
            model = next((m for m in models if m["id"] == self.model), models[0] if len(models) == 1 else {})
            length = model.get("max_model_len")
        except (ValueError, KeyError, TypeError, AttributeError):
            return None
        return length if isinstance(length, int) and length > 0 else None

"""Ray Serve Backend that forwards requests to an engine process."""

import asyncio
import json
import logging
from typing import Any, AsyncGenerator, Callable, Dict, Optional, Tuple

import aiohttp

from serve._metrics.scraped_ray_bridge import ScrapedPromToRayBridge
from serve._process.server import EngineProcess
from serve._utils.serve_response import (
    backend_error,
    build_error,
    is_streaming,
    to_wire_response,
    to_wire_stream,
    wire_response,
)

HEALTH_FAILURE_THRESHOLD = 3
HEALTH_TIMEOUT_S = 5

logger = logging.getLogger("ray.serve")


def parse_body(raw: bytes, status: int) -> Any:
    """Decode an engine body. A failure without a JSON object becomes the neutral error body."""
    try:
        body = json.loads(raw)
    except ValueError:
        body = None
    if status >= 400 and not isinstance(body, dict):
        text = raw.decode("utf-8", "replace").strip()
        error_type = "InternalServerError" if status >= 500 else "BadRequestError"
        return build_error(text or f"engine returned HTTP {status}", status, error_type)
    if body is None:
        raise ValueError("engine returned a body that is not JSON")
    return body


class ProcessBackend:
    """Base class: a subclass starts the engine and hands it to ``attach``."""

    def attach(
        self,
        engine: EngineProcess,
        *,
        headers: Optional[Dict[str, str]] = None,
        metrics_prefixes: Tuple[str, ...] = (),
        metrics_path: str = "/metrics",
    ) -> None:
        self.engine = engine
        self._headers = dict(headers or {})
        self._metrics_prefixes = metrics_prefixes
        self._metrics_url = engine.base_url + metrics_path
        self._http: Optional[aiohttp.ClientSession] = None
        self._bridge_task: Optional[asyncio.Task] = None
        self._health_failures = 0

    def _session(self) -> aiohttp.ClientSession:
        if self._http is None:
            # A generation may take any time; only the connection has a deadline.
            self._http = aiohttp.ClientSession(
                headers=self._headers,
                timeout=aiohttp.ClientTimeout(total=None, connect=10),
                connector=aiohttp.TCPConnector(limit=0),
            )
        return self._http

    async def check_health(self) -> None:
        """Serve replaces the replica when this raises."""
        self.engine.raise_if_exited()
        if self._metrics_prefixes and self._bridge_task is None:
            bridge = ScrapedPromToRayBridge(self._session(), self._metrics_url, self._metrics_prefixes)
            self._bridge_task = asyncio.get_running_loop().create_task(bridge.run())
        try:
            timeout = aiohttp.ClientTimeout(total=HEALTH_TIMEOUT_S)
            async with self._session().get(self.engine.health_url, timeout=timeout) as resp:
                if resp.status < 400:
                    self._health_failures = 0
                    return
                reason = f"HTTP {resp.status}"
        except (aiohttp.ClientError, asyncio.TimeoutError) as exc:
            reason = repr(exc)
        self._health_failures += 1
        logger.warning("engine health probe failed %d time(s): %s", self._health_failures, reason)
        if self._health_failures >= HEALTH_FAILURE_THRESHOLD:
            raise RuntimeError(f"engine failed {self._health_failures} health probes in a row: {reason}")

    async def _call(
        self, method: str, path: str, payload: Any = None, rewrite: Optional[Callable[[Any], Any]] = None
    ) -> dict:
        try:
            async with self._session().request(method, self.engine.base_url + path, json=payload) as resp:
                raw = await resp.read()
                body = parse_body(raw, resp.status)
                if resp.status >= 400:
                    return wire_response(body, resp.status)
                return to_wire_response(rewrite(body) if rewrite else body)
        except Exception as exc:
            return to_wire_response(backend_error(exc, path))

    async def _stream(self, path: str, payload: Any) -> AsyncGenerator[Any, None]:
        async with self._session().post(self.engine.base_url + path, json=payload) as resp:
            if resp.status >= 400:
                # The Controller turns a first frame that is a wire envelope into the HTTP response.
                yield wire_response(parse_body(await resp.read(), resp.status), resp.status)
                return
            # iter_any joins the frames that arrive together into one transfer between actors.
            async for chunk in resp.content.iter_any():
                yield chunk

    async def generate(self, payload: Any):
        stream = False
        try:
            stream = is_streaming(payload)
        except Exception as exc:
            return to_wire_response(backend_error(exc, "generate"))
        if stream:
            return to_wire_stream(self._stream("/v1/chat/completions", payload))
        return await self._call("POST", "/v1/chat/completions", payload)

    async def generate_embeddings(self, payload: Any):
        return await self._call("POST", "/v1/embeddings", payload)

    async def rerank(self, payload: Any):
        return await self._call("POST", "/v1/rerank", payload)

    async def show_available_models(self):
        return await self._call("GET", "/v1/models")

    def __del__(self):
        engine = getattr(self, "engine", None)
        if engine is not None:
            engine.stop()

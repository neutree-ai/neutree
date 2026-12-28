"""Expose an engine process on a public port, for engines that cannot serve Neutree's port as they are."""

import asyncio
import json
import os
from typing import Any, Callable, Dict

import aiohttp
from aiohttp import web

from serve._process.server import EngineProcess

# Hop-by-hop headers, and the ones aiohttp sets again for the forwarded message.
_DROPPED = {"host", "content-length", "transfer-encoding", "connection", "keep-alive", "upgrade", "te", "trailer"}
# The engine is reached from this process only, so its own browser checks do not apply.
_DROPPED_FROM_CLIENT = _DROPPED | {"origin", "referer", "authorization"}
ENGINE_CHECK_INTERVAL_S = 2


def build_app(engine: EngineProcess, headers: Dict[str, str], rewrite_models: Callable[[Any], Any]) -> web.Application:
    async def session(app: web.Application):
        app["http"] = aiohttp.ClientSession(
            timeout=aiohttp.ClientTimeout(total=None, connect=10),
            connector=aiohttp.TCPConnector(limit=0),
            auto_decompress=False,
        )
        yield
        await app["http"].close()

    async def watch_engine(app: web.Application):
        async def watch():
            while True:
                await asyncio.sleep(ENGINE_CHECK_INTERVAL_S)
                try:
                    engine.raise_if_exited()
                except RuntimeError as exc:
                    # The container must end for Kubernetes to restart it.
                    print(exc, flush=True)
                    os._exit(1)

        task = asyncio.create_task(watch())
        yield
        task.cancel()
        await asyncio.to_thread(engine.stop)

    async def forward(request: web.Request) -> web.StreamResponse:
        sent = {k: v for k, v in request.headers.items() if k.lower() not in _DROPPED_FROM_CLIENT}
        sent.update(headers)
        url = engine.base_url + request.rel_url.raw_path_qs
        body = await request.read()
        try:
            upstream = await request.app["http"].request(
                request.method, url, headers=sent, data=body or None, allow_redirects=False)
        except (aiohttp.ClientError, asyncio.TimeoutError):
            return web.json_response(
                {"error": {"message": "engine is not ready", "type": "ServiceUnavailableError", "code": 503}}, status=503)
        async with upstream:
            if request.path == "/v1/models" and upstream.status == 200:
                return web.json_response(rewrite_models(json.loads(await upstream.read())))
            received = {k: v for k, v in upstream.headers.items() if k.lower() not in _DROPPED}
            response = web.StreamResponse(status=upstream.status, headers=received)
            await response.prepare(request)
            async for chunk in upstream.content.iter_any():
                await response.write(chunk)
            await response.write_eof()
            return response

    app = web.Application(client_max_size=1 << 30)
    app.cleanup_ctx.extend([session, watch_engine])
    app.router.add_route("*", "/{path:.*}", forward)
    return app


def run(engine: EngineProcess, port: int, headers: Dict[str, str], rewrite_models: Callable[[Any], Any]) -> None:
    # A client that disconnects must cancel its generation in the engine.
    web.run_app(build_app(engine, headers, rewrite_models), port=port, access_log=None, handler_cancellation=True)

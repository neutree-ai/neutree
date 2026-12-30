import asyncio
import json
import sys
import types
from unittest import mock

import pytest
from aiohttp import web

from serve._utils.serve_response import WIRE_RESPONSE_MARKER, open_stream

# The metrics bridge imports Ray, which the test environment does not have.
_BRIDGE = "serve._metrics.scraped_ray_bridge"
with mock.patch.dict(sys.modules, {_BRIDGE: types.SimpleNamespace(ScrapedPromToRayBridge=mock.Mock())}):
    from serve._process.backend import ProcessBackend, parse_body


class Engine:
    exited = False

    def __init__(self, port):
        self.base_url = f"http://127.0.0.1:{port}"
        self.health_url = self.base_url + "/health"

    def raise_if_exited(self):
        if self.exited:
            raise RuntimeError("engine process exited with code 1")

    def stop(self):
        pass


def with_backend(test):
    state = {"health": 200, "auth": None}

    async def chat(request):
        state["auth"] = request.headers.get("Authorization")
        body = await request.json()
        if body.get("model") == "missing":
            return web.json_response({"error": {"message": "no such model", "code": 404}}, status=404)
        if not body.get("stream"):
            return web.json_response({"id": "1"})
        response = web.StreamResponse()
        await response.prepare(request)
        await response.write("data: 你".encode()[:-1])
        await asyncio.sleep(0.02)
        await response.write("你".encode()[-1:] + b"\n\n")
        return response

    async def health(request):
        return web.Response(status=state["health"])

    async def models(request):
        return web.json_response({"data": [{"id": "x"}]})

    async def main():
        app = web.Application()
        app.router.add_post("/v1/chat/completions", chat)
        app.router.add_get("/health", health)
        app.router.add_get("/v1/models", models)
        runner = web.AppRunner(app)
        await runner.setup()
        site = web.TCPSite(runner, "127.0.0.1", 0)
        await site.start()
        backend = ProcessBackend()
        backend.attach(Engine(site._server.sockets[0].getsockname()[1]), headers={"Authorization": "Bearer k"})
        try:
            await test(backend, state)
        finally:
            await backend._session().close()
            await runner.cleanup()

    asyncio.run(main())


def test_calls_carry_the_engine_headers_and_status():
    async def check(backend, state):
        assert (await backend.generate({}))["content"] == {"id": "1"}
        assert state["auth"] == "Bearer k"
        failed = await backend.generate({"model": "missing"})
        assert (failed["status_code"], failed["content"]["error"]["message"]) == (404, "no such model")
        models = await backend._call("GET", "/v1/models", rewrite=lambda body: {"renamed": body["data"][0]["id"]})
        assert models["content"] == {"renamed": "x"}

    with_backend(check)


def test_stream_passes_split_characters_and_reports_an_early_error():
    async def check(backend, state):
        frames = [frame async for frame in await backend.generate({"stream": True})]
        assert b"".join(frames).decode() == "data: 你\n\n"
        stream = await backend.generate({"stream": True, "model": "missing"})
        response = await open_stream(lambda: stream, where="chat")
        assert response.status_code == 404
        assert json.loads(response.body)["error"]["message"] == "no such model"

    with_backend(check)


def test_health_tolerates_short_failures_but_not_an_exit():
    async def check(backend, state):
        state["health"] = 503
        await backend.check_health()
        await backend.check_health()
        state["health"] = 200
        await backend.check_health()
        state["health"] = 503
        await backend.check_health()
        await backend.check_health()
        with pytest.raises(RuntimeError, match="3 health probes"):
            await backend.check_health()
        backend.engine.exited = True
        with pytest.raises(RuntimeError, match="exited"):
            await backend.check_health()

    with_backend(check)


def test_parse_body_wraps_an_error_that_is_not_json():
    body = parse_body(b"Bad Gateway", 502)
    assert "Bad Gateway" in json.dumps(body)
    assert WIRE_RESPONSE_MARKER not in body
    with pytest.raises(ValueError):
        parse_body(b"oops", 200)

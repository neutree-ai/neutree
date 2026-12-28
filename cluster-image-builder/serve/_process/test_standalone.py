import asyncio

from aiohttp import web
from aiohttp.test_utils import TestClient, TestServer

from serve._process.standalone import build_app


class Engine:
    stopped = False

    def raise_if_exited(self):
        pass

    def stop(self):
        self.stopped = True


def test_forwards_with_the_engine_key_and_stops_the_engine():
    seen = {}
    gone = asyncio.Event()

    async def chat(request):
        seen.update(request.headers)
        response = web.StreamResponse(headers={"Content-Type": "text/event-stream"})
        await response.prepare(request)
        await response.write(b"data: 1\n\n")
        if request.query.get("hang"):
            try:
                await asyncio.sleep(30)
            finally:
                gone.set()
        return response

    async def models(request):
        return web.json_response({"data": [{"id": "x"}]})

    async def main():
        upstream = web.Application()
        upstream.router.add_post("/v1/chat/completions", chat)
        upstream.router.add_get("/v1/models", models)
        engine = Engine()
        runner = web.AppRunner(upstream, handler_cancellation=True)
        await runner.setup()
        site = web.TCPSite(runner, "127.0.0.1", 0)
        await site.start()
        engine.base_url = "http://127.0.0.1:%d" % site._server.sockets[0].getsockname()[1]
        proxy = TestServer(build_app(engine, {"Authorization": "Bearer k"}, lambda b: {**b, "renamed": True}))
        async with TestClient(proxy) as client:
            headers = {"Origin": "https://a", "Authorization": "Bearer user"}
            resp = await client.post("/v1/chat/completions", json={}, headers=headers)
            assert (resp.status, resp.content_type, await resp.read()) == (200, "text/event-stream", b"data: 1\n\n")
            assert seen["Authorization"] == "Bearer k" and "Origin" not in seen
            assert (await (await client.get("/v1/models")).json())["renamed"]

            resp = await client.post("/v1/chat/completions?hang=1", json={})
            await resp.content.readany()
            resp.close()
            await asyncio.wait_for(gone.wait(), 5)
            await runner.cleanup()
            assert (await client.get("/v1/models")).status == 503
        assert engine.stopped

    asyncio.run(main())

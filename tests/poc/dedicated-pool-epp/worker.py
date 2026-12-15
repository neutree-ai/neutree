"""CPU-only HTTP/1.1 fixture. Control and stats are accessed by Pod IP."""
import asyncio
import json
import socket
import time
from collections import Counter

name = socket.gethostname()
settings = {"waiting": 0, "kv": 0.1, "ready": True}
calls = Counter()
records = {}
gates = {}
active = set()


async def read_body(reader, headers):
    if headers.get("transfer-encoding") != "chunked":
        return await reader.readexactly(int(headers.get("content-length", 0)))
    data = bytearray()
    while True:
        size = int((await reader.readline()).split(b";")[0], 16)
        if not size:
            await reader.readuntil(b"\r\n")
            return data
        data.extend(await reader.readexactly(size))
        await reader.readexactly(2)


def reply(writer, data, status=200, mime="application/json"):
    body = (json.dumps(data) if isinstance(data, dict) else data).encode()
    writer.write(f"HTTP/1.1 {status} Result\r\nContent-Type: {mime}\r\n"
                 f"Content-Length: {len(body)}\r\nConnection: close\r\n"
                 f"X-Worker: {name}\r\n\r\n".encode() + body)


def metrics():
    values = {"num_requests_waiting": settings["waiting"], "num_requests_running": len(active),
              "kv_cache_usage_perc": settings["kv"]}
    return "".join(f'# TYPE vllm:{k} gauge\nvllm:{k}{{engine="0",model_name="demo"}} {v}\n'
                   for k, v in values.items()) + (
        '# TYPE vllm:cache_config_info gauge\n'
        'vllm:cache_config_info{block_size="16",num_gpu_blocks="4096"} 1\n')


async def generate(writer, rid, mode, record):
    if mode == "busy":
        reply(writer, "busy", 503, "text/plain")
        return
    if mode == "abort":
        return
    if mode == "headers":
        await asyncio.sleep(16)
    writer.write(("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n"
                  "Transfer-Encoding: chunked\r\nX-LLM-D-Stage: private\r\n"
                  f"X-Worker: {name}\r\nConnection: close\r\n\r\n").encode())
    await writer.drain()
    if mode == "first":
        await asyncio.sleep(16)
    for i in range(225 if mode == "load" else 4):
        data = json.dumps({"model": "demo", "choices": [{"index": 0, "delta": {"content": str(i)}}]})
        chunk = f"data: {data}\n\n".encode()
        writer.write(f"{len(chunk):x}\r\n".encode() + chunk + b"\r\n")
        await writer.drain()
        record["frames"].append(time.monotonic())
        if i == 0:
            if mode == "truncate":
                await asyncio.sleep(0.15)
                return
            if mode in ("ack", "hold"):
                await asyncio.wait_for(gates[rid].wait(), 90)
            if mode == "silent":
                await asyncio.sleep(35)
        if mode == "load" or mode == "ack" and i < 3:
            await asyncio.sleep(0.4)
    writer.write(b"e\r\ndata: [DONE]\n\n\r\n0\r\n\r\n")


async def handle(reader, writer):
    try:
        head = await reader.readuntil(b"\r\n\r\n")
        request, *lines = head.decode("latin-1").strip().split("\r\n")
        method, path, _ = request.split()
        headers = {}
        for line in lines:
            key, value = line.split(":", 1)
            headers[key.lower()] = value.strip()
        body = await read_body(reader, headers)
        rid = headers.get("x-request-id", "")
        if path == "/metrics":
            reply(writer, metrics(), mime="text/plain; version=0.0.4")
        elif path == "/health":
            reply(writer, {"worker": name}, 200 if settings["ready"] else 503)
        elif path == "/v1/models":
            reply(writer, {"data": [{"id": "demo"}]})
        elif path == "/debug/stats":
            reply(writer, {"active": len(active), "calls": calls, "records": records})
        elif path == "/debug/control":
            control = json.loads(body)
            if "ack" in control:
                gates[control.pop("ack")].set()
            settings.update(control)
            reply(writer, settings)
        elif path.split("?")[0] != "/v1/chat/completions":
            reply(writer, {"method": method, "path": path, "size": len(body)})
        else:
            calls[rid] += 1
            # Only record the synthetic authorization check, never a credential.
            auth = headers.pop("authorization", "")
            record = records[rid] = dict(headers=headers, service_auth=auth == "Bearer fixture",
                                         path=path, start=time.monotonic(), frames=[])
            gates[rid] = asyncio.Event()
            active.add(rid)
            producing = asyncio.create_task(generate(writer, rid, headers.get("x-poc-mode"), record))
            closed = asyncio.create_task(reader.read(1))
            try:
                done, _ = await asyncio.wait([producing, closed], return_when=asyncio.FIRST_COMPLETED)
                if closed in done:
                    record["eof"] = time.monotonic()
                else:
                    producing.result()
            finally:
                producing.cancel()
                closed.cancel()
                await asyncio.gather(producing, closed, return_exceptions=True)
                active.discard(rid)
                gates.pop(rid)
                record["released"] = time.monotonic()
        await writer.drain()
    except (ConnectionError, asyncio.IncompleteReadError):
        pass
    finally:
        writer.close()


async def main():
    server = await asyncio.start_server(handle, "0.0.0.0", 8000)
    async with server:
        await server.serve_forever()


asyncio.run(main())

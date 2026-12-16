"""In-cluster checks. kubectl orchestrates changes outside this unprivileged Pod."""
import concurrent.futures
import http.client
import json
import re
import sys
import time
import uuid

phase, picker, *pods = sys.argv[1:]
clock = time.monotonic
gateway = "gateway:8000"
epp = picker + ":9090"
chat = "/demo/chat/v1/chat/completions"
workers = dict(item.split("=") for item in pods)
pool = [p for p in workers if p.startswith("chat-")]
trace = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"


def log(case, **evidence):
    print(json.dumps({"case": case, **evidence}), flush=True)


def request(path, body=None, host=gateway, headers=None, status=200, timeout=6):
    conn = http.client.HTTPConnection(host, timeout=timeout)
    try:
        if isinstance(body, dict):
            body = json.dumps(body).encode()
        conn.request("POST" if body is not None else "GET", path, body,
                     {"Content-Type": "application/json", **(headers or {})})
        resp = conn.getresponse()
        data = resp.read()
        if status:
            assert resp.status == status, (path, resp.status, data[:300])
        return resp, data
    finally:
        conn.close()


def wait(fn, limit=5):
    start = clock()
    while not fn():
        if clock() - start > limit:
            raise AssertionError(f"timeout after {limit}s waiting for {fn}")
        time.sleep(.08)
    return round((clock() - start) * 1000)


def control(p, **changes):
    request("/debug/control", changes, workers[p])


def stats():
    return {p: json.loads(request("/debug/stats", host=h)[1]) for p, h in workers.items()}


def records(rid, expected=1):
    snapshot = stats()
    count = sum(s["calls"].get(rid, 0) for s in snapshot.values())
    assert count == expected, (rid, count)
    return {p: s["records"][rid] for p, s in snapshot.items() if rid in s["records"]}


def metrics():
    return request("/metrics", host=epp)[1].decode()


def value(text, suffix, label="", optional=False):
    key = "llm_d_epp_" + suffix
    samples = [float(line.split()[-1]) for line in text.splitlines()
               if re.split("[{ ]", line, 1)[0] == key and label in line]
    assert samples or optional, (key, label)
    return sum(samples)


def gauges():
    raw = metrics()
    return [value(raw, k) for k in ("request_running", "extproc_streams_inflight",
                                     "request_body_buffered_bytes")]


def members():
    return sorted(x["name"] for x in json.loads(request("/v1/endpoints", host=epp)[1])["endpoints"])


def payload():
    return {"model": "demo", "stream": True,
            "messages": [{"role": "user", "content": uuid.uuid4().hex}]}


def headers(rid, mode="normal"):
    return {"Content-Type": "application/json", "X-Request-Id": rid,
            "Idempotency-Key": rid, "X-Poc-Mode": mode}


def send(path=chat, mode="normal", status=200, extra=None):
    rid = str(uuid.uuid4())
    resp, body = request(path, payload(), headers={**headers(rid, mode), **(extra or {})}, status=status)
    assert resp.getheader("x-request-id") == rid
    if status == 200:
        assert body.endswith(b"data: [DONE]\n\n") and body.count(b"delta") == 4, body[:200]
    return rid, resp.getheader("x-worker"), body


def open_stream(mode, rid):
    conn = http.client.HTTPConnection(gateway, timeout=48)
    conn.request("POST", chat, json.dumps(payload()), headers(rid, mode))
    return conn


def stream(mode):
    rid = str(uuid.uuid4())
    start = clock()
    conn = open_stream(mode, rid)
    resp = conn.getresponse()
    assert resp.status == 200 and not resp.getheader("x-llm-d-stage"), (resp.status, resp.read(200))
    stamps = []
    try:
        for i in range(4):
            line = resp.readline()
            assert line.startswith(b"data: ") and resp.readline() == b"\n", line
            assert json.loads(line[6:])["choices"][0]["delta"]["content"] == str(i)
            stamps.append(round(clock() - start, 3))
            if i == 0 and mode == "ack":
                control(resp.getheader("x-worker"), ack=rid)
            if mode == "truncate":
                try:
                    resp.read()
                except http.client.IncompleteRead as exc:
                    assert b"[DONE]" not in exc.partial
                    records(rid)
                    log("P14", rid=rid, closed="IncompleteRead", hits=1)
                    return
                raise AssertionError("truncated stream ended cleanly")
        assert resp.read() == b"data: [DONE]\n\n"
        if mode == "ack":
            assert all(b - a >= .30 for a, b in zip(stamps, stamps[1:])), stamps
        elif mode == "silent":
            assert stamps[1] - stamps[0] >= 34.9
        else:
            assert stamps[0] >= 15.9
        log("P12" if mode == "ack" else "P11", mode=mode, rid=rid, seconds=stamps)
    finally:
        conn.close()


def cancel(count, before=False):
    ids = [str(uuid.uuid4()) for _ in range(count)]
    mode = "load" if count > 1 else "headers" if before else "hold"
    conns = [open_stream(mode, rid) for rid in ids]
    responses = []
    if not before:
        for conn in conns:
            resp = conn.getresponse()
            assert resp.status == 200 and b"delta" in resp.readline()
            responses.append(resp)
    busy = [count, count, 0]
    wait(lambda: gauges() == busy and sum(s["active"] for s in stats().values()) == count)
    if count > 1:
        log("load", gauges=gauges())
        # Drain all streams throughout the measurement, then cancel mid-response.
        for _ in range(65):
            for resp in responses:
                assert resp.readline() == b"\n" and b"delta" in resp.readline()
        assert gauges() == busy
    start = clock()
    for resp in responses:
        resp.close()
    for conn in conns:
        conn.close()
    wait(lambda: gauges() == [0, 0, 0] and all(not s["active"] for s in stats().values()))
    snapshot = stats()
    for rid in ids:
        assert sum(s["calls"].get(rid, 0) for s in snapshot.values()) == 1
        assert any("eof" in s["records"].get(rid, {}) for s in snapshot.values()), rid
    log("P16" if count > 1 else "P15", before_headers=before, count=count, start=busy,
        end=gauges(), worker_eof=count, recovery_ms=round((clock()-start)*1000), rid=ids[0])


def routing():
    assert set(members()) == set(pool) and len(pool) == 2
    info = next(line for line in metrics().splitlines() if line.startswith("llm_d_epp_info{"))
    log("P01", build=info, members=members())
    assert "c0cc8083" in info, info
    rid, target, _ = send()
    assert target in pool
    _, direct, _ = send(chat.replace("chat/", "direct/", 1))
    assert direct.startswith("direct-")
    resp, body = request("/demo/passthrough/upload%2Ffile?k=1&k=2", b"\x00\xff",
                         headers={"Content-Type": "application/octet-stream"})
    assert resp.getheader("x-worker").startswith("passthrough-")
    assert json.loads(body) == {"method": "POST", "path": "/upload%2Ffile?k=1&k=2", "size": 2}
    log("P03", delegate=target, direct=direct, passthrough=resp.getheader("x-worker"))
    for suffix in ("/health", "/v1/models"):
        resp, body = request("/demo/chat" + suffix)
        assert resp.getheader("x-worker") in pool and resp.getheader("x-request-id")
    log("P18", paths=["health", "models"])
    injected = {"x-gateway-destination-endpoint": "127.0.0.1:9", "x-envoy-retry-on": "5xx",
                "x-llm-d-pin-host-port": "spoof", "x_neutree_internal_model": "spoof",
                "x-prefiller-host-port": "spoof", "x-llm-d-prefiller-host-port": "spoof",
                "kong-apikey": "fixture", "x-gateway-model-name-rewrite": "spoof"}
    rid, target, _ = send(chat + "?a=x%2Fy&kong_apikey=remove&a=2",
                          extra={**injected, "authorization": "Bearer fixture", "traceparent": trace})
    record = records(rid)[target]
    h = record["headers"]
    assert h["x-request-id"] == rid and h["traceparent"] == trace
    assert h["x-gateway-destination-endpoint"] == workers[target], h
    assert all(h.get(k) != v for k, v in injected.items()) and record["service_auth"]
    assert record["path"] == "/v1/chat/completions?a=x%2Fy&a=2"
    assert h["host"].startswith("llm-demo.") and h["host"].endswith(".svc:8081")
    log("P17", rid=rid, worker=target, query=record["path"], trace=trace, headers_clean=True)


def score():
    for key in ("waiting", "kv"):
        for low, high in (pool, pool[::-1]):
            control(low, waiting=0, kv=.1)
            control(high, waiting=20 if key == "waiting" else 0, kv=.9 if key == "kv" else .1)
            if key == "waiting":
                wait(lambda: value(metrics(), "per_endpoint_queue_size", high) == 20)
            else:
                wait(lambda: value(metrics(), "per_endpoint_queue_size") == 0)
                time.sleep(.6)
            results = [send()[1] for _ in range(5)]
            assert results == [low] * 5, (key, low, results)
            log("P08", signal=key, selected=low, hits=len(results))
    for p in pool:
        control(p, waiting=0, kv=.1)

def budget():
    mib = 1 << 20
    before = value(metrics(), "request_body_budget_rejections_total")
    request(chat, b"x" * (16*mib+1), status=413, timeout=20)
    pending = []
    try:
        for _ in range(8):
            c = http.client.HTTPConnection(gateway, timeout=15)
            pending.append(c)
            c.putrequest("POST", chat)
            c.putheader("Content-Type", "application/json")
            c.putheader("Content-Length", str(16*mib))
            c.endheaders()
            c.send(b"x" * (15*mib))
        wait(lambda: gauges()[2] == 120*mib, 10)
        log("budget", gauges=gauges())
        time.sleep(20)
        request(chat, b"x"*(10*mib), status=429, timeout=15)
        assert value(metrics(), "request_body_budget_rejections_total") > before
    finally:
        for c in pending:
            c.close()
    wait(lambda: gauges() == [0, 0, 0])
    send()
    log("P19", statuses=[413, 429], recovered=gauges())


if phase == "main":
    routing()
    score()
    with concurrent.futures.ThreadPoolExecutor(4) as threads:
        list(threads.map(stream, ("headers", "first", "silent", "ack")))
    rid, _, body = send(mode="busy", status=503, extra={"x-envoy-retry-on": "5xx"})
    assert body == b"busy"
    records(rid)
    log("P13", status=503, hits=1, rid=rid)
    rid, _, _ = send(mode="abort", status=503)
    records(rid)
    log("abort", hits=1, rid=rid)
    stream("truncate")
    cancel(1, True)
    cancel(1)
elif phase == "load":
    cancel(30)
elif phase == "budget":
    budget()
elif phase == "mixed":
    assert len(pool) == 2 and set(members()) == set(pool)
    assert all(send(chat.replace("chat/", "direct/", 1))[1].startswith("direct-") for _ in range(6))
    log("P06", mixed_label_isolated=True)
elif phase in ("single", "empty", "restored", "expanded"):
    assert len(pool) == (3 if phase == "expanded" else 2), pool
    expected = {"single": pool[1:], "empty": [], "restored": pool, "expanded": pool}[phase]
    ms = wait(lambda: members() == sorted(expected), 10)
    if expected:
        targets = [send()[1] for _ in range(12)]
        assert set(targets) == set(expected), targets
        log("P07", phase=phase, ms=ms, members=members(), hits={p: targets.count(p) for p in expected})
    else:
        rid, _, _ = send(status=503)
        records(rid, 0)
        for path in ("/health", "/v1/models"):
            request("/demo/chat" + path, status=503)
        log("P09", ms=ms, status=503, hits=0)
elif phase in ("invalid", "deleted", "valid"):
    expected = {"invalid": 503, "deleted": 404, "valid": 200}[phase]
    wait(lambda: request("/demo/chat/health", status=None)[0].status == expected)
    log("P05" if phase == "deleted" else "P04", status=expected)
elif phase == "outage":
    rid, _, _ = send(chat.replace("chat/", "outage/", 1), status=503)
    records(rid, 0)
    assert send(chat.replace("chat/", "direct/", 1))[1].startswith("direct-")
    log("P10", rid=rid, status=503, hits=0, direct=200)
elif phase == "standard":
    rid, target, _ = send()
    assert target.startswith("direct-"), target
    log("P06", transition="pd-to-standard", worker=target, rid=rid)
elif phase == "ready":
    control(pool[0], ready=False)
    ms = wait(lambda: members() == pool[1:], 10)
    assert send()[1] == pool[1]
    control(pool[0], ready=True)
    wait(lambda: members() == pool, 10)
    log("P07", not_ready_ms=ms, restored=members())
elif phase == "stats":
    report = request("/stats/prometheus", host=picker+":19001")[1].decode()
    samples = dict(line.split()[:2] for line in report.splitlines() if line and not line.startswith("#"))
    counters = {key: float(samples['envoy_http_' + key + '{envoy_http_conn_manager_prefix="http_8081"}'])
                for key in ("downstream_rq_active", "ext_proc_streams_started", "ext_proc_streams_closed",
                            "ext_proc_streams_failed", "ext_proc_failure_mode_allowed", "ext_proc_message_timeouts")}
    upstream = {cluster: {key: float(samples['envoy_cluster_upstream_rq_' + key +
                                            '{envoy_cluster_name="' + cluster + '"}'])
                          for key in ("active", "retry")}
                for cluster in ("ext_proc", "original_destination_cluster")}
    log("recovery", gauges=gauges(), http=counters, upstream=upstream)
    assert counters.pop("ext_proc_streams_started") == counters.pop("ext_proc_streams_closed") > 0
    assert not any(counters.values()) and all(not any(v.values()) for v in upstream.values())
    assert gauges() == [0, 0, 0]
else:
    raise ValueError(phase)

import hashlib
import json
import os
import signal
import stat
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from types import SimpleNamespace

import pytest

from llm_bench import controlplane, load, run, target
from llm_bench.cli import main
from llm_bench.content import Request, write_content
from llm_bench.load import Record, metrics, most_common_error, percentile

KEY = "bench_0123456789abcdef"
TESTS = Path(__file__).parent
REAL_AIPERF = os.environ.get("LLM_BENCH_TEST_AIPERF_PYTHON")  # the Python of a venv with AIPerf

LEVEL_FIELDS = {
    *("concurrency", "requests", "state", "succeeded", "failed", "duration_seconds"),
    *("output_tokens_per_second", "requests_per_second", "ttft_ms", "tpot_ms", "input_tokens_mean"),
    *("output_tokens_mean", "cache_hit_ratio", "skipped_too_long", "error"),
}


class Endpoint:
    """A streaming OpenAI endpoint behind a gateway that needs some time to learn the key."""

    def __init__(self):
        self.rejections: list[int] = []  # statuses of the next requests to /v1/models
        self.answer = lambda number, body: 200  # the status of a benchmark request
        self.delay = 0.0
        self.max_model_len = None
        self.check_status = 200
        self.models_calls = 0
        self.requests: list[dict] = []
        self.user_agents: set[str] = set()
        endpoint, lock = self, threading.Lock()

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def _reply(self, status, data):
                self.send_response(status)
                body = data if isinstance(data, bytes) else json.dumps(data).encode()
                self.send_header("Content-Type", "text/event-stream" if isinstance(data, bytes) else "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):
                endpoint.models_calls += 1
                if self.headers["Authorization"] != f"Bearer {KEY}":
                    return self._reply(401, {"message": "Unauthorized"})
                if endpoint.rejections:
                    return self._reply(endpoint.rejections.pop(0), {"message": f"no access with {KEY}"})
                self._reply(200, {"data": [{"id": "m", "max_model_len": endpoint.max_model_len}]})

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                if self.headers["Authorization"] != f"Bearer {KEY}":
                    return self._reply(401, {"message": "Unauthorized"})
                with lock:
                    endpoint.user_agents.add(self.headers["User-Agent"])
                    check = body["messages"][0]["content"] == "Hi"
                    if not check:
                        endpoint.requests.append(body)
                    number = len(endpoint.requests)
                time.sleep(0 if check else endpoint.delay)
                status = endpoint.check_status if check else endpoint.answer(number, body)
                if status != 200:
                    return self._reply(status, {"error": {"message": f"request {number} failed for {KEY}"}})
                usage = {"prompt_tokens": 100, "completion_tokens": body["max_tokens"]}
                usage["total_tokens"] = sum(usage.values())
                if not REAL_AIPERF:
                    return self._reply(200, {"usage": usage})
                chunk = {"id": "c", "object": "chat.completion.chunk", "created": 1, "model": "m"}
                delta = [{"index": 0, "delta": {"content": "hi "}, "finish_reason": None}]
                events = [chunk | {"choices": delta}] * body["max_tokens"] + [chunk | {"choices": [], "usage": usage}]
                self._reply(
                    200, b"".join(b"data: %s\n\n" % json.dumps(e).encode() for e in events) + b"data: [DONE]\n\n"
                )

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.server.request_queue_size = 100
        self.server.handle_error = lambda *_: None  # AIPerf closes connections when a level ends
        self.url = f"http://127.0.0.1:{self.server.server_port}/default/m"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()


@pytest.fixture
def endpoint():
    e = Endpoint()
    yield e
    e.server.shutdown()
    e.server.server_close()


@pytest.fixture
def bench(plane, endpoint, tmp_path, monkeypatch, capfd):
    """Runs the command in this process. Returns the exit code, the last log line and the levels."""
    python = tmp_path / "python"
    python.write_text(f'#!/bin/sh\nexec "{sys.executable}" "{TESTS / "fake_aiperf.py"}" "$@"\n')
    python.chmod(python.stat().st_mode | stat.S_IXUSR)
    calls = tmp_path / "calls"
    calls.touch()
    monkeypatch.setattr(sys, "argv", ["llm-bench", "run"])
    monkeypatch.setattr(target, "SUCCESS_INTERVAL_SECONDS", 0)
    monkeypatch.setattr(target, "RETRY_INTERVAL_SECONDS", 0.01)
    monkeypatch.setattr(load, "POLL_SECONDS", 0.1)
    monkeypatch.setattr(load, "PROGRESS_SECONDS", 0.1)
    monkeypatch.setattr(controlplane, "time", SimpleNamespace(monotonic=time.monotonic, sleep=lambda s: None))
    env = {
        "CONTROL_PLANE_BENCHMARK_URL": f"{plane.url}/api/v1/benchmarks/default/b",
        "CONTROL_PLANE_ARTIFACT_URL": f"{plane.url}/api/v1/jobs/default/benchmark-1/artifacts",
        "CONTROL_PLANE_ARTIFACT_TOKEN": plane.token,
        "LLM_BENCH_AIPERF_PYTHON": REAL_AIPERF or str(python),
        "FAKE_AIPERF_LOG": str(calls),
    }
    for k, v in env.items():
        monkeypatch.setenv(k, v)

    class Bench:
        dataset = [Request(f'text {i} "\u00e9\n', 100 * (i + 1), 4) for i in range(5)]
        log = ""

        def prepare(self, *levels, timeout=60, **params):
            write_content(str(tmp_path / "content"), self.dataset)
            plane.inputs["content"] = (tmp_path / "content").read_bytes()
            plane.inputs["run"] = json.dumps(
                {
                    "base_url": endpoint.url,
                    "api_key": KEY,
                    "model": "m",
                    "levels": [{"concurrency": c, "requests": n} for c, n in levels],
                    "level_timeout_seconds": timeout,
                    "content_sha256": hashlib.sha256(plane.inputs["content"]).hexdigest(),
                }
                | params
            ).encode()

        def __call__(self, *levels, **params):
            self.prepare(*levels, **params)
            before = signal.getsignal(signal.SIGTERM)
            try:
                main()
                code = 0
            except SystemExit as e:
                code = e.code
            finally:
                signal.signal(signal.SIGTERM, before)
            return self.check(code, capfd.readouterr().err)

        def check(self, code, log):
            self.log = log
            assert "Traceback" not in log
            for secret in (KEY, plane.token):
                assert secret not in log
                assert not any(secret.encode() in u for u in plane.uploads)
                assert secret not in calls.read_text()
            for upload in plane.uploads:
                assert all(set(level) == LEVEL_FIELDS for level in json.loads(upload))
            levels = json.loads(plane.uploads[-1]) if plane.uploads else None
            return code, log.strip().split("\n")[-1], levels

        def aiperf_calls(self):
            return [json.loads(line) for line in calls.read_text().splitlines()]

    return Bench()


def sent(endpoint):
    """The benchmark requests as (marker, text)."""
    contents = [r["messages"][0]["content"] for r in endpoint.requests]
    assert all(c[0] == "[" and c[13:15] == "]\n" and int(c[1:13], 16) >= 0 for c in contents)
    return [(c[1:13], c[15:]) for c in contents]


# --- requests -------------------------------------------------------------------------------------------------------


def test_levels_markers_and_loop(endpoint, plane, bench):
    code, last, levels = bench((1, 12), (4, 5))
    assert code == 0, last
    assert [(x["state"], x["succeeded"], x["failed"]) for x in levels] == [("completed", 12, 0), ("completed", 5, 0)]
    assert levels[0]["input_tokens_mean"] == 100 and levels[0]["output_tokens_mean"] == 4
    assert levels[0]["ttft_ms"]["p50"] > 0 and levels[0]["output_tokens_per_second"] > 0
    assert levels[0]["error"] is levels[0]["cache_hit_ratio"] is None

    requests, texts = sent(endpoint), [r.text for r in bench.dataset]
    assert [t for _, t in requests[:12]] == (texts * 3)[:12]
    assert sorted(t for _, t in requests[12:]) == texts
    rounds = [requests[:5], requests[5:10], requests[10:12], requests[12:]]
    markers = [{m for m, _ in r} for r in rounds]
    assert all(len(m) == 1 for m in markers) and len(set.union(*markers)) == 4  # the same in a round, else different
    assert all(r["max_tokens"] == 4 and r["ignore_eos"] is True and r["stream"] is True for r in endpoint.requests)
    assert all("max_completion_tokens" not in r for r in endpoint.requests)
    assert endpoint.user_agents == {target.USER_AGENT}

    states = [[x["state"] for x in json.loads(u)] for u in plane.uploads]
    assert states[0] == ["running", "waiting"] and ["running", "waiting"] != states[-1] == ["completed", "completed"]
    assert ["completed", "waiting"] in states or ["completed", "running"] in states
    assert set(plane.upload_order) == {"result.json"}


def test_another_run_has_other_markers(endpoint, bench):
    bench((1, 5))
    bench((1, 5))
    assert len({m for m, _ in sent(endpoint)}) == 2


def test_workers_grow_with_the_concurrency():
    t = target.Target("http://x", KEY, "m")
    commands = [load._command(t, "in", "out", c, c, 60) for c in (1, 64, 128, 129, 256, 500)]
    assert [c[c.index("--workers-max") + 1] for c in commands] == ["1", "1", "1", "2", "2", "4"]


def test_too_long_requests_are_skipped(endpoint, bench):
    endpoint.max_model_len = 204 + run.EXTRA_INPUT_TOKENS  # the second row fits exactly
    code, _, levels = bench((1, 3))
    assert code == 0 and levels[0]["skipped_too_long"] == 3
    assert [t for _, t in sent(endpoint)] == [bench.dataset[i].text for i in (0, 1, 0)]


def test_context_length_from_the_control_plane(endpoint, bench):
    assert bench((1, 3), max_model_len=204 + run.EXTRA_INPUT_TOKENS)[2][0]["skipped_too_long"] == 3
    endpoint.max_model_len = 304 + run.EXTRA_INPUT_TOKENS  # the value of the engine wins
    assert bench((1, 3), max_model_len=204 + run.EXTRA_INPUT_TOKENS)[2][0]["skipped_too_long"] == 2
    endpoint.max_model_len = None
    assert bench((1, 3), max_model_len=None)[2][0]["skipped_too_long"] == 0


def test_all_requests_too_long(endpoint, bench):
    bench.dataset = [Request("x", 8192, 1024)]  # fixed-8k-1k
    endpoint.max_model_len = 9216
    code, last, levels = bench((1, 1), (2, 2))
    assert code == 10
    assert last == (
        "No request of the dataset fits in the context length of the model, 9216 tokens. "
        "The shortest request needs 9216 tokens for its input and output, plus 128 tokens for the chat template."
    )
    assert [x["skipped_too_long"] for x in levels] == [1, 1]
    assert not endpoint.requests


def test_request_file_limit(endpoint, bench, monkeypatch):
    monkeypatch.setattr(run, "MAX_REQUEST_FILE_BYTES", 3 << 20)
    bench.dataset = [Request("x" * 1000, 1, 1)] * 5
    assert bench((1, 1), (2, 3000))[0] == 0
    n = len(endpoint.requests)
    code, last, _ = bench((1, 1), (2, 3100))
    assert (code, last) == (
        1,
        "The 3100 requests at concurrency 2 are larger than 3 MiB. Reduce the number of requests.",
    )
    assert len(endpoint.requests) == n  # checked before the first level


def test_request_file_size(tmp_path):
    rows = [run.Row.of(t, 1, 10**i) for i, t in enumerate(['a"b', "\u4f60\n", "c" * 50])]
    for count in (1, 3, 8):
        run.write_requests(str(tmp_path / "r"), rows, count)
        assert (tmp_path / "r").stat().st_size == run.request_file_size(rows, count)


# --- outcomes of a level --------------------------------------------------------------------------------------------


def test_some_requests_fail(endpoint, bench):
    endpoint.answer = lambda n, body: {3: 500, 4: 400, 5: 400}.get(n, 200)
    code, _, levels = bench((1, 10), (2, 2))
    assert code == 0
    assert (levels[0]["state"], levels[0]["succeeded"], levels[0]["failed"]) == ("completed", 7, 3)
    assert levels[0]["error"] == {"status": 400, "message": "request 4 failed for ***", "count": 2}
    assert levels[1]["state"] == "completed"


def test_all_requests_fail(endpoint, bench):
    endpoint.answer = lambda n, body: 500
    code, last, levels = bench((2, 4), (4, 4))
    assert code == 12
    assert last.startswith("No request succeeded at concurrency 2. The most common error: HTTP 500: request ")
    assert [x["state"] for x in levels] == ["failed", "waiting"]
    assert levels[0]["failed"] == levels[0]["error"]["count"] == 4 and levels[0]["ttft_ms"] is None


@pytest.mark.parametrize("status", [401, 403])
def test_key_is_removed_during_a_level(endpoint, bench, status):
    endpoint.delay = 0.02
    endpoint.answer = lambda n, body: status if n > 5 else 200
    code, last, levels = bench((1, 2), (1, 2000), (2, 2))
    assert (code, last) == (1, f"The gateway no longer accepts the key of this benchmark: HTTP {status}.")
    assert [x["state"] for x in levels] == ["completed", "running", "waiting"]
    assert len(endpoint.requests) < 200


def test_connection_lost_during_a_level(endpoint, bench, monkeypatch):
    ready = target.Target.wait_until_ready

    def wait_until_ready(self):
        length = ready(self)
        self.base_url = "http://127.0.0.1:1"
        return length

    monkeypatch.setattr(target.Target, "wait_until_ready", wait_until_ready)
    code, last, levels = bench((1, 3))
    assert code == 12
    assert levels[0]["error"] == {"status": None, "message": "Could not connect to the endpoint.", "count": 3}
    assert last == "No request succeeded at concurrency 1. The most common error: Could not connect to the endpoint."


def test_no_more_levels_after_one_without_success(endpoint, bench):
    endpoint.answer = lambda n, body: 200 if n <= 2 else 503
    code, _, levels = bench((1, 2), (2, 2), (4, 4))
    assert code == 0
    assert [x["state"] for x in levels] == ["completed", "failed", "waiting"]


def test_level_timeout(endpoint, bench):
    endpoint.delay = 0.4
    code, _, levels = bench((1, 20), (4, 4), timeout=3 if REAL_AIPERF else 1)
    assert code == 0
    assert levels[0]["state"] == "timed_out" and 0 < levels[0]["succeeded"] < 20
    assert levels[0]["failed"] == 0 and levels[0]["ttft_ms"] is not None
    assert levels[1]["state"] == "completed"


@pytest.mark.skipif(bool(REAL_AIPERF), reason="needs the fake")
def test_timeout_without_a_finished_request(endpoint, bench, monkeypatch):
    monkeypatch.setenv("FAKE_AIPERF", "crash")  # AIPerf also exits with 1 in this case
    endpoint.delay = 1.2
    monkeypatch.setattr(load.RecordFile, "read_new", lambda self: None)
    code, last, levels = bench((2, 4), timeout=1)
    assert (code, last) == (12, "No request succeeded at concurrency 2 within the level timeout of 1 seconds.")
    assert (levels[0]["state"], levels[0]["succeeded"]) == ("timed_out", 0)


@pytest.mark.skipif(bool(REAL_AIPERF), reason="needs the fake")
def test_aiperf_hangs(endpoint, bench, monkeypatch):
    monkeypatch.setenv("FAKE_AIPERF", "hang")
    monkeypatch.setattr(load, "KILL_AFTER_SECONDS", 1)
    code, _, levels = bench((1, 6), (2, 6), timeout=1)
    assert code == 0
    assert [(x["state"], x["succeeded"]) for x in levels] == [("timed_out", 3), ("timed_out", 3)]
    assert levels[0]["ttft_ms"]["p50"] == 10
    for call in bench.aiperf_calls():
        with pytest.raises(ProcessLookupError):
            os.kill(call["pid"], 0)


@pytest.mark.skipif(bool(REAL_AIPERF), reason="needs the fake")
def test_aiperf_crashes(endpoint, bench, monkeypatch):
    monkeypatch.setenv("FAKE_AIPERF", "crash")
    code, last, levels = bench((1, 6), (2, 6))
    assert (code, last) == (1, "The load generator stopped unexpectedly at concurrency 1.")
    assert "Worker died, key ***" in bench.log
    assert [(x["state"], x["succeeded"]) for x in levels] == [("running", 3), ("waiting", 0)]


# --- the endpoint ---------------------------------------------------------------------------------------------------


def test_identity_becomes_active_late(endpoint, bench):
    # Two gateway nodes: one accepts the key before the other.
    endpoint.rejections = [401, 403, 200, 200, 200, 401, 500]
    assert bench((1, 2))[0] == 0
    assert endpoint.models_calls == 7 + 10
    assert "no access with ***" in bench.log


@pytest.mark.parametrize(
    ("status", "wait", "problem"),
    [(401, 0, "HTTP 401: no access with ***"), (404, 100, "HTTP 404: no access with ***")],
)
def test_endpoint_refuses(endpoint, bench, monkeypatch, status, wait, problem):
    monkeypatch.setattr(target, "READY_SECONDS", wait)
    endpoint.rejections = [status] * 1000
    code, last, levels = bench((1, 2))
    assert (code, last) == (11, f"The endpoint cannot be used at {endpoint.url}/v1/models: {problem}")
    assert endpoint.models_calls < 5 and [x["state"] for x in levels] == ["waiting"]


def test_no_connection_to_the_endpoint(bench, monkeypatch):
    monkeypatch.setattr(target, "READY_SECONDS", 0)
    code, last, _ = bench((1, 2), base_url="http://127.0.0.1:1/x/")
    assert (code, last) == (
        11,
        "The endpoint cannot be used at http://127.0.0.1:1/x/v1/models: could not connect",
    )


def test_proxy_of_the_environment_is_not_used(bench, monkeypatch):
    for name in ("http_proxy", "HTTP_PROXY"):
        monkeypatch.setenv(name, "http://127.0.0.1:1")
    monkeypatch.setattr(controlplane, "_opener", target._opener)
    assert bench((1, 2))[0] == 0


def test_check_request_fails(endpoint, bench):
    endpoint.check_status = 400
    code, last, _ = bench((1, 2))
    assert code == 11
    assert last.endswith("/v1/chat/completions: HTTP 400: request 0 failed for ***")


# --- the control plane ----------------------------------------------------------------------------------------------


def test_control_plane_is_not_ready_yet(plane, bench):
    plane.source_errors = [409, 409, 503]
    assert bench((1, 2))[0] == 0


def test_dataset_is_gone(plane, bench, monkeypatch):
    read = run.read_input

    def read_input(url, *args):
        if url.endswith("/content"):
            plane.source_errors = [410]
        return read(url, *args)

    monkeypatch.setattr(run, "read_input", read_input)
    assert bench((1, 2))[:2] == (13, "The dataset was deleted or its content has changed.")


def test_other_control_plane_errors(plane, bench):
    plane.source_errors = [403]
    assert bench((1, 2)) == (
        1,
        "The control plane refused the benchmark job. The benchmark may have been cancelled or deleted.",
        None,
    )
    code, last, _ = bench((1, 2), content_sha256="0" * 64)
    assert (code, last) == (1, "The dataset content does not have the expected sha256.")


def test_failed_uploads_during_the_run_are_not_fatal(plane, bench):
    plane.upload_errors = [500, 409]
    code, _, levels = bench((1, 2), (2, 2))
    assert code == 0 and [x["state"] for x in levels] == ["completed", "completed"]
    assert "Could not upload result.json: HTTP 500." in bench.log


def test_failed_last_upload(plane, bench):
    plane.upload_errors = [413] * 100
    code, last, _ = bench((1, 2))
    assert (code, last) == (1, "Could not upload result.json: HTTP 413.")


@pytest.mark.skipif(bool(REAL_AIPERF), reason="needs the fake")
def test_sigterm(plane, endpoint, bench, monkeypatch, tmp_path):
    monkeypatch.setenv("FAKE_AIPERF", "hang")
    bench.prepare((2, 8), (4, 8))
    with (tmp_path / "log").open("w") as log:
        process = subprocess.Popen([sys.executable, "-m", "llm_bench", "run"], stderr=log)
        deadline = time.monotonic() + 30
        while not (bench.aiperf_calls() and len(endpoint.requests) == 4) and time.monotonic() < deadline:
            time.sleep(0.05)
        time.sleep(0.5)
        start = time.monotonic()
        process.terminate()
        assert process.wait(10) == 143
        assert time.monotonic() - start < 2
    code, last, levels = bench.check(143, (tmp_path / "log").read_text())
    assert last == "The benchmark was stopped."
    assert [(x["state"], x["succeeded"]) for x in levels] == [("running", 4), ("waiting", 0)]
    with pytest.raises(ProcessLookupError):
        os.kill(bench.aiperf_calls()[0]["pid"], 0)


def test_launcher_hides_the_key(tmp_path):
    (tmp_path / "aiperf").mkdir()
    (tmp_path / "aiperf" / "cli.py").write_text(
        "import os, subprocess, sys\n"
        "def app():\n"
        "    ps = subprocess.check_output(['ps', '-ww', '-o', 'args=', '-p', str(os.getpid())], text=True)\n"
        "    print(sys.argv, 'LLM_BENCH_API_KEY' in os.environ, KEY in ps, '@LLM' in ps)\n"
        f"KEY = {KEY!r}\n"
    )
    result = subprocess.run(
        [sys.executable, load.aiperf_launch.__file__, "profile", "--api-key", "@LLM_BENCH_API_KEY"],
        env=os.environ | {"PYTHONPATH": str(tmp_path), "LLM_BENCH_API_KEY": KEY},
        capture_output=True,
        text=True,
        check=True,
    )
    assert result.stdout.strip() == f"['aiperf', 'profile', '--api-key', '{KEY}'] False False True"


# --- metrics --------------------------------------------------------------------------------------------------------


def test_metrics():
    ms = 10**6
    records = [
        Record(0, 1000 * ms, ttft_ms=100, tpot_ms=10, input_tokens=100, output_tokens=50, cached_tokens=50),
        Record(500 * ms, 2000 * ms, ttft_ms=200, tpot_ms=None, input_tokens=300, output_tokens=1, cached_tokens=None),
        Record(600 * ms, 700 * ms, error=(500, "boom")),
    ]
    assert metrics(records) == {
        "duration_seconds": 2.0,
        "output_tokens_per_second": 25.5,
        "requests_per_second": 1.0,
        "ttft_ms": {"mean": 150.0, "p50": 150.0, "p90": 190.0, "p99": 199.0},
        "tpot_ms": {"mean": 10.0, "p50": 10.0, "p90": 10.0, "p99": 10.0},
        "input_tokens_mean": 200.0,
        "output_tokens_mean": 25.5,
        "cache_hit_ratio": 0.5,  # only the request that reported cached tokens
        "error": {"status": 500, "message": "boom", "count": 1},
    }


@pytest.mark.parametrize(
    ("kind", "message"),
    [
        ("ClientConnectorDNSError", "Could not connect to the endpoint."),
        ("ServerDisconnectedError", "The connection was closed before the answer was complete."),
        ("ClientPayloadError", "The connection was closed before the answer was complete."),
        ("SocketTimeoutError", "The endpoint did not answer in time."),
        ("NoContentError", "raw"),
    ],
)
def test_error_without_status(kind, message):
    assert load._error({"code": None, "type": kind, "message": "raw"}) == (None, message)


def test_percentile():
    assert percentile([1, 2, 3, 4, 5], 90) == pytest.approx(4.6)
    assert percentile([7], 99) == 7


def test_most_common_error():
    records = [
        Record(0, 1, error=e) for e in [(400, "needs 12 tokens"), (500, "x"), (500, "y"), (400, "needs 7 tokens")]
    ]
    assert most_common_error(records) == {"status": 400, "message": "needs 12 tokens", "count": 2}
    assert most_common_error([Record(0, 1)]) is None


@pytest.mark.parametrize(
    ("body", "message"),
    [
        ('{"error": {"message": "a\\nb"}}', "a b"),
        ('{"error": "a"}', "a"),
        ('{"message": "a"}', "a"),
        ('{"detail": "a"}', "a"),
        ('{"detail": [{"msg": "a"}]}', '{"detail": [{"msg": "a"}]}'),
        ('{"object": "error", "message": "a", "code": 400}', "a"),
        ('{"error": {"code": 1}}', '{"error": {"code": 1}}'),
        ("<html>", "<html>"),
        ("[1]", "[1]"),
        ('{"message": "a\\u0000b"}', "ab"),
        ("a\0b", "ab"),
        ('{"message": "a \\ud83d"}', "a"),
        ('{"message": "a \\ud83d\\ude00"}', "a \U0001f600"),
    ],
)
def test_error_message(body, message):
    assert target.error_message(body) == message

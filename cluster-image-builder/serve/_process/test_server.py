import os
import sys
import textwrap
import time

import pytest

from serve._process import server
from serve._process.server import EngineProcess, engine_env

ENGINE = """
import http.server, subprocess, sys
child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(600)"])
print("child", child.pid, flush=True)
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.end_headers()
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
"""


def python(code):
    return lambda port: [sys.executable, "-c", textwrap.dedent(code), str(port)]


def alive(pid):
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False


def test_engine_env_keeps_the_engine_out_of_rays_python():
    env = engine_env(
        {"EXTRA": "1"},
        base={
            "NEUTREE_RAY_PYTHON_BIN": "/opt/ray/bin",
            "PATH": "/opt/ray/bin:/usr/bin",
            "PYTHONPATH": "/home/ray",
            "RAY_ADDRESS": "x",
            "CUDA_VISIBLE_DEVICES": "1",
        },
    )
    assert env == {"PATH": "/usr/bin", "CUDA_VISIBLE_DEVICES": "1", "EXTRA": "1"}


def test_stop_ends_the_engine_and_its_children():
    engine = EngineProcess(python(ENGINE), stop_timeout_s=5)
    engine.wait_ready(timeout_s=20)
    child = int(engine._tail[0].split()[1])
    assert alive(child)
    engine.stop()
    with pytest.raises(RuntimeError, match="exited"):
        engine.raise_if_exited()
    deadline = time.monotonic() + 5
    while alive(child) and time.monotonic() < deadline:
        time.sleep(0.05)
    assert not alive(child)


def test_failed_start_reports_the_engine_output():
    engine = EngineProcess(python("import sys; print('CUDA out of memory'); sys.exit(3)"))
    with pytest.raises(RuntimeError, match="(?s)code 3.*CUDA out of memory"):
        engine.wait_ready(timeout_s=20)


def test_wait_ready_timeout_stops_the_engine():
    engine = EngineProcess(python("import time; time.sleep(600)"), stop_timeout_s=2)
    with pytest.raises(TimeoutError):
        engine.wait_ready(timeout_s=0.1)
    assert engine._proc.poll() is not None


def test_port_avoids_the_ray_serve_proxy(monkeypatch):
    class Sock:
        ports = iter([8000, 23456])

        def __enter__(self):
            return self

        def __exit__(self, *args):
            pass

        def bind(self, addr):
            pass

        def getsockname(self):
            return ("127.0.0.1", next(self.ports))

    monkeypatch.setattr(server.socket, "socket", lambda *a: Sock())
    assert server.pick_free_port() == 23456

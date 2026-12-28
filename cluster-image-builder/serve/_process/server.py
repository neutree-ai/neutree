"""Lifecycle of the engine process owned by one Ray Serve replica."""

import collections
import os
import signal
import socket
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from typing import Callable, Dict, List, Mapping, Optional

# Replicas share the host network namespace, where Ray Serve's proxy owns 8000.
RAY_SERVE_PROXY_PORT = 8000
TAIL_LINES = 40
# Set by the engine image: the bin directory of the Python that runs Ray.
RAY_PYTHON_BIN_ENV = "NEUTREE_RAY_PYTHON_BIN"
# The probe must not go through a proxy set for model downloads.
_DIRECT = urllib.request.build_opener(urllib.request.ProxyHandler({}))
_RAY_PYTHON_VARS = ("PYTHONPATH", "PYTHONHOME", "VIRTUAL_ENV")


def pick_free_port() -> int:
    """Ask the kernel for a free loopback port."""
    while True:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
            sock.bind(("127.0.0.1", 0))
            port = int(sock.getsockname()[1])
        if port != RAY_SERVE_PROXY_PORT:
            return port


def engine_env(extra: Optional[Mapping[str, str]] = None, base: Optional[Mapping[str, str]] = None) -> Dict[str, str]:
    """Environment for the engine: the replica's, without what belongs to Ray's Python."""
    env = dict(os.environ if base is None else base)
    ray_bin = env.pop(RAY_PYTHON_BIN_ENV, "")
    for key in list(env):
        if key in _RAY_PYTHON_VARS or key.startswith("RAY_"):
            del env[key]
    if ray_bin:
        env["PATH"] = os.pathsep.join(p for p in env.get("PATH", "").split(os.pathsep) if p != ray_bin)
    env.update(extra or {})
    return env


class EngineProcess:
    """An engine HTTP server on a loopback port."""

    def __init__(
        self,
        build_command: Callable[[int], List[str]],
        *,
        health_path: str = "/health",
        env: Optional[Mapping[str, str]] = None,
        cwd: Optional[str] = None,
        stop_timeout_s: float = 20,
    ):
        self.port = pick_free_port()
        self.base_url = f"http://127.0.0.1:{self.port}"
        self.health_url = self.base_url + health_path
        self._stop_timeout_s = stop_timeout_s
        self._tail: collections.deque = collections.deque(maxlen=TAIL_LINES)
        # A new session, so that stop() reaches the engine's own children too.
        self._proc = subprocess.Popen(
            build_command(self.port),
            env=engine_env(env),
            cwd=cwd,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            start_new_session=True,
        )
        self._reader = threading.Thread(target=self._pump_output, name="engine-output", daemon=True)
        self._reader.start()

    def _pump_output(self) -> None:
        for raw in self._proc.stdout:
            line = raw.decode("utf-8", "replace").rstrip("\n")
            self._tail.append(line)
            print(line, file=sys.stdout, flush=True)

    def raise_if_exited(self) -> None:
        code = self._proc.poll()
        if code is None:
            return
        self._reader.join(timeout=2)
        output = "\n".join(self._tail)
        raise RuntimeError(f"engine process exited with code {code}; last output:\n{output}")

    def wait_ready(self, timeout_s: Optional[float] = None) -> None:
        """Block until the engine is healthy. Without a timeout, only its exit ends the wait."""
        deadline = None if timeout_s is None else time.monotonic() + timeout_s
        while True:
            self.raise_if_exited()
            try:
                with _DIRECT.open(self.health_url, timeout=5) as resp:
                    if resp.status < 400:
                        return
            except (urllib.error.URLError, OSError):
                pass
            if deadline is not None and time.monotonic() > deadline:
                self.stop()
                raise TimeoutError(f"engine was not ready on {self.health_url} within {timeout_s}s")
            time.sleep(1)

    def stop(self) -> None:
        """Stop the engine and every process it started."""
        if self._proc.poll() is None:
            self._signal(signal.SIGTERM)
            try:
                self._proc.wait(timeout=self._stop_timeout_s)
            except subprocess.TimeoutExpired:
                pass
        # Children may outlive the main process and keep the GPU memory.
        self._signal(signal.SIGKILL)
        self._proc.wait()

    def _signal(self, sig: int) -> None:
        try:
            os.killpg(self._proc.pid, sig)
        except (ProcessLookupError, PermissionError):
            pass

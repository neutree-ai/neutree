"""Stands in for AIPerf: takes the same arguments, sends the requests, writes the same record file.

FAKE_AIPERF=hang: stop after half of the requests and ignore SIGTERM. FAKE_AIPERF=crash: exit after half of them.
"""

import json
import os
import signal
import sys
import threading
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

args = sys.argv[1:]
mode = os.environ.get("FAKE_AIPERF", "")
key = os.environ["LLM_BENCH_API_KEY"]
start = time.monotonic()
lock = threading.Lock()
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def arg(name):
    return args[args.index(name) + 1]


def send(line):
    if time.monotonic() - start > float(arg("--benchmark-duration")):
        return
    row = json.loads(line)
    body = {
        "model": arg("--model"),
        "messages": [{"role": "user", "content": row["text"]}],
        "max_tokens": row["output_length"],
        "ignore_eos": True,
        "stream": True,
    }
    headers = {"Authorization": f"Bearer {key}", "User-Agent": arg("--header").removeprefix("User-Agent:")}
    begin = time.time_ns()
    record = {"metadata": {"request_start_ns": begin, "was_cancelled": False}, "metrics": {}, "error": None}
    try:
        request = urllib.request.Request(arg("--url") + "/v1/chat/completions", json.dumps(body).encode(), headers)
        with opener.open(request) as response:
            usage = json.loads(response.read())["usage"]
        record["metrics"] = {
            "time_to_first_token": {"value": 10.0, "unit": "ms"},
            "usage_prompt_tokens": {"value": usage["prompt_tokens"]},
            "usage_completion_tokens": {"value": usage["completion_tokens"]},
        }
    except urllib.error.HTTPError as e:
        record["error"] = {"code": e.code, "type": e.reason, "message": e.read().decode()}
    except OSError as e:
        record["error"] = {"code": None, "type": "ClientConnectorError", "message": repr(e)}
    record["metadata"]["request_end_ns"] = time.time_ns()
    with lock:
        out.write(json.dumps(record) + "\n")
        out.flush()


Path(os.environ["FAKE_AIPERF_LOG"]).open("a").write(json.dumps({"pid": os.getpid(), "args": args}) + "\n")
os.makedirs(arg("--artifact-dir"))
lines = open(arg("--input-file"), encoding="utf-8").readlines()
assert len(lines) == int(arg("--request-count"))
if mode:
    lines = lines[: len(lines) // 2]
with open(os.path.join(arg("--artifact-dir"), "profile_export.jsonl"), "w") as out:
    with ThreadPoolExecutor(int(arg("--concurrency"))) as pool:
        list(pool.map(send, lines))
    if mode == "crash":
        print("12:00:00 ERROR    Worker died, key", key, flush=True)
        sys.exit(1)
    if mode == "hang":
        out.write('{"metadata": {"request_start')  # a line that is still being written
        out.flush()
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        time.sleep(600)

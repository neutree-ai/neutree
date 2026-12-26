import json
import os
import random
import re
import subprocess
import sys
from datetime import UTC, datetime, timedelta

import pytest

from llm_bench import controlplane
from llm_bench.common import BenchError
from llm_bench.content import read_content
from llm_bench.controlplane import read_source
from llm_bench.extract import render_prompt, select, to_shapes

T0 = datetime(2026, 12, 20, 1, 0, 0, tzinfo=UTC)
SECRETS = ["zanzibar", "sk-very-secret-key", "req-", "job-token"]
PROSE = [
    " ".join(random.Random(i).choices("the quick zanzibar fox jumps over lazy dogs".split(), k=6000)) for i in range(9)
]


def chat(*texts, **extra):
    roles = ["system", "user", "assistant", "user"]
    return json.dumps(
        {"model": "m", "messages": [{"role": r, "content": t} for r, t in zip(roles, texts, strict=False)], **extra}
    )


def record(i, body=None, prompt_tokens=1200, completion_tokens=10, user_agent="curl/8", **extra):
    """The i-th request in time order. The default prompt has 4 characters per token."""
    if body is None:
        body = chat("", f"{i} " + PROSE[i % 9][: (prompt_tokens or 0) * 4])
    return {
        "request_id": f"req-{i}",
        "time": (T0 + timedelta(seconds=i)).isoformat().replace("+00:00", "Z"),
        "prompt_tokens": prompt_tokens,
        "completion_tokens": completion_tokens,
        "user_agent": user_agent,
        "request_body": body,
        "body_truncated": False,
        "body_incomplete": False,
        **extra,
    }


def newest_first(records):
    return list(reversed(records))


def shared_blocks(records):
    """For each request in time order: leading blocks seen in an earlier request, or None when unknown."""
    seen, result = set(), []
    for shape in to_shapes(select(newest_first(records), 1000).rows):
        if shape.block_ids is None:
            result.append(None)
            continue
        n = 0
        while n < len(shape.block_ids) and shape.block_ids[n] in seen:
            n += 1
        seen.update(shape.block_ids)
        result.append(n)
    return result


# --- selection ------------------------------------------------------------------------------------------------------


def test_truncation_keeps_the_newest_continuous_requests():
    records = newest_first([record(i, prompt_tokens=100 + i) for i in range(20)])
    s = select(records, 8)
    assert [r.input_tokens for r in s.rows] == [100 + i for i in range(12, 20)]
    assert s.truncated
    assert [x.timestamp_ms for x in to_shapes(s.rows)] == [i * 1000 for i in range(8)]


def test_exactly_the_maximum_is_not_truncated():
    records = newest_first([record(0, user_agent="llm-bench/1"), *[record(i) for i in range(1, 9)]])
    s = select(records, 8)
    assert (len(s.rows), s.truncated, s.excluded) == (8, False, 1)


def test_excluded_and_skipped_records_do_not_use_up_the_maximum():
    records = [
        record(0),
        record(1, user_agent="llm-bench/0.1.0"),
        record(2, completion_tokens=0),
        record(3, prompt_tokens=None),
        record(4, user_agent="my-llm-bench/1"),
        record(5, user_agent=None),
    ]
    s = select(newest_first(records), 3)
    assert (len(s.rows), s.truncated, s.excluded) == (3, False, 1)


def test_too_many_tokens():
    with pytest.raises(BenchError) as e:
        select((record(i, prompt_tokens=10**6) for i in range(1000)), 1000)
    assert e.value.exit_code == 4


# --- prefixes -------------------------------------------------------------------------------------------------------


def test_common_prefix_is_shared_and_only_from_the_start():
    system, tail = PROSE[0][:8192], PROSE[1][:4000]
    records = [
        record(0, chat(system, "a" + tail), 3048),
        record(1, chat(system, "b" + tail), 3048),  # same system prompt; the equal tail comes after a difference
        record(2, chat("x" + system, "a" + tail), 3048),
    ]
    first, second, third = shared_blocks(records)
    assert first == third == 0
    assert second in (3, 4)  # 4 blocks, minus the one that the role marker can push over the border


def test_conversation_grows():
    history = [PROSE[0][:6000], PROSE[1][:6000]]
    records = [record(0, chat(*history), 3000), record(1, chat(*history, PROSE[2][:6000]), 4500)]
    assert shared_blocks(records) in ([0, 5], [0, 4])


@pytest.mark.parametrize(
    "bad",
    [
        {"body_truncated": True},
        {"body_incomplete": True},
        {"request_body": ""},
        {"request_body": None},
        {"request_body": '{"messages": ['},
        {"request_body": '{"model": "m"}'},
    ],
)
def test_request_without_usable_body_shares_nothing(bad):
    body = chat(PROSE[0][:4800])
    records = [record(0, body), record(1, body), record(2, body) | bad, record(3, body)]
    shared = shared_blocks(records)
    assert shared[0] == 0 and shared[2] is None
    assert shared[1] == shared[3] == 2


@pytest.mark.parametrize(
    ("a", "b"),
    [
        ({"tools": [{"name": "a"}]}, {"tools": [{"name": "b"}]}),
        ({"system": "a"}, {"system": "b"}),
        ({"messages": [{"role": "user", "content": "x"}]}, {"messages": [{"role": "system", "content": "x"}]}),
        (
            {"messages": [{"role": "user", "content": [{"type": "image_url", "image_url": {"url": "A" * 5000}}]}]},
            {"messages": [{"role": "user", "content": [{"type": "image_url", "image_url": {"url": "B" * 5000}}]}]},
        ),
        (
            {"messages": [{"role": "assistant", "content": None, "tool_calls": [{"function": {"name": "a"}}]}]},
            {"messages": [{"role": "assistant", "content": None, "tool_calls": [{"function": {"name": "b"}}]}]},
        ),
    ],
)
def test_different_requests_render_differently(a, b):
    base = {"messages": [{"role": "user", "content": "x"}]}
    ra, rb = render_prompt(json.dumps(base | a)), render_prompt(json.dumps(base | b))
    assert ra != rb
    assert max(len(ra), len(rb)) < 1000  # an image does not count as text


def test_render_other_apis():
    assert render_prompt('{"prompt": "abc"}') == "abc"
    assert render_prompt('{"prompt": ["abc", "d"]}') == '"abc""d"'
    assert render_prompt('{"instructions": "be kind", "input": "abc"}') == "be kindabc"
    assert (
        render_prompt('{"messages": [{"role": "user", "content": [{"type": "text", "text": "hi"}]}]}') == "<|user|>hi"
    )


# --- end to end -----------------------------------------------------------------------------------------------------


@pytest.fixture
def run(plane, data_dir):
    def run(max_requests="1000", token="job-token", **env):
        result = subprocess.run(
            [sys.executable, "-m", "llm_bench", "dataset", "extract"],
            env=os.environ
            | {
                "CONTROL_PLANE_DATASET_SOURCE_URL": f"{plane.url}/api/v1/datasets/default/d/source",
                "DATASET_MAX_REQUESTS": max_requests,
                "CONTROL_PLANE_ARTIFACT_URL": f"{plane.url}/api/v1/jobs/default/dataset-1/artifacts",
                "CONTROL_PLANE_ARTIFACT_TOKEN": token,
                "LLM_BENCH_DATA_DIR": str(data_dir),
            }
            | env,
            capture_output=True,
            text=True,
            timeout=120,
        )
        output = result.stdout + result.stderr
        assert "Traceback" not in output
        for secret in SECRETS:
            assert secret not in output
        return result.returncode, output.strip().split("\n")[-1]

    return run


def test_extract_end_to_end(plane, run, tmp_path):
    system = PROSE[0][:4400]
    bodies = [chat(system, f"sk-very-secret-key {i} {PROSE[i % 9][:3000]}") for i in range(130)]
    records = [record(i, bodies[i], prompt_tokens=1800, user_agent=f"req-{i}") for i in range(130)]
    records[60]["user_agent"] = "llm-bench/0.1.0"
    records[61]["body_truncated"] = True
    plane.records = newest_first(records)
    plane.source_errors = [409, 409, 500]
    plane.upload_errors = [503]
    plane.cut_pages = 1
    plane.repeat_last = 2
    for secret in SECRETS[:3]:  # positive control for the search below
        assert secret in json.dumps(plane.records)

    code, last = run("100")
    assert code == 0, last
    assert plane.upload_order == ["content", "dataset.json"]

    (tmp_path / "content").write_bytes(plane.artifacts["content"])
    requests = list(read_content(str(tmp_path / "content")))
    summary = json.loads(plane.artifacts["dataset.json"])
    everything = json.dumps(summary) + "".join(repr(r) for r in requests)
    for secret in SECRETS:
        assert secret not in everything

    # requests 29 to 129 without number 60
    assert len(requests) == summary["requests"] == 100
    assert [r.timestamp_ms for r in requests] == [(i - 29) * 1000 for i in range(29, 130) if i != 60]
    assert all(r.input_tokens == 1800 and r.output_tokens == 10 for r in requests)
    assert [r.shared_prefix_tokens for r in requests] == [0] + [1024 if i != 31 else None for i in range(1, 100)]
    assert len({r.text[:3000] for r in requests}) == 2  # one shared prefix, one request with an unknown prefix
    assert summary["shared_prefix_ratio"] == round(98 * 1024 / (100 * 1800), 4)
    assert summary["covered_start"] == "2026-12-20T01:00:29.000Z"
    assert summary["covered_end"] == "2026-12-20T01:02:09.000Z"
    assert summary["truncated"] is True
    assert summary["excluded_requests"] == 1
    assert summary["prefix_unknown_requests"] == 1


def test_no_matching_requests(plane, run):
    assert run() == (3, "The time range has no usable request.")
    plane.records = [record(0, user_agent="llm-bench/1"), record(1, completion_tokens=0)]
    assert run()[0] == 3
    assert not plane.artifacts


REFUSED = "The control plane refused to return the source requests. The dataset may have been cancelled or deleted."


@pytest.mark.parametrize(
    ("status", "code", "message"),
    [
        (503, 5, "The control plane has no access log storage."),
        (
            403,
            1,
            "The control plane refused to return the source requests. The dataset may have been cancelled or deleted.",
        ),
        (404, 1, "Could not read the source requests: HTTP 404."),
    ],
)
def test_source_errors_without_retry(plane, run, status, code, message):
    plane.records = [record(0)]
    plane.source_errors = [status]
    assert run() == (code, message)
    assert plane.calls["source"] == 1


def test_other_failures(plane, run):
    plane.records = [record(0)]
    plane.upload_errors = [413]
    assert run() == (1, "Could not upload content: HTTP 413.")
    assert plane.calls["upload"] == 1
    assert run(token="wrong") == (1, "Could not read the source requests: HTTP 401.")
    assert run(CONTROL_PLANE_DATASET_SOURCE_URL="") == (
        1,
        "The environment variable CONTROL_PLANE_DATASET_SOURCE_URL is not set.",
    )
    assert run("0")[0] == 1


def test_unexpected_error_does_not_print_values(plane, run):
    plane.records = [record(0, time="zanzibar")]
    code, last = run()
    assert code == 1
    assert re.fullmatch(r"Internal error: ValueError at extract\.py:\d+", last)


def test_retry_gives_up(plane, monkeypatch):
    monkeypatch.setattr(controlplane.time, "sleep", lambda seconds: None)
    plane.source_errors = [500] * 100
    with pytest.raises(BenchError, match="HTTP 500"):
        list(read_source(plane.url, plane.token))
    assert plane.calls["source"] == controlplane.ATTEMPTS

    monkeypatch.setattr(controlplane, "NOT_READY_WAIT_SECONDS", -1)
    plane.source_errors = [409]
    with pytest.raises(BenchError, match="did not become ready"):
        list(read_source(plane.url, plane.token))


def test_connection_refused(monkeypatch):
    monkeypatch.setattr(controlplane.time, "sleep", lambda seconds: None)
    with pytest.raises(BenchError, match="ConnectionRefusedError"):
        list(read_source("http://127.0.0.1:1", "t"))

import pytest
import zstandard

from llm_bench import content
from llm_bench.common import BenchError
from llm_bench.content import Request, histogram, read_content, summarize, token_stats, write_content

REQUESTS = [Request("héllo\n\u2028世界", 4, 2, 0, 0), Request("x" * 5000, 700, 9, 512, 15), Request("y", 1, 1)]


def test_round_trip_is_exact_and_deterministic(tmp_path):
    a, b = tmp_path / "a", tmp_path / "b"
    write_content(str(a), REQUESTS)
    write_content(str(b), REQUESTS)
    assert a.read_bytes() == b.read_bytes()
    assert list(read_content(str(a))) == REQUESTS
    lines = zstandard.ZstdDecompressor().decompress(a.read_bytes()).decode().split("\n")
    assert lines[2] == (
        '{"text":"y","input_tokens":1,"output_tokens":1,"shared_prefix_tokens":null,"timestamp_ms":null}'
    )
    assert lines[3:] == [""]


@pytest.mark.parametrize("limit", ["MAX_CONTENT_BYTES", "MAX_EXPANDED_BYTES"])
def test_content_too_large(tmp_path, monkeypatch, limit):
    monkeypatch.setattr(content, limit, 100)
    with pytest.raises(BenchError) as e:
        write_content(str(tmp_path / "a"), REQUESTS)
    assert e.value.exit_code == 4


def test_token_stats_use_nearest_rank():
    assert token_stats(list(range(1, 11))) == {"mean": 5.5, "p50": 5, "p90": 9, "max": 10}
    assert token_stats([7]) == {"mean": 7.0, "p50": 7, "p90": 7, "max": 7}


@pytest.mark.parametrize("values", [[1], [1024] * 3, [1, 2, 3, 100, 121298], [5, 6, 7, 8, 9, 10, 11]])
def test_histogram_covers_every_value(values):
    h = histogram(values)
    assert len(h["edges"]) == len(h["counts"]) + 1
    assert h["edges"] == sorted(set(h["edges"]))
    assert h["counts"][0] and h["counts"][-1]
    for low, high, count in zip(h["edges"], h["edges"][1:], h["counts"], strict=False):
        assert count == sum(low <= v < high for v in values)
    assert sum(h["counts"]) == len(values)


def test_summary_shared_prefix_ratio():
    s = summarize(REQUESTS, excluded_requests=3)
    assert s["shared_prefix_ratio"] == round(512 / 705, 4)  # the unknown request counts in the total
    assert (s["requests"], s["prefix_unknown_requests"], s["excluded_requests"]) == (3, 1, 3)
    assert summarize([REQUESTS[2]])["shared_prefix_ratio"] is None

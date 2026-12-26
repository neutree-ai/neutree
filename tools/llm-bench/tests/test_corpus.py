import json
from importlib import resources

import pytest
import zstandard

from llm_bench.common import BenchError
from llm_bench.corpus import (
    MIN_CACHE_TOKENS,
    PASSES,
    Filler,
    load_tokenizer,
    read_image_corpus,
)
from llm_bench.fill import Shape, fill


def test_selection():
    ids = json.loads(resources.files("llm_bench").joinpath("selection.json").read_text())
    assert len(ids["questions"]) == 1000
    conversations = [{i.split("_")[0] for i in part} for part in ids.values()]
    assert len(set.union(*conversations)) == sum(map(len, conversations))  # no conversation is in two parts


def test_image_corpus_wraps(tmp_path):
    texts = [f"text {i}" for i in range(10)]
    path = tmp_path / "c"
    path.write_bytes(zstandard.compress("".join(json.dumps(t) + "\n" for t in texts).encode()))
    assert list(read_image_corpus(str(path), 0.35)) == (texts[3:] + texts[:3]) * PASSES
    assert list(read_image_corpus(str(path), 0.0)) == texts * PASSES


@pytest.fixture
def filler(data_dir):
    return Filler(load_tokenizer(str(data_dir / "tokenizer.json")), read_image_corpus(data_dir / "corpus.jsonl.zst", 0))


@pytest.mark.parametrize("sizes", [[1], [5], [17], [512, 512], [512, 512, 3]])
def test_take_is_exact(filler, sizes):
    for before in ("", "bab", "bab."):
        blocks = filler.take(sizes, before)
        assert [filler.count(b) for b in blocks] == sizes


def test_take_has_no_common_start_when_the_corpus_repeats(data_dir):
    """Public conversations often start with the same popular prompt."""
    popular = " ".join(["bab"] * 200)
    texts = [popular, popular, popular + "\n\n" + " ".join(["bad"] * 300)]
    filler = Filler(load_tokenizer(str(data_dir / "tokenizer.json")), texts)
    a, b = filler.take([100])[0], filler.take([100])[0]
    assert a.split()[:MIN_CACHE_TOKENS] != b.split()[:MIN_CACHE_TOKENS]


def test_corpus_exhausted(data_dir):
    filler = Filler(load_tokenizer(str(data_dir / "tokenizer.json")), ["bab bad"] * 10)
    with pytest.raises(BenchError) as e:
        filler.take([100])
    assert e.value.exit_code == 4


def test_fill_very_long_request(filler):
    length = 300 * 512 + 7
    (request,) = fill([Shape(length, 1, [])], filler)
    assert filler.count(request.text) == length


def test_fill_shares_text_only_for_equal_ids(filler):
    shapes = [
        Shape(1300, 1, ["a", "b", "c"]),
        Shape(1300, 1, ["a", "b", "d"]),  # leaves the first request after two blocks
        Shape(1300, 1, ["a", "b", "c"]),  # the same request again, including the partial last block
        Shape(1024, 1, ["a"]),  # its second block is not shared with anyone
        Shape(1024, 1, ["a"]),
        Shape(1300, 1, None),  # unknown prefix
        Shape(1300, 1, []),
    ]
    requests = list(fill(shapes, filler))
    assert [r.shared_prefix_tokens for r in requests] == [0, 1024, 1300, 512, 512, None, 0]
    assert all(filler.count(r.text) == r.input_tokens for r in requests)
    for i, a in enumerate(requests):
        for b in requests[:i]:
            ids_a, ids_b = shapes[i].block_ids or [], shapes[requests.index(b)].block_ids or []
            common = 0
            while common < min(len(ids_a), len(ids_b)) and ids_a[common] == ids_b[common]:
                common += 1
            words_a, words_b = tokens(a.text), tokens(b.text)
            same = next((k for k, (x, y) in enumerate(zip(words_a, words_b, strict=False)) if x != y), None)
            if same is None:
                assert a.text == b.text and ids_a == ids_b
            else:
                assert common * 512 <= same < common * 512 + MIN_CACHE_TOKENS + 1


def tokens(text):
    return text.replace("\n\n", " \n\n ").split(" ")

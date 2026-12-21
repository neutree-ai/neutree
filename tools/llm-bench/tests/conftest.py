"""Shared fixtures: a small tokenizer and corpus."""

from __future__ import annotations

import json
import random

import pytest
import zstandard
from tokenizers import Regex, Tokenizer, models, pre_tokenizers

WORDS = [f"{a}{b}{c}" for a in "bdfgklmnprst" for b in "aeiou" for c in "bdglmnprst"]


@pytest.fixture(scope="session")
def data_dir(tmp_path_factory):
    """The image data directory, with a word-level tokenizer: one token per word or blank line."""
    directory = tmp_path_factory.mktemp("data")
    vocab = {w: i for i, w in enumerate(["[UNK]", "\n\n", *WORDS])}
    tokenizer = Tokenizer(models.WordLevel(vocab, unk_token="[UNK]"))
    # "\n\n" is one token, like in the reference tokenizer
    tokenizer.pre_tokenizer = pre_tokenizers.Sequence(
        [pre_tokenizers.Split(Regex(r"\n+"), "isolated"), pre_tokenizers.Split(" ", "removed")]
    )
    tokenizer.save(str(directory / "tokenizer.json"))
    rng = random.Random(1)
    lines = []
    for _ in range(300):
        paragraphs = [" ".join(rng.choices(WORDS, k=rng.randint(20, 200))) for _ in range(20)]
        lines.append(json.dumps("\n\n".join(paragraphs)) + "\n")
    (directory / "corpus.jsonl.zst").write_bytes(zstandard.compress("".join(lines).encode()))
    return directory

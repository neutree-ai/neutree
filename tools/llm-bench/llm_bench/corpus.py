"""The public text that fills requests: source, storage, and cutting to an exact number of tokens."""

from __future__ import annotations

import io
import itertools
import json
import os
import sys
import unicodedata
from collections.abc import Iterable, Iterator
from dataclasses import dataclass
from importlib import resources

import zstandard
from tokenizers import Tokenizer

from llm_bench.common import EXIT_CONTENT_TOO_LARGE, BenchError, log

# A large dataset needs more text than the corpus has, so text repeats. This is harmless: engines only cache prefixes,
# and Filler never starts two pieces with the same text. The passes give more than the limit of an expanded dataset.
PASSES = 16

# Engines cache prefixes in blocks of at least this many tokens.
MIN_CACHE_TOKENS = 16


def load_tokenizer(path: str) -> Tokenizer:
    tokenizer = Tokenizer.from_file(path)
    tokenizer.no_truncation()
    tokenizer.no_padding()
    return tokenizer


# --- source ---------------------------------------------------------------------------------------------------------


@dataclass
class Selection:
    """The ShareGPT conversations that curate/curate.py chose. No conversation is in two lists."""

    questions: list[dict]  # the first question of each is a request of the "sharegpt" dataset
    builtin: list[dict]  # filler text of the builtin datasets
    image: list[dict]  # filler text of `dataset extract`


def clean(text: str) -> str:
    return unicodedata.normalize("NFC", text.replace("\r\n", "\n")).strip()


def load_selection(sharegpt_json: str) -> Selection:
    ids = json.loads(resources.files("llm_bench").joinpath("selection.json").read_text("utf-8"))
    wanted = {i for part in ids.values() for i in part}
    with open(sharegpt_json, encoding="utf-8", errors="replace") as f:
        found = {c["id"]: c for c in json.load(f) if c["id"] in wanted}
    return Selection(**{name: [_conversation(found[i]) for i in part] for name, part in ids.items()})


def _conversation(raw: dict) -> dict:
    turns = [(t["from"], clean(t["value"])) for t in raw["conversations"]]
    return {"id": raw["id"], "turns": [(role, text) for role, text in turns if text]}


def conversation_text(conversation: dict) -> str:
    return "\n\n".join(text for _, text in conversation["turns"])


# --- image corpus ---------------------------------------------------------------------------------------------------


def write_image_corpus(sharegpt_json: str, path: str) -> None:
    """Write the corpus of `dataset extract`: a zstd file with one JSON string per line."""
    texts = [conversation_text(c) for c in load_selection(sharegpt_json).image]
    with open(path, "wb") as f:
        f.write(zstandard.ZstdCompressor(level=19).compress("".join(json.dumps(t) + "\n" for t in texts).encode()))
    size = sum(len(t.encode()) for t in texts)
    log(f"corpus: {len(texts)} conversations, {size} bytes of text, {os.path.getsize(path)} bytes compressed")


def read_image_corpus(path: str, start: float) -> Iterator[str]:
    """PASSES times every text, beginning at the relative position start (0 to 1) and wrapping around."""

    def lines() -> Iterator[str]:
        with open(path, "rb") as f, zstandard.ZstdDecompressor().stream_reader(f) as reader:
            yield from io.TextIOWrapper(reader, encoding="utf-8")

    count = sum(1 for _ in lines())
    first = int(count * start)
    repeated = (line for _ in range(PASSES + 1) for line in lines())
    yield from map(json.loads, itertools.islice(repeated, first, first + PASSES * count))


# --- cutting --------------------------------------------------------------------------------------------------------


class Filler:
    """Cuts a stream of texts into pieces of an exact token length. Two pieces never start with the same text."""

    def __init__(self, tokenizer: Tokenizer, texts: Iterable[str]):
        self._tokenizer = tokenizer
        self._texts = iter(texts)
        self._text = ""
        self._offsets: list[tuple[int, int]] = []
        self._pos = 0
        self._starts: set[int] = set()  # hashes of the first MIN_CACHE_TOKENS of every piece

    def _need(self, tokens: int) -> None:
        """Make at least this many tokens available after the current position."""
        while len(self._offsets) - self._pos < tokens:
            batch = [t + "\n\n" for _, t in zip(range(64), self._texts, strict=False)]
            if not batch:
                raise BenchError(
                    "The requests need more text than a dataset can hold. Reduce the number of requests.",
                    EXIT_CONTENT_TOO_LARGE,
                )
            used = self._offsets[self._pos][0] if self._pos < len(self._offsets) else len(self._text)
            base = max(0, used - 2)  # keep what _is_paragraph_start looks back at
            self._text = self._text[base:]
            self._offsets = [(a - base, b - base) for a, b in self._offsets[self._pos :]]
            self._pos = 0
            encodings = self._tokenizer.encode_batch(batch, add_special_tokens=False)
            for text, encoding in zip(batch, encodings, strict=True):
                shift = len(self._text)
                self._offsets += [(a + shift, b + shift) for a, b in encoding.offsets]
                self._text += text

    def _is_paragraph_start(self, i: int) -> bool:
        start = self._offsets[i][0]
        return self._text[start].isalpha() and (start == 0 or self._text[start - 2 : start] == "\n\n")

    def _splits_character(self, i: int) -> bool:
        return i > 0 and self._offsets[i][0] < self._offsets[i - 1][1]

    def count(self, text: str) -> int:
        return len(self._tokenizer.encode(text, add_special_tokens=False).ids)

    def take(self, sizes: list[int], before: str = "") -> list[str]:
        """Consecutive blocks with the given token counts, starting at a new paragraph.

        before is the shared prefix that the blocks follow, if any. The first tokens differ from those of every earlier
        call, so two calls never share a cacheable prefix.
        """
        total = sum(sizes)
        # The separator must not merge with the last token before it. "\n\n" is one token after a letter or digit, but
        # it merges with punctuation. A space becomes part of the next word.
        prefix = "" if not before or total < MIN_CACHE_TOKENS else "\n\n" if before[-1].isalnum() else " "
        lead = 1 if prefix == "\n\n" else 0
        n = total - lead
        while True:
            self._need(n + 1)
            i = self._pos
            self._pos += 1
            if not self._is_paragraph_start(i):
                continue
            cuts, at = [i], i - lead
            for size in sizes:
                at += size
                cuts.append(at)
            if any(self._splits_character(c) for c in cuts):
                continue
            begin = [self._offsets[c][0] for c in cuts]
            head = hash(self._text[begin[0] : self._offsets[i + min(n, MIN_CACHE_TOKENS)][0]])
            if n >= MIN_CACHE_TOKENS and head in self._starts:
                continue
            blocks = [self._text[a:b] for a, b in zip(begin, begin[1:], strict=False)]
            blocks[0] = prefix + blocks[0]
            if self.count("".join(blocks)) != total:  # a cut inside a word can change how its parts are tokenized
                continue
            self._starts.add(head)
            self._pos = cuts[-1]
            return blocks


def main() -> None:
    """python -m llm_bench.corpus <sharegpt.json> <output>: used by the image build."""
    write_image_corpus(sys.argv[1], sys.argv[2])


if __name__ == "__main__":
    main()

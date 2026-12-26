"""Turns request shapes into requests with text."""

from __future__ import annotations

from collections.abc import Hashable, Iterable, Iterator
from dataclasses import dataclass

from llm_bench.content import BLOCK_TOKENS, Request
from llm_bench.corpus import Filler

# A very long request is cut in several takes, because the tokens of one take are in memory at the same time.
BLOCKS_PER_TAKE = 128


@dataclass
class Shape:
    input_tokens: int
    output_tokens: int
    # Ids of the leading blocks. An id stands for a block and everything before it. Blocks after the listed ones
    # are not shared with any other request. None: nothing is known about the prefix.
    block_ids: list[Hashable] | None
    timestamp_ms: int | None = None


def fill(shapes: Iterable[Shape], filler: Filler) -> Iterator[Request]:
    """Equal block ids get equal text, different ids get different text."""
    texts: dict[Hashable, str] = {}
    for shape in shapes:
        ids = shape.block_ids or []
        sizes = [BLOCK_TOKENS] * (shape.input_tokens // BLOCK_TOKENS)
        if rest := shape.input_tokens % BLOCK_TOKENS:
            sizes.append(rest)
        shared = 0
        while shared < len(ids) and ids[shared] in texts:
            shared += 1
        blocks = [texts[i] for i in ids[:shared]]
        while len(blocks) < len(sizes):
            take = sizes[len(blocks) : len(blocks) + BLOCKS_PER_TAKE]
            blocks += filler.take(take, before=blocks[-1] if blocks else "")
        texts.update(zip(ids[shared:], blocks[shared:], strict=False))
        yield Request(
            text="".join(blocks),
            input_tokens=shape.input_tokens,
            output_tokens=shape.output_tokens,
            shared_prefix_tokens=None if shape.block_ids is None else sum(sizes[:shared]),
            timestamp_ms=shape.timestamp_ms,
        )

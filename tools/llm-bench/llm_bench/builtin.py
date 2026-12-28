"""`llm-bench dataset build-builtin`: build the datasets that ship with the control plane."""

from __future__ import annotations

import hashlib
import json
import os
import urllib.request
from collections.abc import Iterator

from tokenizers import Tokenizer

from llm_bench.common import BenchError, log
from llm_bench.content import Request, file_identity, read_content, summarize, write_content
from llm_bench.corpus import PASSES, Filler, conversation_text, load_selection, load_tokenizer
from llm_bench.fill import Shape, fill

REQUESTS = 1000
MAX_TOTAL_BYTES = 20 << 20

# The Dockerfile pins the same ShareGPT and tokenizer files.
SOURCES = {
    "sharegpt.json": (
        "https://huggingface.co/datasets/anon8231489123/ShareGPT_Vicuna_unfiltered/resolve/"
        "192ab2185289094fc556ec8ce5ce1e8e587154ca/ShareGPT_V3_unfiltered_cleaned_split.json",
        "35f0e213ce091ed9b9af2a1f0755e9d39f9ccec34ab281cd4ca60d70f6479ba4",
    ),
    "toolagent_trace.jsonl": (
        "https://raw.githubusercontent.com/kvcache-ai/Mooncake/f6efa278f3378df138c344f24754ace021e0f8e4/"
        "FAST25-release/traces/toolagent_trace.jsonl",
        "48a2db1a13d3bc05e6330140c64f604ba366df20d3c9e128b5c35a01c1fa5f71",
    ),
    "tokenizer.json": (
        "https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct/resolve/"
        "7ae557604adf67be50417f59c2c2f167def9a775/tokenizer.json",
        "c0382117ea329cdf097041132f6d735924b697924d6f6fc3945713e96ce87539",
    ),
}

SHAREGPT_SOURCE = "ShareGPT (anon8231489123/ShareGPT_Vicuna_unfiltered)"
MOONCAKE_SOURCE = "Mooncake FAST'25 toolagent trace (kvcache-ai/Mooncake)"
FIXED = {
    "fixed-1k-128": (
        1024,
        128,
        "1K in / 128 out",
        "Short answers to medium prompts, such as classification or extraction.",
    ),
    "fixed-1k-1k": (1024, 1024, "1K in / 1K out", "Medium prompts with long answers, such as chat and writing."),
    "fixed-8k-1k": (
        8192,
        1024,
        "8K in / 1K out",
        "Long prompts with long answers, such as document summaries and questions over retrieved text.",
    ),
}


def fetch_sources(directory: str) -> dict[str, str]:
    """Download the missing source files and check every sha256."""
    os.makedirs(directory, exist_ok=True)
    paths = {}
    for name, (url, sha256) in SOURCES.items():
        path = paths[name] = os.path.join(directory, name)
        if not os.path.exists(path):
            log(f"download {url}")
            urllib.request.urlretrieve(url, path + ".part")
            os.replace(path + ".part", path)
        with open(path, "rb") as f:
            if hashlib.file_digest(f, "sha256").hexdigest() != sha256:
                raise BenchError(f"{path} does not have the expected sha256 {sha256}")
    return paths


def question(conversation: dict, tokenizer: Tokenizer) -> Request | None:
    """The first question of a conversation as a request, or None if it or its answer is not usable."""
    turns = conversation["turns"]
    # The source splits long conversations; "_0" is the part that has the first turn.
    if not conversation["id"].endswith("_0") or [role for role, _ in turns[:2]] != ["human", "gpt"]:
        return None
    lengths = [len(e.ids) for e in tokenizer.encode_batch([turns[0][1], turns[1][1]], add_special_tokens=False)]
    if len(turns[0][1].split()) < 5 or min(lengths) < 8:
        return None
    return Request(turns[0][1], *lengths, shared_prefix_tokens=0)


def trace_shapes(path: str) -> Iterator[Shape]:
    with open(path, encoding="utf-8") as f:
        for _, line in zip(range(REQUESTS), f, strict=False):
            row = json.loads(line)
            yield Shape(row["input_length"], row["output_length"], row["hash_ids"], row["timestamp"])


def build(source_dir: str, out_dir: str) -> None:
    sources = fetch_sources(source_dir)
    tokenizer = load_tokenizer(sources["tokenizer.json"])
    selection = load_selection(sources["sharegpt.json"])
    # One filler for all datasets, so two requests never start with the same text.
    filler = Filler(tokenizer, [conversation_text(c) for c in selection.builtin] * PASSES)

    os.makedirs(out_dir, exist_ok=True)
    catalog = []

    def add(name: str, display_name: str, description: str, source: str, requests) -> None:
        path = os.path.join(out_dir, f"{name}.jsonl.zst")
        write_content(path, requests)
        catalog.append(
            {
                "name": name,
                "display_name": display_name,
                "description": description,
                **file_identity(path),
                "source": source,
                "license": "Apache-2.0",
                "summary": summarize(read_content(path)),
            }
        )
        log(f"{name}: {catalog[-1]['content_size']} bytes")

    for name, (input_tokens, output_tokens, display_name, description) in FIXED.items():
        shapes = [Shape(input_tokens, output_tokens, []) for _ in range(REQUESTS)]
        add(name, display_name, description, SHAREGPT_SOURCE, fill(shapes, filler))
    add(
        "sharegpt",
        "ShareGPT chat",
        "Real first questions from chat users, with their natural mix of lengths.",
        SHAREGPT_SOURCE,
        (question(c, tokenizer) for c in selection.questions),
    )
    add(
        "agent-toolcall",
        "Agent tool calls",
        "Long agent and tool-calling prompts that share prefixes, in the order and at the times of a real service.",
        f"{MOONCAKE_SOURCE}; text from {SHAREGPT_SOURCE}",
        fill(trace_shapes(sources["toolagent_trace.jsonl"]), filler),
    )

    total = sum(entry["content_size"] for entry in catalog)
    if total > MAX_TOTAL_BYTES:
        raise BenchError(f"the builtin datasets have {total} bytes in total, the limit is {MAX_TOTAL_BYTES}")
    with open(os.path.join(out_dir, "catalog.json"), "w", encoding="utf-8") as f:
        json.dump(catalog, f, indent=2, ensure_ascii=False)
        f.write("\n")
    log(f"wrote {len(catalog)} datasets, {total} bytes, to {out_dir}")

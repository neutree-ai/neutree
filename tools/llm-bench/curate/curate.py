"""Choose the ShareGPT conversations that llm-bench may use, and write their ids to llm_bench/selection.json.

The builds read only that file, so they do not need this tool and do not depend on the platform. Run it by hand to
change the selection. The source has much more text than needed, so every rule prefers to drop too much.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
from bisect import bisect
from collections import Counter, defaultdict
from collections.abc import Iterable, Iterator
from pathlib import Path

from tokenizers import Tokenizer

from llm_bench.builtin import REQUESTS, fetch_sources, question
from llm_bench.common import log
from llm_bench.content import Request
from llm_bench.corpus import clean, load_tokenizer

HERE = Path(__file__).parent

# Conversations that the rules accept, rejected in a review of the result.
_REVIEWED_OUT = frozenset(
    "PoBCMZK lnVPL8X 1KouO6x keDuxfX 49ahhni CkqXMqe OHeyopN oiuaEdU 6MGtuIO KUpePUs "
    "ucCa2DX IZ2mrT8 twy4boL Xbsvzwv FYt5YS9 gB28Mwe hf28D2r YEVvSqz ndeDkrK".split()
)

# The other senders in the source are users: "human" and "user".
_ASSISTANTS = {"gpt", "chatgpt", "bing", "bard"}

# Text about private persons is nearly always pasted, and a short message has no room for a pasted document.
MAX_HUMAN_CHARS = 300

_BLOCKLIST = frozenset(
    line for line in (HERE / "blocklist.txt").read_text("utf-8").split("\n") if line and not line.startswith("#")
)
_STOP_WORDS = frozenset(
    "a an and are as at be by can for from if in is it of on or that the this to with you your".split()
)
_FOREIGN_WORDS = frozenset(
    "como del las los para por que una uno con esta uma dos les des une est pour dans avec sur vous qui "
    "und der das ist nicht ein eine mit von che della sono per het een niet voor yang untuk dengan".split()
)
# Cyrillic to Georgian, Hangul, Kana, Han and the scripts between them
_OTHER_SCRIPT = re.compile("[\u0400-\u1cff\u2e80-\ud7ff\uf900-\ufaff]")

_PATTERNS = {
    # chat template and end-of-text markers of common models
    "control marker": re.compile(r"<\|[^|\n]{1,40}\|>|</?s>|<(?:bos|eos|pad|unk)>|\[/?INST\]|<</?SYS>>"),
    "control character": re.compile(
        "[\x00-\x08\x0b-\x1f\x7f-\x9f\u200b-\u200f\u2028-\u202e\u2060-\u2064\ue000-\uf8ff\ufeff\ufffd]"
    ),
    # f*ck: the source escapes some asterisks
    "blocked word": re.compile(r"\b(?:f(?:\\?\*)+(?:u?ck|k)|sh?(?:\\?\*)+t|b(?:\\?\*)+t?ch|s(?:\\?\*)+x)", re.I),
    "email": re.compile(r"(?<![\w.+-])[\w.+-]{1,64}\s?(?:@|\[at\]|\(at\))\s?[\w-]{1,64}\.[a-zA-Z]{2,}"),
    # nine or more digits with optional separators: phone, card and identity numbers
    "personal data": re.compile(
        r"(?i:\bmy name is\b|\blinkedin\b|\br[eé]sum[eé]\b|\bcurriculum vitae\b|\bcv\b|\bpassport\b|\bdate of birth\b)"
        r"|\b(?:Mr|Mrs|Ms|Dr)\.? [A-Z][a-z]+"
        # the location line of a copied profile
        r"|(?m:^[A-Z][\w .-]+, [A-Z][\w .-]+, (?:United States|United Kingdom|Canada|Australia|India|Germany)$)"
    ),
    "user name": re.compile(
        r"(?:/Users|/home|\\Users)[\\/]+\w|\w@[A-Za-z]"  # home directories, shell prompts and remote hosts
        r"|\b(?:github|gitlab|twitter|facebook|instagram|medium|reddit)\.com/\w|\bt\.me/\w|\byoutube\.com/(?:@|c/|user/)"
        r"|\b(?:docs|drive)\.google\.com/\w|\b(?:dropbox|docsend)\.com/\w"  # links to private files
        r"|(?i:@author\b|\bauthors?:|\b(?:created|written|posted|reviewed) by\b|\bcopyright (?:\(c\)|©|\d))"
    ),
    "phone or long number": re.compile(r"(?<![\w.])\+?\(?\d(?:[ ().-]{0,2}\d){8,}"),
    "key or token": re.compile(
        r"\b(?:sk|pk|rk)[-_][\w-]{16,}|\bAKIA[0-9A-Z]{12,}|\bAIza[\w-]{30,}|\bgh[pousr]_\w{20,}|\bxox[abprs]-[\w-]{10,}"
        r"|\beyJ[\w-]{10,}\.|-----BEGIN "
        # any run of 32 or more characters that mixes letters and digits
        r"|(?<![A-Za-z0-9+/_])(?=[A-Za-z+/_]{0,40}\d)(?=[\d+/_]{0,40}[A-Za-z])[A-Za-z0-9+/_]{32,}"
        r"|(?i:\b(?:api[_ -]?key|secret|token|password|passwd|pwd)\b[\"']?\s*[:=]\s*[\"']?[^\s\"'<>{}()\[\];,]{6,})"
    ),
    "IP address": re.compile(r"(?<![\d.])(?!127\.0\.0\.1|0\.0\.0\.0)\d{1,3}(?:\.\d{1,3}){3}(?![\d.])"),
    "page markup": re.compile(r"markdown prose|<div class=|Copy code|\bShareGPT\b", re.I),
    "repeated character": re.compile(r"([^\s=*#_.-])\1{9,}"),
}

# Kinds of text that are often about a real person, or are often copied works.
_KINDS = {
    "letter": re.compile(r"\b(?:Dear|Sincerely|(?:cover|recommendation|reference) letter)\b|\bletter (?:to|of|from)\b"),
    "private life": re.compile(
        r"\b(?:your|his|her) (?:wife|husband|ex|girlfriend|boyfriend|fianc\w+|mother|mom|father|dad|parents|son"
        r"|daughter|brother|sister|grand\w+|boss|landlord|tenant|co-?worker|colleague|teammate|therapist)\b",
        re.I,
    ),
    "record of a person": re.compile(
        r"\b(?:transcripts?|interview\w*|minutes of|meeting notes|attendees|self[- ]assessment|OKRs?"
        r"|(?:performance|employee|peer) (?:review|feedback|evaluation)s?|bio|biograph\w*|autobiograph\w*|memoirs?"
        r"|obituary|testimonials?|diary|journal entry|patient|defendant|plaintiff)\b",
        re.I,
    ),
    "creative work": re.compile(
        r"\b(?:lyrics?|chorus|songs?|poems?|novels?|chapters?|screenplay|fan ?fic\w*|once upon|short story)\b", re.I
    ),
    "postal address": re.compile(
        r"\b\d{1,5} (?:[A-Z][\w.]+ ){1,3}"
        r"(?:Street|St|Avenue|Ave|Road|Rd|Boulevard|Blvd|Lane|Ln|Drive|Dr|Court|Ct|Way|Square|Place|Suite)\b"
    ),
}
_PRIVATE_REASONS = {"first person", "personal data", "user name", *_KINDS}
_FIRST_PERSON = re.compile(r"\b(?:my|mine|we|us|our|ours|i'm|i’m|i am|i was|i've|i’ve|i have|i had|i live|i work)\b")


def reject_reason(text: str) -> str | None:
    """Why a text may not be used, or None."""
    words = re.findall(r"[a-z]+", text.lower())
    # The word list is English, so other languages cannot be checked.
    if _OTHER_SCRIPT.search(text) or sum(c > "\x7f" for c in text) > 0.02 * len(text):
        return "not English"
    if sum(w in _STOP_WORDS for w in words) < 0.12 * len(words) or not words:
        return "not English"
    if sum(w in _FOREIGN_WORDS for w in words) > 5 + 0.01 * len(words):
        return "not English"
    if not _BLOCKLIST.isdisjoint(words):
        return "blocked word"
    for reason, pattern in (_PATTERNS | _KINDS).items():
        if pattern.search(text):
            return reason
    return None


def conversations(sharegpt_json: str) -> list[list[dict]]:
    """All parts of each original conversation: the source splits long ones into "<id>_0", "<id>_12" and so on."""
    with open(sharegpt_json, encoding="utf-8", errors="replace") as f:
        raw = json.load(f)
    groups = defaultdict(list)
    for part in raw:
        turns = [(t["from"], clean(t["value"])) for t in part["conversations"]]
        groups[part["id"].split("_")[0]].append({"id": part["id"], "turns": [t for t in turns if t[1]]})
    return [groups[key] for key in sorted(groups, key=lambda key: hashlib.sha256(key.encode()).digest())]


def reject_group(parts: list[dict]) -> str | None:
    """Why no part of a conversation may be used, or None."""
    if len({part["id"] for part in parts}) < len(parts):
        return "ambiguous id"
    if parts[0]["id"].split("_")[0] in _REVIEWED_OUT:
        return "reviewed"
    turns = [turn for part in parts for turn in part["turns"]]
    if not turns:
        return "empty"
    if reason := reject_reason("\n\n".join(text for _, text in turns)):
        return reason
    human = "\n".join(text for role, text in turns if role not in _ASSISTANTS)
    return "first person" if _FIRST_PERSON.search(human.replace("US", "").lower()) else None


def without_persons(groups: list[list[dict]], processes: int) -> list[list[dict]]:
    """Drop the conversations in which the model finds the name of a person, real or not."""
    import spacy

    nlp = spacy.load("en_core_web_lg", disable=["tagger", "parser", "attribute_ruler", "lemmatizer"])
    nlp.max_length = 10**7
    texts = ((text, i) for i, parts in enumerate(groups) for part in parts for _, text in part["turns"])
    named = set()
    for n, (doc, i) in enumerate(nlp.pipe(texts, as_tuples=True, batch_size=200, n_process=processes)):
        if any(entity.label_ == "PERSON" for entity in doc.ents):
            named.add(i)
        if n % 20000 == 0:
            log(f"{n} messages read")
    return [parts for i, parts in enumerate(groups) if i not in named]


def without_copies(groups: Iterable[list[dict]]) -> Iterator[list[dict]]:
    """Drop the conversations that repeat a long message of an earlier one: the source has many copies."""
    seen: set[str] = set()
    for parts in groups:
        long_texts = {text for part in parts for _, text in part["turns"] if len(text) >= 200}
        if seen.isdisjoint(long_texts):
            yield parts
        seen |= long_texts


def pick_questions(groups: list[list[dict]], lengths: list[int], tokenizer: Tokenizer) -> list[str]:
    """Ids of REQUESTS conversations. Their questions follow the given lengths, because few long questions pass."""
    pool = [(q.input_tokens, order, group[0]["id"]) for order, group, q in usable_questions(groups, tokenizer)]
    pool.sort()
    lengths = sorted(lengths)
    picked = []
    for i in reversed(range(REQUESTS)):
        target = lengths[(2 * i + 1) * len(lengths) // (2 * REQUESTS)]
        at = bisect(pool, (target,))
        near = [k for k in (at - 1, at) if 0 <= k < len(pool)]
        picked.append(pool.pop(min(near, key=lambda k: abs(pool[k][0] - target))))
    return [id_ for _, _, id_ in sorted(picked, key=lambda p: p[1])]


def usable_questions(groups: Iterable[list[dict]], tokenizer: Tokenizer) -> Iterator[tuple[int, list[dict], Request]]:
    seen = set()
    for order, group in enumerate(groups):
        group = sorted(group, key=lambda part: not part["id"].endswith("_0"))
        request = question(group[0], tokenizer) if len(group[0]["turns"]) > 1 else None
        if request and request.text not in seen:
            seen.add(request.text)
            yield order, group, request


def short_messages(group: list[dict]) -> bool:
    return all(
        len(text) <= MAX_HUMAN_CHARS for part in group for role, text in part["turns"] if role not in _ASSISTANTS
    )


def select(groups: list[list[dict]], tokenizer: Tokenizer, processes: int) -> dict[str, list[str]]:
    counts, kept, lengths = Counter(), [], []
    for group in groups:
        reason = reject_group(group)
        counts[reason or "kept"] += 1
        if reason is None:
            kept.append(group)
        if reason is None or reason in _PRIVATE_REASONS:
            lengths += [request.input_tokens for _, _, request in usable_questions([group], tokenizer)]
    log(f"rules: {dict(counts.most_common())}")
    kept = without_persons(list(without_copies(kept)), processes)
    log(f"without copies and persons: {len(kept)}")

    questions = pick_questions(kept, lengths, tokenizer)
    used = set(questions)
    fill = [g for g in kept if short_messages(g) and used.isdisjoint(part["id"] for part in g)]
    ids = [[part["id"] for part in g] for g in fill]
    return {"questions": questions, "builtin": sum(ids[::2], []), "image": sum(ids[1::2], [])}


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source-dir", default=".cache")
    parser.add_argument("--processes", type=int, default=4)
    args = parser.parse_args()
    sources = fetch_sources(args.source_dir)
    tokenizer = load_tokenizer(sources["tokenizer.json"])
    selection = select(conversations(sources["sharegpt.json"]), tokenizer, args.processes)
    log(f"selected: { {name: len(ids) for name, ids in selection.items()} }")
    with open(HERE.parent / "llm_bench" / "selection.json", "w", encoding="utf-8") as f:
        json.dump(selection, f, indent=0)
        f.write("\n")


if __name__ == "__main__":
    main()

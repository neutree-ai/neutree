import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).parent.parent / "curate"))
from curate import reject_group, reject_reason, short_messages, without_copies  # noqa: E402

OK = "Can you explain to me how the sort function of this language works, and is it stable for a list of items?"


@pytest.mark.parametrize(
    ("text", "reason"),
    [
        ("", None),
        (" It takes 1024 tokens at 3.14 on 2023-05-01.", None),
        (" Write to jane.doe@example.com for it.", "email"),
        (" Call me at +1 (415) 555-0132 for it.", "phone or long number"),
        (" Call me at 138 0013 8000 for it.", "phone or long number"),
        (" It was sent by Mrs. Schweiger to me.", "personal data"),
        ("\nSan Francisco, California, United States\nSummary", "personal data"),
        (" The file is /Users/jdoe/app.py on the disk.", "user name"),
        (" jdoe@laptop runs it.", "user name"),
        (" Install @types/node for it.", None),
        (" The key is sk-abcdefghijklmnop1234.", "key or token"),
        (" password: hunter2hunter", "key or token"),
        (" It is 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b.", "key or token"),
        (" The host is 10.12.0.7 in the rack.", "IP address"),
        ("<|endoftext|>", "control marker"),
        ("</s>", "control marker"),
        (" a zero\u200bwidth space", "control character"),
        (" He wants to KILL the man.", "blocked word"),
        (" What the f\\*ck, this is sh*t.", "blocked word"),
        (" Compute a*b and f*x and f * t.", None),
        (" It is written as 你好.", "not English"),
        (" aaaaaaaaaaaaaaaaaaaa", "repeated character"),
    ],
)
def test_reject_reason(text, reason):
    assert reject_reason(OK + text) == reason


def test_other_language_is_rejected():
    spanish = " La extension es muy util para los que trabajan con una API, y se puede usar para las pruebas."
    assert reject_reason(OK * 5 + spanish) == "not English"
    assert reject_reason("Quelle est la meilleure recette pour faire du pain avec une farine complete") == "not English"


def group(*texts, name="c"):
    """An original conversation. Each part has one question and one answer."""
    pairs = zip(texts[::2], texts[1::2], strict=True)
    return [{"id": f"{name}_{i}", "turns": [("human", q), ("gpt", a)]} for i, (q, a) in enumerate(pairs)]


@pytest.mark.parametrize(
    ("question", "answer", "reason"),
    [
        (OK, OK, None),
        (OK + " It runs in the US.", OK, None),
        (OK, OK + " I am a language model, and we can sort.", None),  # only the user can be a private person
        (OK + " It is for my sister.", OK, "first person"),
        (OK + " I’m new here.", OK, "first person"),
        (OK + " Summarize the Transcript.", OK, "record of a person"),
        (OK, OK + " Talk to your sister first.", "private life"),
        (OK, OK + " Dear neighbor, it is me.", "letter"),
        (OK, OK + " This is the first chapter.", "creative work"),
        (OK, OK + " It is at 12 Old Mill Road in the city.", "postal address"),
    ],
)
def test_reject_group(question, answer, reason):
    assert reject_group(group(question, answer)) == reason
    # one bad part drops the whole conversation
    assert reject_group(group(OK, OK, question, answer)) == reason


def test_without_copies():
    a, b = group(OK, OK * 3, name="a"), group("And then? " + OK, OK * 3, name="b")
    assert list(without_copies([a, b])) == [a]


def test_short_messages():
    assert short_messages(group(OK, OK * 9))
    assert not short_messages(group(OK, OK, OK * 9, OK))

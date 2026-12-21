# llm-bench

The tool image of Neutree for LLM benchmarks. It builds datasets: files with the requests to send to a model.

| Command | Use |
|---|---|
| `llm-bench dataset extract` | Runs in a job. Builds a dataset from the access log of an endpoint. |
| `llm-bench dataset build-builtin` | Development only. Builds the datasets that ship with the control plane. |

A dataset never contains the text of a user. `extract` keeps the lengths, the shared prefixes and the timestamps of the
requests, and fills them with public text from ShareGPT.

## Content format

A zstd-compressed JSON Lines file, one request per line, in sending order:

```
{"text":"...","input_tokens":1024,"output_tokens":1024,"shared_prefix_tokens":512,"timestamp_ms":0}
```

- `input_tokens` is the length of `text` with the Qwen2.5 tokenizer. Other tokenizers give other lengths.
- `shared_prefix_tokens` counts the 512-token blocks at the start that an earlier request also has. It is null when
  nothing is known about the prefix. `timestamp_ms` starts at 0 and is null when the source has no timestamps.
- Limits: 20 MiB compressed, 128 MiB expanded. The file uses a 128 MiB zstd window.

The summary is defined in `summarize()` in [content.py](llm_bench/content.py), for both commands:

- Percentiles are nearest-rank. `mean` has one decimal.
- Histogram bin `i` is `[edges[i], edges[i+1])`. The edges are `round(2^(k/4))` from the bin of the smallest value to the
  bin of the largest.
- `shared_prefix_ratio` is the sum of `shared_prefix_tokens` divided by the sum of `input_tokens` of all requests.

## dataset extract

| Variable | Value |
|---|---|
| `CONTROL_PLANE_DATASET_SOURCE_URL` | Address of the source record endpoint |
| `DATASET_MAX_REQUESTS` | Keep the newest requests up to this number |
| `CONTROL_PLANE_ARTIFACT_URL`, `CONTROL_PLANE_ARTIFACT_TOKEN` | Set by the job platform. The token is also used to read the source. |

It uploads the artifact `content` (the content file) and then `dataset.json` (the summary).

| Exit code | Meaning |
|---|---|
| 0 | Success |
| 3 | No usable request in the time range |
| 4 | The content is too large |
| 5 | The control plane has no access log storage |
| other | Any other failure |

The last log line of a failed run is the reason, written for the user. The log never contains request text, keys or
request ids.

How shared prefixes are found: a request body is rendered to one string, and every 64 characters get a chained hash with
a random salt that is never stored. After all requests are read, the average number of characters per token gives the size
of a 512-token block in characters. Two requests share a block when the hashes at its end are equal. The result is
approximate, because these blocks do not follow token boundaries. A request whose body is missing, incomplete or not
readable shares nothing and is counted in `prefix_unknown_requests`.

Requests with a `User-Agent` that starts with `llm-bench/` are skipped. That prefix is reserved for the benchmarks of the
platform.

## Builtin datasets

```sh
llm-bench dataset build-builtin   # downloads about 700 MB into .cache/, writes out/builtin/
```

The output is `<name>.jsonl.zst` for each dataset and `catalog.json`. The same sources and package versions give the same
bytes on every machine; this is why the versions in `pyproject.toml` are pinned. The content of a released name must never
change. A change of the selection or a pinned version changes the content, so it needs new names.

- `fixed-*`: every request has exactly the given input length. No two requests have the same first 16 tokens.
- `sharegpt`: the first question of a conversation, unchanged except for surrounding whitespace, line endings and Unicode
  normalization (NFC). The output length is the length of the original answer. Questions with fewer than 5 words, and
  questions or answers with fewer than 8 tokens, are left out.
- `agent-toolcall`: the first 1,000 requests of the Mooncake toolagent trace.

## Text selection

[selection.json](llm_bench/selection.json) lists the ids of the ShareGPT conversations that may be used: 1,000 for the
`sharegpt` dataset and about 8,000 to fill requests. The builds only read this list. [curate.py](curate/curate.py) makes
it, once and by hand. The source has far more text than needed, so every rule prefers to drop too much. All parts of an
original conversation are dropped when any part:

- contains the name of a person, real or not, found by a named-entity model (spaCy `en_core_web_lg`)
- is written by a user in the first person (`my`, `we`, `I am`), or is of a kind that is often about a real person or
  often a copied work: letters, interviews, transcripts, reviews of employees, biographies, relatives and colleagues of
  the user, songs, poems, novels
- contains contact data, a postal address, a user name, a home directory, a key, a long number or an IP address
- contains a word from [blocklist.txt](curate/blocklist.txt) (sexual content, violence, hate, profanity, politics), text
  that is not mostly English, a chat template marker, or a long message that another conversation also has

Text that fills requests comes only from conversations in which every user message has at most 300 characters: private
documents get into the source by pasting, and a short message has no room for one. A `sharegpt` question can be longer.
The start of every question, and the middle and end of the long ones, were reviewed one by one.

What can remain: names that the model does not find, such as public figures and brands with the name of a person; wrong
statements, because the text contains answers of a language model; and copied passages in the long questions.

To make a new selection, for example after a change of a rule:

```sh
uv pip install -r curate/requirements.txt && .venv/bin/python curate/curate.py   # about 30 minutes
```

## Image

```sh
docker build --platform linux/amd64 -t llm-bench:dev .
```

The build downloads ShareGPT and the tokenizer, checks their sha256, and puts about 9 MB of selected text into the
image. The builtin datasets use other conversations. A large dataset repeats text, but two requests never start with the
same text unless they share a prefix in the source. At run time the image needs only the control plane.

The base image is the one that the cluster nodes run, because a Ray job needs the Ray and Python versions of the cluster.
Set `--build-arg BASE_IMAGE=` for another version, and `--build-arg HF_ENDPOINT=` for a Hugging Face mirror. See
[NOTICE](NOTICE) for sources and licenses.

## Development

```sh
uv venv -p 3.12 && uv pip install -e '.[dev]'
.venv/bin/pytest && .venv/bin/ruff check . && .venv/bin/ruff format --check .
```

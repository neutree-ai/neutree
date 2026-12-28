# llm-bench job image (linux/amd64). It runs on Kubernetes and on SSH (Ray) clusters. A Ray job needs the Ray and
# Python versions of the cluster, so the base is the image that the cluster nodes run (Ray 2.53.0, Python 3.12).
ARG BASE_IMAGE=neutree/neutree-serve:v1.3.0

FROM --platform=$BUILDPLATFORM python:3.12-slim AS data
ARG HF_ENDPOINT=https://huggingface.co
# The same files and checksums as in llm_bench/builtin.py.
ARG SHAREGPT=datasets/anon8231489123/ShareGPT_Vicuna_unfiltered/resolve/192ab2185289094fc556ec8ce5ce1e8e587154ca/ShareGPT_V3_unfiltered_cleaned_split.json
ARG SHAREGPT_SHA256=35f0e213ce091ed9b9af2a1f0755e9d39f9ccec34ab281cd4ca60d70f6479ba4
ARG TOKENIZER=Qwen/Qwen2.5-0.5B-Instruct/resolve/7ae557604adf67be50417f59c2c2f167def9a775/tokenizer.json
ARG TOKENIZER_SHA256=c0382117ea329cdf097041132f6d735924b697924d6f6fc3945713e96ce87539
RUN mkdir -p /src /data && python - <<EOF
import hashlib, sys, urllib.request
for path, target, sha256 in (("$SHAREGPT", "/src/sharegpt.json", "$SHAREGPT_SHA256"),
                             ("$TOKENIZER", "/data/tokenizer.json", "$TOKENIZER_SHA256")):
    urllib.request.urlretrieve(f"$HF_ENDPOINT/{path}", target)
    if hashlib.file_digest(open(target, "rb"), "sha256").hexdigest() != sha256:
        sys.exit(f"{path}: wrong sha256")
EOF
WORKDIR /app
COPY pyproject.toml ./
COPY llm_bench ./llm_bench
RUN pip install --no-cache-dir --disable-pip-version-check . \
 && python -m llm_bench.corpus /src/sharegpt.json /data/corpus.jsonl.zst

FROM ${BASE_IMAGE}
# Two venvs, so the Python packages of Ray stay unchanged. AIPerf needs other package versions than llm-bench.
COPY aiperf-requirements.txt /opt/llm-bench/src/
RUN python3 -m venv /opt/llm-bench/aiperf \
 && /opt/llm-bench/aiperf/bin/pip install --no-cache-dir --disable-pip-version-check \
      --only-binary :all: -r /opt/llm-bench/src/aiperf-requirements.txt \
 && HF_HUB_OFFLINE=1 /opt/llm-bench/aiperf/bin/aiperf --help > /dev/null
COPY pyproject.toml /opt/llm-bench/src/
COPY llm_bench /opt/llm-bench/src/llm_bench
RUN python3 -m venv /opt/llm-bench/venv \
 && /opt/llm-bench/venv/bin/pip install --no-cache-dir --disable-pip-version-check /opt/llm-bench/src \
 && ln -s /opt/llm-bench/venv/bin/llm-bench /usr/local/bin/llm-bench \
 && llm-bench --version
COPY NOTICE /opt/llm-bench/
COPY licenses /opt/llm-bench/licenses
COPY --from=data /data /opt/llm-bench/data

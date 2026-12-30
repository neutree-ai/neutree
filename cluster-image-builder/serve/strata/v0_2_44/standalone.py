"""Strata v0.2.44 without Ray: the container command on Kubernetes."""

import argparse
import json

from serve._process.standalone import run
from serve.strata.v0_2_44 import engine as strata


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--model-path", required=True)
    parser.add_argument("--model-file", default="")
    parser.add_argument("--serve-name", default="")
    parser.add_argument("--engine-args", type=json.loads, default={})
    parser.add_argument("--port", type=int, default=8000)
    args = parser.parse_args()

    engine, headers = strata.start(args.engine_args, args.model_path, args.model_file)
    run(engine, args.port, headers, lambda body: strata.rename_models(body, args.serve_name))


if __name__ == "__main__":
    main()

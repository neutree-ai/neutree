"""Command line."""

from __future__ import annotations

import argparse
import sys
import traceback

from llm_bench import __version__
from llm_bench.common import EXIT_FAILED, BenchError, log


def _build_builtin(args: argparse.Namespace) -> None:
    from llm_bench.builtin import build

    build(args.source_dir, args.out)


def _extract(args: argparse.Namespace) -> None:
    from llm_bench.extract import extract_from_env

    extract_from_env()


def _run(args: argparse.Namespace) -> None:
    from llm_bench.run import run_from_env

    run_from_env()


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog="llm-bench")
    p.add_argument("--version", action="version", version=__version__)
    commands = p.add_subparsers(required=True, metavar="COMMAND")

    run = commands.add_parser("run", help="benchmark an endpoint (runs in a job)")
    run.set_defaults(run=_run)
    dataset = commands.add_parser("dataset", help="build request datasets")
    dataset_commands = dataset.add_subparsers(required=True, metavar="COMMAND")
    extract = dataset_commands.add_parser("extract", help="build a dataset from the access log (runs in a job)")
    extract.set_defaults(run=_extract)
    builtin = dataset_commands.add_parser("build-builtin", help="build the builtin datasets (development only)")
    builtin.add_argument("--source-dir", default=".cache", help="downloaded source files (default: %(default)s)")
    builtin.add_argument("--out", default="out/builtin", help="output directory (default: %(default)s)")
    builtin.set_defaults(run=_build_builtin)
    return p


def main() -> None:
    args = parser().parse_args()
    try:
        args.run(args)
    except BenchError as e:
        log(str(e))
        sys.exit(e.exit_code)
    except Exception as e:
        # The message of an unexpected error can contain request text, so only its type and place are logged.
        frame = traceback.extract_tb(e.__traceback__)[-1]
        log(f"Internal error: {type(e).__name__} at {frame.filename.rsplit('/', 1)[-1]}:{frame.lineno}")
        sys.exit(EXIT_FAILED)

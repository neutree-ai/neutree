"""Run AIPerf with the API key from the environment. AIPerf reads the key only from its arguments, and the real command
line is visible to every process on the node, so the arguments hold a placeholder that is replaced in this process.

This file runs with the Python of the AIPerf venv, which has no llm_bench package.
"""

import os
import sys

KEY_VARIABLE = "LLM_BENCH_API_KEY"
KEY_PLACEHOLDER = "@LLM_BENCH_API_KEY"

if __name__ == "__main__":
    key = os.environ.pop(KEY_VARIABLE)
    sys.argv = ["aiperf"] + [key if a == KEY_PLACEHOLDER else a for a in sys.argv[1:]]
    from aiperf.cli import app

    sys.exit(app())

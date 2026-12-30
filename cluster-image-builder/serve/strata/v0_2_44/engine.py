"""Start Strata v0.2.44 through the entry point of its image.

The entry point reads its settings from the environment and stops the engine cleanly on SIGTERM.
"""

import pathlib
import secrets
from typing import Any, Dict, Mapping

from serve._process.server import EngineProcess

ENTRYPOINT = "/opt/strata/entrypoint.sh"
MODEL_SUFFIXES = (".gguf", ".strata", ".safetensors")
# The engine drains and frees its memory after SIGTERM.
STOP_TIMEOUT_S = 90
ENV_BY_ARG = {
    "family": "FAMILY",
    "model": "MODEL",
    "context": "CONTEXT",
    "parallel": "PARALLEL",
    "vision": "VISION",
    "kv": "KV",
    "drafting": "DRAFTING",
    "draft_vocab": "DRAFT_VOCAB",
    "loop": "LOOP",
    "tune": "TUNE",
    "gpu_roles": "GPU_ROLES",
}


def resolve_model_dir(model_path: str, model_file: str = "") -> str:
    """Find the one folder that holds the model files; Strata does not search below MODEL_PATH."""
    root = pathlib.Path(model_path)
    if root.is_file():
        return str(root)
    pattern = model_file if model_file and model_file != "*" else "*"
    folders = sorted({
        path.parent for path in root.rglob(pattern)
        if path.is_file() and path.suffix in MODEL_SUFFIXES and not path.name.startswith("mmproj")
    })
    if root in folders:
        return str(root)
    if len(folders) != 1:
        found = ", ".join(str(f.relative_to(root)) for f in folders) or "none"
        raise ValueError(f"{model_path} must hold the files of one model; folders with model files: {found}")
    return str(folders[0])


def build_env(engine_args: Mapping[str, Any], model_dir: str) -> Dict[str, str]:
    env = {"MODEL_PATH": model_dir}
    settings = []
    for key, value in engine_args.items():
        key = key.replace("-", "_")
        if value is None or value == "":
            continue
        if key == "settings":
            settings = [f"{name}={setting}" for name, setting in value.items()]
        elif key in ENV_BY_ARG:
            env[ENV_BY_ARG[key]] = str(value)
        else:
            raise ValueError(f"unknown Strata engine argument: {key}")
    for item in settings:
        # The entry point splits STRATA_SET at white space.
        if any(char.isspace() for char in item):
            raise ValueError(f"a Strata setting must not contain white space: {item!r}")
    if settings:
        env["STRATA_SET"] = " ".join(settings)
    return env


def start(engine_args: Mapping[str, Any], model_path: str, model_file: str = "") -> "tuple[EngineProcess, Dict[str, str]]":
    """Start the engine. Returns the process and the headers its API requires."""
    # Strata listens on all addresses and refuses to do so without a key.
    key = secrets.token_hex(24)
    env = build_env(engine_args, resolve_model_dir(model_path, model_file))

    def command(port: int) -> list:
        return ["env", f"PORT={port}", ENTRYPOINT, "run"]

    engine = EngineProcess(command, env={**env, "API_KEY": key}, stop_timeout_s=STOP_TIMEOUT_S)
    return engine, {"Authorization": f"Bearer {key}"}


def rename_models(body: Any, serve_name: str) -> Any:
    """List the model under the name Neutree serves; Strata answers to any name."""
    if serve_name and isinstance(body, dict):
        for model in body.get("data") or []:
            model["id"] = serve_name
    return body

"""vLLM v0.36.0 on Ray Serve: each replica runs the ``vllm serve`` of the upstream image."""

import json
import os
import tempfile
from typing import Any, Dict, List

import yaml
from ray import serve
from ray.serve import Application

from downloader import build_request_from_model_args, download_with_markers, get_downloader
from serve._process.app import build_application
from serve._process.backend import ProcessBackend
from serve._process.server import EngineProcess
from serve._utils.vllm_task_translate import task_kwargs

# Neutree and Ray Serve own these; a value from the user would break the routing.
RESERVED_ARGS = ("model", "host", "port", "uds", "config", "api_key", "root_path")


def _native(value: Any) -> Any:
    """Turn "true"/"false" into booleans, as the Kubernetes template reads them."""
    if isinstance(value, str) and value.lower() in ("true", "false"):
        return value.lower() == "true"
    return value


def build_config(model_task: str, serve_name: str, engine_args: Dict[str, Any]) -> Dict[str, Any]:
    """Build the content of the ``vllm serve --config`` file."""
    args: Dict[str, Any] = {"served_model_name": serve_name, **task_kwargs(model_task)}
    for key, value in engine_args.items():
        key = key.replace("-", "_")
        if value is None or key in RESERVED_ARGS:
            continue
        args[key] = _native(value)
    if args.get("tool_call_parser"):
        args["enable_auto_tool_choice"] = True
    # vLLM splits a list into arguments; an item that is an object must stay JSON.
    return {
        key.replace("_", "-"): [json.dumps(v) if isinstance(v, (dict, list)) else v for v in value]
        if isinstance(value, list) else value
        for key, value in args.items()
    }


def write_config(config: Dict[str, Any]) -> str:
    fd, path = tempfile.mkstemp(prefix="vllm-", suffix=".yaml")
    with os.fdopen(fd, "w") as f:
        yaml.safe_dump(config, f)
    return path


@serve.deployment(ray_actor_options={"num_cpus": 1, "num_gpus": 1})
class Backend(ProcessBackend):
    def __init__(
        self,
        model_registry_type: str,
        model_name: str,
        model_version: str,
        model_file: str = "",
        model_task: str = "",
        model_registry_path: str = "",
        model_path: str = "",
        model_serve_name: str = "",
        **engine_args,
    ):
        registry, request = build_request_from_model_args({
            "registry_type": model_registry_type,
            "name": model_name,
            "version": model_version,
            "file": model_file,
            "task": model_task,
            "registry_path": model_registry_path,
            "path": model_path,
        })
        print(f"[Backend] Downloading model using backend={registry} from source={request.source} to dest={request.dest}")
        download_with_markers(
            get_downloader(registry), request.source, request.dest, credentials=request.credentials,
            recursive=request.recursive, overwrite=request.overwrite,
            retries=request.retries, timeout=request.timeout, metadata=request.metadata,
        )
        print("[Backend] Model download completed.")

        config = write_config(build_config(model_task, model_serve_name, engine_args))

        def command(port: int) -> List[str]:
            return ["vllm", "serve", model_path, "--config", config, "--host", "127.0.0.1", "--port", str(port)]

        self.attach(EngineProcess(command), metrics_prefixes=("vllm",))
        self.engine.wait_ready()


def app_builder(args: Dict[str, Any]) -> Application:
    return build_application(args, Backend)

"""Strata v0.2.44 on Ray Serve."""

from typing import Any, Dict

from ray import serve
from ray.serve import Application

from downloader import build_request_from_model_args, download_with_markers, get_downloader
from serve._process.app import build_application
from serve._process.backend import ProcessBackend
from serve.strata.v0_2_44 import engine as strata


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

        self._serve_name = model_serve_name
        engine, headers = strata.start(engine_args, model_path, model_file)
        self.attach(engine, headers=headers, metrics_prefixes=("vllm",))
        self.engine.wait_ready()

    async def show_available_models(self):
        return await self._call("GET", "/v1/models", rewrite=lambda body: strata.rename_models(body, self._serve_name))


def app_builder(args: Dict[str, Any]) -> Application:
    return build_application(args, Backend)

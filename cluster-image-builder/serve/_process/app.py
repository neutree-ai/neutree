"""Controller and application builder shared by the engines that run as a process."""

import enum
from typing import Any, Dict, Optional

from fastapi import FastAPI, Request
from fastapi.middleware.cors import CORSMiddleware
from ray import serve
from ray.serve import Application
from ray.serve.config import RequestRouterConfig
from ray.serve.handle import DeploymentHandle, DeploymentResponseGenerator
from starlette_context.middleware import RawContextMiddleware
from starlette_context.plugins import RequestIdPlugin

from serve._utils.runtime_env import build_backend_runtime_env
from serve._utils.serve_response import (
    RequestInputError,
    backend_response,
    input_error_handler,
    is_streaming,
    open_stream,
    read_json_object,
)


class SchedulerType(str, enum.Enum):
    POW2 = "pow2"
    STATIC_HASH = "static_hash"
    CONSISTENT_HASH = "consistent_hash"


# Mapping from scheduler type to request router class path
SCHEDULER_CLASS_PATHS = {
    SchedulerType.STATIC_HASH: "serve._replica_scheduler.static_hash_scheduler:StaticHashReplicaScheduler",
    SchedulerType.CONSISTENT_HASH: "serve._replica_scheduler.chwbl_scheduler:ConsistentHashReplicaScheduler",
}


app = FastAPI()
app.add_exception_handler(RequestInputError, input_error_handler)
app.add_middleware(RawContextMiddleware, plugins=(RequestIdPlugin(validate=False),))
app.add_middleware(
    CORSMiddleware,
    allow_origins=["*"],
    allow_credentials=True,
    allow_methods=["*"],
    allow_headers=["*"],
)


@serve.deployment(ray_actor_options={"num_cpus": 0.1})
@serve.ingress(app)
class Controller:
    def __init__(self, backend: DeploymentHandle):
        """
        Controller deployment that handles HTTP routing and calls the backend.

        Args:
            backend: Handle to the Backend deployment
        """
        self.backend = backend
        print("[Controller] Initialized with backend handle")

    @app.post("/v1/chat/completions")
    async def chat(self, request: Request):
        req_obj = await read_json_object(request)
        if is_streaming(req_obj):
            # A factory keeps RPC construction inside open_stream's first-frame guard.
            def start() -> DeploymentResponseGenerator:
                """Build the Backend stream when open_stream starts it."""
                return self.backend.options(stream=True).generate.remote(req_obj)

            return await open_stream(
                start,
                where="chat stream",
            )
        # Non-streaming responses are rendered from the Backend's wire envelope.
        return await backend_response(lambda: self.backend.options(stream=False).generate.remote(req_obj), "chat")

    @app.post("/v1/embeddings")
    async def embeddings(self, request: Request):
        """Embeddings endpoint for text-embedding models"""
        req_obj = await read_json_object(request)
        return await backend_response(lambda: self.backend.options(stream=False).generate_embeddings.remote(req_obj), "embeddings")

    @app.post("/v1/rerank")
    async def rerank(self, request: Request):
        """Rerank endpoint for cross-encoder/reranker models"""
        req_obj = await read_json_object(request)
        return await backend_response(lambda: self.backend.options(stream=False).rerank.remote(req_obj), "rerank")

    @app.get("/v1/models")
    async def models(self, request: Request):
        return await backend_response(lambda: self.backend.show_available_models.remote(), "models")

    @app.get("/health")
    async def health(self):
        return {"status": "ok"}


def _build_request_router_config(scheduler_config: Dict[str, Any]) -> Optional[RequestRouterConfig]:
    """Build RequestRouterConfig based on scheduler configuration.

    Args:
        scheduler_config: Dictionary containing scheduler configuration with keys:
            - type: SchedulerType (pow2, static_hash, consistent_hash)
            - virtual_nodes: Number of virtual nodes for consistent hash (default: 100)
            - load_factor: Load factor for bounded load (default: 1.25)
            - max_user_messages_for_cache: Number of user messages for cache key (default: 2)

    Returns:
        RequestRouterConfig if custom scheduler is specified, None for default POW2.
    """
    scheduler_type = scheduler_config.get('type', SchedulerType.POW2)

    # Use default POW2 scheduler
    if scheduler_type == SchedulerType.POW2:
        print(f"[app_builder] Using default POW2 scheduler")
        return None

    # Get the custom router class path
    router_class_path = SCHEDULER_CLASS_PATHS.get(scheduler_type)
    if not router_class_path:
        print(f"[app_builder] Unknown scheduler type: {scheduler_type}, using default POW2")
        return None

    # Build kwargs for the custom router
    router_kwargs = {}
    if scheduler_type == SchedulerType.CONSISTENT_HASH:
        router_kwargs = {
            "virtual_nodes_per_replica": scheduler_config.get('virtual_nodes', 100),
            "load_factor": scheduler_config.get('load_factor', 1.25),
            "max_user_messages_for_cache": scheduler_config.get('max_user_messages_for_cache', 2),
        }

    print(f"[app_builder] Using custom scheduler: {scheduler_type}, class: {router_class_path}, kwargs: {router_kwargs}")

    return RequestRouterConfig(
        request_router_class=router_class_path,
        request_router_kwargs=router_kwargs,
    )


def build_application(args: Dict[str, Any], backend_deployment: Any) -> Application:
    """
    Bind the Controller to the given Backend deployment, configured from Neutree's app args.
    """
    # Extract configuration sections
    model = args.get('model', {})
    deployment_options = args.get('deployment_options', {})
    engine_args = args.get('engine_args', {})

    # Extract backend deployment options
    backend_options = deployment_options.get('backend', {})
    controller_options = deployment_options.get('controller', {})

    # Extract scheduler configuration and build RequestRouterConfig
    scheduler_config = deployment_options.get('scheduler', {})
    request_router_config = _build_request_router_config(scheduler_config)

    # Build backend deployment options
    backend_deploy_options = {
        "max_ongoing_requests": backend_options.get('max_ongoing_requests', 100),
        "num_replicas": backend_options.get('num_replicas', 1),
        "ray_actor_options": {
            "num_cpus": backend_options.get('num_cpus', 1),
            "num_gpus": backend_options.get('num_gpus', 1),
            "memory": backend_options.get('memory', None),
            "resources": backend_options.get('resources', {})
        }
    }

    # Add request_router_config if custom scheduler is specified
    if request_router_config is not None:
        backend_deploy_options["request_router_config"] = request_router_config

    # Override Backend's runtime_env.container with the full config (GPU options,
    # volume mounts, NFS) so only Backend replicas require GPU nodes.
    # Ray replaces "container" per-key, so this must be self-contained.
    backend_container = args.get('backend_container')
    if backend_container:
        backend_deploy_options["ray_actor_options"]["runtime_env"] = \
            build_backend_runtime_env(backend_container)

    # Configure backend deployment
    backend = backend_deployment.options(**backend_deploy_options).bind(
        model_registry_type=model.get('registry_type'),
        model_name=model.get('name'),
        model_version=model.get('version'),
        model_file=model.get('file', ''),
        model_task=model.get('task'),
        model_registry_path=model.get('registry_path', ''),
        model_path=model.get('path', ''),
        model_serve_name=model.get('serve_name', ''),
        # Pass all other engine args directly through
        **engine_args
    )

    # Configure controller deployment
    controller_deployment = Controller.options(
        max_ongoing_requests=backend_options.get('max_ongoing_requests', 100) * backend_options.get('num_replicas', 1),
        num_replicas=controller_options.get('num_replicas', 1),
        ray_actor_options={
            "num_cpus": controller_options.get('num_cpus', 0.1),
            "num_gpus": controller_options.get('num_gpus', 0)
        }
    ).bind(
        backend=backend,
    )

    return controller_deployment

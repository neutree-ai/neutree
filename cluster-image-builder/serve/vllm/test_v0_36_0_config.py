import sys
import types

import pytest


@pytest.fixture
def build_config(monkeypatch):
    """Import the wrapper without Ray, which the test environment does not have."""
    ray = types.ModuleType("ray")
    ray.serve = types.ModuleType("ray.serve")
    ray.serve.deployment = lambda **_: lambda cls: cls
    ray.serve.Application = object
    stubs = {
        "ray": ray,
        "ray.serve": ray.serve,
        "downloader": types.SimpleNamespace(
            build_request_from_model_args=None, download_with_markers=None, get_downloader=None
        ),
        "serve._process.app": types.SimpleNamespace(build_application=None),
        "serve._process.backend": types.SimpleNamespace(ProcessBackend=object),
    }
    for name, module in stubs.items():
        monkeypatch.setitem(sys.modules, name, module)
    monkeypatch.delitem(sys.modules, "serve.vllm.v0_36_0.app", raising=False)
    from serve.vllm.v0_36_0.app import build_config

    yield build_config
    sys.modules.pop("serve.vllm.v0_36_0.app", None)


def test_user_arguments_reach_the_config(build_config):
    config = build_config("text-generation", "m", {
        "gpu_memory_utilization": 0.3, "enable-prefix-caching": "false", "seed": None,
        "hf_overrides": {"a": 1}, "lora_modules": [{"name": "x"}, "y=z"],
    })
    assert config["served-model-name"] == "m"
    assert config["gpu-memory-utilization"] == 0.3
    assert config["enable-prefix-caching"] is False
    assert "seed" not in config
    assert config["hf-overrides"] == {"a": 1}
    assert config["lora-modules"] == ['{"name": "x"}', "y=z"]


def test_routing_arguments_cannot_be_overridden(build_config):
    config = build_config("text-generation", "m", {"host": "0.0.0.0", "port": 1, "api-key": "k", "root_path": "/x"})
    assert not {"host", "port", "api-key", "root-path"} & set(config)


def test_tool_call_parser_turns_on_auto_tool_choice(build_config):
    assert build_config("text-generation", "m", {"tool_call_parser": "hermes"})["enable-auto-tool-choice"] is True
    assert "enable-auto-tool-choice" not in build_config("text-generation", "m", {})

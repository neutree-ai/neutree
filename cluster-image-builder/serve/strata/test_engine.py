import pytest

from serve.strata.v0_2_44.engine import build_env, rename_models, resolve_model_dir


def touch(path):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(b"")


def test_model_dir_prefers_the_root(tmp_path):
    touch(tmp_path / "a.strata")
    touch(tmp_path / "extra" / "b.gguf")
    assert resolve_model_dir(str(tmp_path)) == str(tmp_path)


def test_model_dir_finds_the_folder_of_the_selected_file(tmp_path):
    touch(tmp_path / "IQ3_S" / "m-00001-of-00002.gguf")
    touch(tmp_path / "Q2_0" / "m.gguf")
    touch(tmp_path / "mm" / "mmproj-x.gguf")
    assert resolve_model_dir(str(tmp_path), "IQ3_S/*.gguf") == str(tmp_path / "IQ3_S")
    with pytest.raises(ValueError, match="IQ3_S, Q2_0"):
        resolve_model_dir(str(tmp_path))


def test_model_dir_without_model_files(tmp_path):
    with pytest.raises(ValueError, match="none"):
        resolve_model_dir(str(tmp_path))


def test_build_env():
    env = build_env({"family": "qwen", "context": 32768, "kv": None, "settings": {"prefill": 65536, "STRATA_X": 1}}, "/m")
    assert env == {"MODEL_PATH": "/m", "FAMILY": "qwen", "CONTEXT": "32768", "STRATA_SET": "prefill=65536 STRATA_X=1"}


@pytest.mark.parametrize("args", [{"port": 1}, {"settings": {"a": "b c"}}])
def test_build_env_rejects(args):
    with pytest.raises(ValueError):
        build_env(args, "/m")


def test_rename_models():
    assert rename_models({"data": [{"id": "x"}]}, "org/m") == {"data": [{"id": "org/m"}]}

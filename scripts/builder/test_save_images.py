import io
import json
import tarfile

import pytest

from save_images import verify_archive


def write_archive(path, images):
    with tarfile.open(path, "w") as archive:
        def add_json(name, value):
            data = json.dumps(value).encode()
            member = tarfile.TarInfo(name)
            member.size = len(data)
            archive.addfile(member, io.BytesIO(data))

        manifest = []
        for index, (tags, arch) in enumerate(images):
            config = f"blobs/sha256/{index}"
            add_json(config, {"os": "linux", "architecture": arch})
            manifest.append({"Config": config, "RepoTags": tags})
        add_json("manifest.json", manifest)


def test_export_matches_docker_hub_and_private_registry_tags(tmp_path):
    path = tmp_path / "images.tar"
    write_archive(path, [(["neutree/router:v1"], "arm64"), (["registry:5000/team/tool:v2"], "arm64")])
    verify_archive(path, "linux/arm64", ["docker.io/neutree/router:v1", "registry:5000/team/tool:v2"])


@pytest.mark.parametrize("images, error", [
    ([(["neutree/engine:v1"], "amd64")], "exported linux/amd64"),
    ([(["neutree/engine:v1"], "arm64"), (None, "amd64")], "exported linux/amd64"),
    ([(["neutree/engine:v2"], "arm64")], "Missing images for linux/arm64: neutree/engine:v1"),
])
def test_rejects_wrong_platform_or_missing_tag(tmp_path, images, error):
    path = tmp_path / "images.tar"
    write_archive(path, images)
    with pytest.raises(SystemExit, match=error):
        verify_archive(path, "linux/arm64", ["neutree/engine:v1"])

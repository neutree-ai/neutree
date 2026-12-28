"""Export one platform and verify the images that offline import will read."""

import json
import subprocess
import sys
import tarfile


def normalized_tag(image):
    """Match Docker Hub names with the familiar tags written by docker save."""
    if image.startswith("docker.io/"):
        image = image[len("docker.io/"):]
    if image.startswith("library/"):
        image = image[len("library/"):]
    if ":" not in image.rsplit("/", 1)[-1]:
        image += ":latest"
    return image


def verify_archive(path, platform, images):
    """Check each exported config, including untagged variants of a local tag."""
    missing = {normalized_tag(image) for image in images}
    with tarfile.open(path, "r:") as archive:
        for entry in json.load(archive.extractfile("manifest.json")):
            config = json.load(archive.extractfile(entry["Config"]))
            actual = config["os"] + "/" + config["architecture"]
            tags = entry.get("RepoTags") or []
            if actual != platform:
                raise SystemExit(f"{tags or entry['Config']}: exported {actual}, expected {platform}")
            missing.difference_update(normalized_tag(tag) for tag in tags)
    if missing:
        raise SystemExit(f"Missing images for {platform}: {', '.join(sorted(missing))}")


def save_images(path, platform, images):
    """Limit multi-platform stores to the requested variant when Docker supports it."""
    version = subprocess.check_output(
        ["docker", "version", "--format", "{{.Client.APIVersion}}"], universal_newlines=True
    ).strip()
    command = ["docker", "save", "-o", path]
    # API 1.48 added platform filtering. Older builders can only export by tag.
    if tuple(map(int, version.split("."))) >= (1, 48):
        command.extend(["--platform", platform])
    subprocess.run(command + images, check=True)
    verify_archive(path, platform, images)


if __name__ == "__main__":
    save_images(sys.argv[1], sys.argv[2], sys.argv[3:])

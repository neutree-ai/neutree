#!/bin/bash
set -euo pipefail

source /etc/os-release
if [[ $ID != ubuntu ]]; then
    apt-get install -y --no-install-recommends docker.io podman
    exit 0
fi

docker_cli_version="5:29.10.2-1~ubuntu.${VERSION_ID}~${VERSION_CODENAME}"
architecture=$(dpkg --print-architecture)

install -d -m 0755 /etc/apt/keyrings
key=$(mktemp /etc/apt/keyrings/neutree-docker-XXXXXX.asc)
repo=$(mktemp /etc/apt/sources.list.d/neutree-docker-XXXXXX.list)
trap 'rm -f "$key" "$repo"' EXIT
curl -fsSL --retry 3 https://download.docker.com/linux/ubuntu/gpg -o "$key"
echo "1500c1f56fa9e26b9b8f42452a553675796ade0807cdce11975eb98170b3a570  $key" | sha256sum -c -
printf 'deb [arch=%s signed-by=%s] https://download.docker.com/linux/ubuntu %s stable\n' \
    "$architecture" "$key" "$VERSION_CODENAME" > "$repo"
chmod 0644 "$key" "$repo"

apt-get update --error-on=any
apt-get install -y --no-install-recommends "docker-ce-cli=$docker_cli_version" crun podman

docker --version
podman --version
crun --version
for binary in dockerd containerd runc; do
    if command -v "$binary" >/dev/null; then
        echo "Unexpected $binary in the serve image" >&2
        exit 1
    fi
done

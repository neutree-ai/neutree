#!/bin/bash
set -euo pipefail

. /etc/os-release
case "$ID:${VERSION_ID:-}" in
    ubuntu:22.04)
        requirements=(libc6=2.35-0ubuntu3.19 perl-base=5.34.0-3ubuntu1.8 libexpat1=2.4.7-1ubuntu0.13
            libdbus-1-3=1.12.20-2ubuntu4.3 libglib2.0-0=2.72.4-0ubuntu2.10)
        ;;
    ubuntu:24.04)
        requirements=(libc6=2.39-0ubuntu8.13 perl-base=5.38.2-3.2ubuntu0.4 libexpat1=2.6.1-2ubuntu0.9
            libdbus-1-3=1.14.10-4ubuntu4.2 libglib2.0-0t64=2.80.0-6ubuntu3.9)
        ;;
    *)
        echo "No Ubuntu package policy for ${PRETTY_NAME:-$ID}" >&2
        exit 0
        ;;
esac

export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --only-upgrade --no-install-recommends libc-bin "${requirements[@]%%=*}"
inventory=$(dpkg-query -W -f='${Package} ${db:Status-Status} ${Version}\n')
for requirement in "${requirements[@]}"; do
    package=${requirement%%=*}
    minimum=${requirement#*=}
    while read -r name state version; do
        if [[ $name == "$package" && $state == installed ]] && ! dpkg --compare-versions "$version" ge "$minimum"; then
            echo "$package $version is below the required $minimum" >&2
            exit 1
        fi
    done <<< "$inventory"
done
rm -rf /var/lib/apt/lists/*

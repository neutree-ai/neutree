#!/usr/bin/env bash
set -euo pipefail

repository=$1
tag=$2
shift 2
target="$repository:$tag"
sources=()
for arch in "$@"; do
    sources+=("$repository-$arch:$tag")
done

# A rebuild must retain the published sibling digest, not a staging tag
# that may already have been overwritten by an unsuccessful release.
if [[ $# == 1 ]]; then
    if manifest=$(docker buildx imagetools inspect --format '{{json .Manifest}}' "$target" 2>&1); then
        if jq -e 'has("manifests")' <<<"$manifest" >/dev/null; then
            retained=$(jq -r --arg arch "$1" '.manifests[] | select(.platform.os == "linux" and .platform.architecture != $arch) | .digest' <<<"$manifest")
        else
            # Older tags may point directly to a single image rather than an index.
            digest=$(jq -er '.digest' <<<"$manifest")
            current=$(docker buildx imagetools inspect --format '{{json .Image}}' "$repository@$digest" | jq -er '.architecture')
            retained=""
            if [[ "$current" != "$1" ]]; then
                retained=$digest
            fi
        fi
        for digest in $retained; do
            sources+=("$repository@$digest")
        done
    elif [[ "$manifest" != *"$target: not found" ]]; then
        printf '%s\n' "$manifest" >&2
        exit 1
    fi
fi

docker buildx imagetools create -t "$target" "${sources[@]}"

#!/usr/bin/env bash
# Estimate the Helm release Secret size offline from the packaged Neutree chart.
set -euo pipefail

if [[ $# -ne 1 ]]; then
    echo "Usage: $0 <neutree-chart.tgz>" >&2
    exit 2
fi

archive=$1
limit=1048576
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Helm stores root chart files alongside the rendered resources of all charts.
# Approximate the serialized file entries with one Base64 stream.
tar --exclude='neutree/charts/*' -xzOf "$archive" | base64 | tr -d '\n' > "$tmp/chart"
tar -xzOf "$archive" neutree/values-ha.yaml > "$tmp/values-ha.yaml"
if [[ ! -s "$tmp/values-ha.yaml" ]]; then
    echo "Empty values-ha.yaml in $archive" >&2
    exit 1
fi

check_size() {
    local profile=$1 values=$2 size percent
    shift 2
    helm template neutree "$archive" -n neutree -f "$values" \
        --set jwtSecret=render-test-secret,adminPassword=render-test-password \
        "$@" > "$tmp/manifest"

    # helm template includes hooks. gzip -7 approximates Go's compressed size
    # on the packaged charts. Live lookups and custom values can change the result.
    size=$(jq -cn --rawfile chart "$tmp/chart" --rawfile config "$values" \
        --rawfile manifest "$tmp/manifest" '{chart: $chart, config: $config, manifest: $manifest}' |
        gzip -7 | base64 | tr -d '\n' | wc -c)
    percent=$(awk -v size="$size" -v limit="$limit" 'BEGIN {printf "%.4f", 100 * size / limit}')
    printf '%s %s: estimated Helm release Secret %d bytes (%s%%)\n' "$archive" "$profile" "$size" "$percent"

    if (( size >= limit )); then
        echo "::error::$archive $profile reaches or exceeds the Kubernetes Secret limit ($limit bytes)" >&2
        exit 1
    elif (( size * 100 > limit * 95 )); then
        printf '::warning::%s %s uses %s%% of the Secret limit (Base64 chart: %d bytes, rendered YAML: %d bytes)\n' \
            "$archive" "$profile" "$percent" "$(wc -c < "$tmp/chart")" "$(wc -c < "$tmp/manifest")"
    fi
}

check_size default /dev/null
check_size ha "$tmp/values-ha.yaml"
check_size upgrade /dev/null --is-upgrade \
    --set api.service.type=NodePort,api.service.nodePort=32000,nodePort.externalHost=neutree.example.com

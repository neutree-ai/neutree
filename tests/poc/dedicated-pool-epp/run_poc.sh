#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
: "${KUBECONFIG:?Set KUBECONFIG to an isolated test cluster}"
ns=${NAMESPACE:-icp-poc-epp}
k() { kubectl -n "$ns" "$@"; }
existing=$(kubectl get namespace "$ns" --ignore-not-found -o json)
if [[ -n $existing ]]; then
  jq -e '.metadata.labels["neutree.ai/poc"] == "dedicated-pool-epp"' <<<"$existing" >/dev/null
fi
if [[ ${1:-} == --cleanup ]]; then
  kubectl delete namespace "$ns" --ignore-not-found
  exit
fi
if [[ -z $existing ]]; then
  kubectl create namespace "$ns"
  kubectl label namespace "$ns" neutree.ai/poc=dedicated-pool-epp
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git rev-parse HEAD
kubectl version
kubectl api-versions > "$tmp/apis"
if grep -E '^(gateway|inference)\.networking\.(x-)?k8s\.io/' "$tmp/apis"; then
  echo "Expected a cluster without Gateway API or InferencePool" >&2
  exit 1
fi
if [[ -z ${GATEWAY_IMAGE:-} ]]; then
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$tmp/gateway" ../../../cmd/neutree-gateway
  sha256sum "$tmp/gateway"
fi
# Recreate fixture processes to clear counters, affinity, labels and open connections.
k delete pod gateway client outage --ignore-not-found
k delete deployment chat direct passthrough llm-demo --ignore-not-found --wait=true
k delete service conflict outage --ignore-not-found
k create configmap scripts --from-file=worker.py --from-file=client.py --dry-run=client -o yaml | k apply -f -
k apply -f pool.yaml
k apply -f workers.yaml
if [[ -z ${GATEWAY_IMAGE:-} ]]; then
  k apply -f gateway.yaml
  k wait --for=jsonpath='{.status.phase}'=Running pod/gateway --timeout=180s
  k cp "$tmp/gateway" gateway:/run/poc/upload
  k exec gateway -- mv /run/poc/upload /run/poc/gateway
else
  k create --dry-run=client -f gateway.yaml -o json |
    jq --arg image "$GATEWAY_IMAGE" '(.items[] | select(.kind=="Pod") | .spec.containers[0]) |= (.image=$image | del(.command))' |
    k apply -f -
fi
# Envoy with the same configuration but no ext_proc server.
k get deploy llm-demo -o json | jq '{
  apiVersion:"v1",kind:"Pod",metadata:{name:"outage",labels:{fixture:"outage"}},
  spec:{automountServiceAccountToken:false,terminationGracePeriodSeconds:1,
        volumes:.spec.template.spec.volumes,containers:[.spec.template.spec.containers[0] | del(.resources)]}
}' | k apply -f -
k get service llm-demo -o json | jq '{
  apiVersion:"v1",kind:"Service",
  metadata:{name:"outage",labels:(.metadata.labels + {endpoint:"outage"}),annotations:{"neutree.ai/route-port":"http"}},
  spec:{selector:{fixture:"outage"}, ports:.spec.ports}
}' | k apply -f -
for d in llm-demo chat direct passthrough; do k rollout status deployment/"$d" --timeout=180s; done
k wait --for=condition=Ready pod/gateway pod/client pod/outage --timeout=180s
k get pods
k get role -o json | jq -c '.items[] | {case:"P02",role:.metadata.name,rules}'
k exec deploy/llm-demo -c envoy -- envoy --mode validate -c /etc/envoy/envoy.yaml >"$tmp/envoy" 2>&1 || { cat "$tmp/envoy"; exit 1; }
k exec deploy/llm-demo -c epp -- /app/epp --validate-config --config-file=/config/default-plugins.yaml \
  --endpoint-selector=app=pool-worker,neutree.ai/pool=llm-demo,neutree.ai/member=combined --endpoint-target-ports=8000 >"$tmp/epp" 2>&1 || { cat "$tmp/epp"; exit 1; }
grep -i 'configuration.*ok' "$tmp/envoy"
grep -i 'configuration is valid' "$tmp/epp"
pool=$(k get pod -l app=pool-router -o json)
ip=$(jq -r '.items[0].status.podIP' <<<"$pool")
node=$(jq -r '.items[0].spec.nodeName' <<<"$pool")
pod=$(jq -r '.items[0].metadata.name' <<<"$pool")
workers() {
  k get pods -l 'fixture in (chat,direct,passthrough)' -o json |
    jq -r '.items[] | select(.metadata.deletionTimestamp==null) | .metadata.name+"="+.status.podIP+":8000"' | sort
}
mapfile -t targets < <(workers)
client() { k exec client -- python -u /poc/client.py "$1" "$ip" "${targets[@]}"; }
sample() {
  k get --raw "/api/v1/nodes/$node/proxy/stats/summary" |
    jq -c --arg pod "$pod" --arg ns "$ns" --arg phase "$1" '
      .pods[]|select(.podRef.name==$pod and .podRef.namespace==$ns)|.containers[]|
      {case:"P20",phase:$phase,name,time:.cpu.time,cpu_ns:.cpu.usageCoreNanoSeconds,
       RSS:.memory.rssBytes,working_set:.memory.workingSetBytes} | select(.RSS and .cpu_ns and .working_set)' >>"$tmp/$1"
}
measure() {
  local phase=$1 pid deadline
  if [[ $phase == idle || $phase == recovered ]]; then sleep "$2" & else client "$phase" & fi
  pid=$!
  while kill -0 "$pid" 2>/dev/null; do
    sample "$phase"
    sleep 4
  done
  wait "$pid"
  deadline=$((SECONDS + 30))
  # Kubelet caches samples independently for each container.
  while true; do
    sample "$phase"
    if jq -se 'group_by(.name) | length == 2 and all(.[]; unique_by(.time) | length >= 2)' "$tmp/$phase" >/dev/null; then break; fi
    (( SECONDS < deadline )) || { cat "$tmp/$phase"; exit 1; }
    sleep 3
  done
  jq -sc 'group_by(.name)[] | unique_by(.time) |
    .[], {case:"P20",phase:.[0].phase,name:.[0].name,
      millicores:((.[-1].cpu_ns - .[0].cpu_ns)/1000000 /
        ((.[-1].time | fromdateiso8601) - (.[0].time | fromdateiso8601))),
      peak_RSS:map(.RSS)|max,peak_working_set:map(.working_set)|max}' "$tmp/$phase"
}

SECONDS=0
measure idle 21
client main
client ready
first=${targets[0]%%=*}
second=${targets[1]%%=*}
k label pod "$first" neutree.ai/member-
client single
k label pod "$second" neutree.ai/member-
client empty
k label pod "$first" "$second" neutree.ai/member=combined
client restored
k scale deploy/chat --replicas=3
k rollout status deploy/chat --timeout=60s
mapfile -t targets < <(workers)
client expanded
k scale deploy/chat --replicas=2
k rollout status deploy/chat --timeout=60s
mapfile -t targets < <(workers)
client restored
k label pod -l fixture=passthrough endpoint=direct neutree.ai/pool=reserved --overwrite
client mixed
k label pod -l fixture=passthrough endpoint=passthrough neutree.ai/pool- --overwrite
k label service llm-demo neutree.ai/delegate-
k label pod -l fixture=direct endpoint=chat --overwrite
client standard
k label pod -l fixture=direct endpoint=direct --overwrite
k label service llm-demo neutree.ai/delegate=true
client valid
k get svc llm-demo -o json | jq '
  {apiVersion:"v1",kind:"Service",metadata:{name:"conflict",labels:(.metadata.labels + {"neutree.ai/delegate":"true"}),
    annotations:{"neutree.ai/route-port":"http"}},
   spec:{ports:.spec.ports,selector:.spec.selector}}' | k apply -f -
client invalid
k delete service conflict
client valid
k annotate service llm-demo neutree.ai/route-port=missing --overwrite
client invalid
k apply -f pool.yaml
client valid
k label service llm-demo neutree.ai/delegate-
client deleted
k label pod -l fixture=direct endpoint=chat --overwrite
client standard
k label service llm-demo neutree.ai/delegate=true
client valid
k label pod -l fixture=direct endpoint=direct --overwrite
client outage
measure load
measure budget
measure recovered 20
client stats
k logs pod/outage -c envoy --tail=2
k get pods -o json | jq -e '[.items[].status.containerStatuses[].restartCount] | add == 0'
echo "P01-P20 PASS in ${SECONDS}s"

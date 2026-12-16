# Dedicated pool scheduling without GPUs

Run from a Linux amd64 checkout with Go, Bash 4+, jq, kubectl and an explicit
`KUBECONFIG` for an isolated cluster without Gateway API or InferencePool CRDs.
Allow namespace and fixture management, Pod exec/logs and kubelet summary reads
(nodes/proxy). The router only lists and watches Pods and Services in its
namespace. EPP reads Pods there. The client and workers have no API token.

```sh
export NAMESPACE=icp-poc-epp
tests/poc/dedicated-pool-epp/run_poc.sh
tests/poc/dedicated-pool-epp/run_poc.sh --cleanup
```

The script creates and labels its namespace, resets the fixtures on rerun and
leaves them up for inspection. Cleanup deletes the entire labeled namespace.
The default build is a static gateway copied into an emptyDir on BusyBox.
Set `GATEWAY_IMAGE` to use an image with the gateway as its entrypoint.
Allow extra time for builds and image pulls before the timed checks.

The real cluster router watches dedicated pool entrypoint Services selected by
`--k8s-delegate-selector`. Ordinary routes pick from Ready Pods with the same
workspace and endpoint under `--k8s-label-selector`. The delegate calls the
Service's named TCP port over cluster DNS. Standalone Envoy uses llm-d EPP
to select one worker. A separate Envoy without EPP exercises failure handling.
Python workers emulate vLLM metrics and HTTP streams, including a first-frame
acknowledgement gate. This fixture does not run inference or transfer KV blocks.

| Cases | Checks |
| --- | --- |
| P01–02 | API discovery, configuration, EPP revision, membership, readiness and namespace roles |
| P03–06 | Pod routes, delegate conflict and invalid binding, route withdrawal, mixed labels |
| P07–10 | Readiness, label removal, scaling, queue and KV score reversals, empty pool and unavailable EPP |
| P11–12 | 16 s to headers or first frame, 35 s silence, gated 400 ms frames |
| P13–16 | Single worker call on 503, reset and truncation, cancellation before headers and after first frame, 30 concurrent streams |
| P17–18 | Request ID, service authorization, control headers, query and special paths |
| P19 | 16 MiB body cap, eight unfinished 15 MiB uploads against a shared 128 MiB budget, rejection and recovery |
| P20 | Per-container idle, load, budget and recovery samples |

Save stdout for JSON records and Envoy counters. Gauge arrays report running
requests, ext_proc streams and buffered bytes in that order. For each container,
divide the change in cumulative CPU nanoseconds by elapsed sample seconds and
1e9 to obtain cores. Use distinct kubelet timestamps. RSS and working set are
bytes. The load case drains 30 concurrent streams at 400 ms per frame for
26 seconds before cancelling all of them.

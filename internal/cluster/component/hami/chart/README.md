# HAMi Chart Modifications

Neutree embeds both the existing patched `hami-2.9.0.tgz` and the official
`hami-2.10.0.tgz` release chart repackaged with the scheduler rollout patch.
The Neutree cluster version selects a compatibility profile; the underlying
Kubernetes server version independently selects that profile's scheduler image.

## Cluster Version Matrix

`internal/component/version.go` defines the component image versions.
`internal/cluster/version/hami.go` owns the Neutree cluster compatibility
thresholds and HAMi selection. `internal/cluster/version/kubernetes.go` owns
the Kubernetes scheduler map, cluster-version gating, defaults and selection, server-version
normalization, and Helm capability conversion.
`clusterversion.SelectHAMiImageProfile(clusterVersion)` selects the first profile
whose minimum cluster version is met, starting with the newest profile.

| Neutree cluster version | HAMi version | Embedded chart | Scheduler profile |
| --- | --- | --- | --- |
| Supported `1.1.x` and `1.2.x` versions | `v2.9.0` (`component.HAMi`) | `hami-2.9.0.tgz` | Existing 1.26–1.32 pins; detected-version fallback for newer or unmapped minors |
| Base version `>= 1.3.0`, including RCs and build metadata | `v2.10.0` (`component.V130HAMI`) | `hami-2.10.0.tgz` | 1.26–1.35 pins; detected-version fallback for unmapped minors |
| Below `1.1.0`, empty, or invalid | Error | None | None |

The threshold uses the numeric base version: `1.3.0-rc.1` and
`1.3.0+build.1` select HAMi 2.10.0. Kubernetes server-version discovery does
not select the HAMi profile; upgrading Kubernetes alone does not change it.

Upgrading the control plane does not implicitly upgrade HAMi on an existing
Neutree 1.1/1.2 cluster. Reconciliation retains its 2.9.0 profile. A new cluster
explicitly selecting Neutree 1.3+ uses 2.10.0; an existing cluster moves to that
profile only when its Neutree cluster version is explicitly upgraded to 1.3+.
This does not upgrade Kubernetes. `component.HAMi` retains its existing 2.9.0
definition; `component.V130HAMI` is the HAMi version for Neutree 1.3+ clusters.

Both archives are loaded in-process with `loader.LoadArchive` in
`internal/cluster/component/hami/chart.go`.

## GPU scheduling controls

For cluster versions starting at `1.3.1-0`, the 2.10.0 profile selects
`neutree/hami:v2.10.0-p2` for the extender. Older profiles retain their pins.
P2 adds only the live cordon cache refresh from Project-HAMi/HAMi#3332
to P1. The device plugin and monitor stay on upstream 2.10.0.
The 1.4 offline package ships P2. Keep P1 in offline registries serving 1.3.0 clusters.

`GET /api/v1/system/info` lists compatibility rules for registered accelerator
types under `capabilities.accelerators`. A signed-in client can check `device_cordon`
against the cluster type, running version and virtualization setting.
`min_cluster_version` is an inclusive SemVer lower bound.
An absent feature does not permit new restrictions.

The cluster's optional `spec.nodes` list pairs each Kubernetes node `name`
with `disable` for node scheduling and `cordon_devices` for NVIDIA GPU UUIDs.
Node scheduling works on all Kubernetes cluster versions and is independent of HAMi.
Add device cordons by PATCH after the cluster reports a supported accelerator
type and device scheduling state for the target node. Cluster creation and
updates before discovery can still set node scheduling policies.
PATCH replaces the complete `spec` when supplied. Omitting `nodes` from a new
spec or sending `null` or `[]` clears all policies. A metadata-only PATCH
preserves them. A timestamp filter can guard a read-modify-write operation.
Neutree is the sole writer of `hami.io/device-cordon` on nodes with
`neutree.ai/nvidia-vgpu-enabled=true`. It reconciles the entire UUID list
and removes the annotation when the list is empty. Manual edits on these
nodes can be overwritten. Restoring a device only affects future allocations.
The NVIDIA plugin reports `unschedulable` from the node annotation. Only
`true` blocks new scheduling. If a write fails, the cluster reports the state
read before the write. If a read fails, previously confirmed restrictions stay
in effect for GPUs still present on that node. Other nodes report their own
results. If the GPU discovery label disappears, normal reconciliation leaves
the node's device restrictions unchanged and retains confirmed restrictions
for GPUs still in inventory. Once discovery resumes, the latest policy applies.
Cluster deletion clears restrictions on HAMi-managed nodes even without the
discovery label. HAMi processes
annotation changes asynchronously, so configuration and scheduling may briefly
differ. Running replicas keep their allocations.

Before disabling virtualization, clear cordons on present GPUs in a separate
cluster update and wait for scheduling to resume. A combined update is rejected.
Removed devices and node-level restrictions do not block this operation.

## Legacy 2.9.0 Chart

The patched 2.9.0 archive is restored unchanged from the repository baseline,
not reconstructed from the 2.10.0 chart. Its existing Neutree patches remain:

- `device-config.content` overrides `files/device-config.yaml` and chart defaults.
- `scheduler.updateStrategy` defaults to a zero-unavailable rolling update
  (`maxUnavailable: 0`, `maxSurge: 1`).
- Scheduler pod anti-affinity is soft
  (`preferredDuringSchedulingIgnoredDuringExecution`) so a replacement can
  schedule on a single-node cluster while leader election protects the overlap.

## Upstream 2.10.0 Source

- Release: https://github.com/Project-HAMi/HAMi/releases/tag/v2.10.0
- Archive: https://github.com/Project-HAMi/HAMi/releases/download/v2.10.0/hami-2.10.0.tgz
- Original archive SHA-256: `e1d8429b2270da1a5c26343d6d6fd2a0099ba7b944cf0f52eb20d6b9f14e5099`

The checksum identifies the unmodified upstream 2.10.0 download, not either
repackaged archive committed here.

## Deviation From Upstream 2.10.0

### `scheduler.updateStrategy`

`templates/scheduler/deployment.yaml` renders `spec.strategy` from
`values.scheduler.updateStrategy`. The packaged `values.yaml` sets:

```yaml
scheduler:
  updateStrategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 0
      maxSurge: 1
```

This preserves the Neutree 2.9.0 chart's rollout behavior: a replacement must
become ready before the only scheduler can be removed. These are the only two
files changed from the upstream release archive.

## Former Patches Now Provided Upstream

- `device-config.content` is supported directly by 2.10.0. The precedence remains
  `device-config.content` > `files/device-config.yaml` > chart defaults, so
  cluster-specific device configurations do not require repackaging the chart.
- Scheduler pod anti-affinity is already
  `preferredDuringSchedulingIgnoredDuringExecution`. It allows a single-node
  cluster to schedule the replacement pod while retaining the multi-node spread
  preference. Leader election protects the brief overlap.

Neither behavior needs a local patch in 2.10.0. Keep that profile's upstream
device-config defaults, including the new MIG profile allowlist and NUMA
topology setting; do not apply them to the legacy chart.

## Kubernetes Scheduler Images

Both profiles retain the existing Kubernetes 1.26–1.32 scheduler image pins
and the `v1.32.13` fallback when server-version discovery or parsing fails.
Only the Neutree 1.3+ profile adds pins for Kubernetes 1.33–1.35:

| Kubernetes minor | Legacy 1.1/1.2 profile | Neutree 1.3+ profile |
| --- | --- | --- |
| 1.26 | `v1.26.15` | `v1.26.15` |
| 1.27 | `v1.27.16` | `v1.27.16` |
| 1.28 | `v1.28.15` | `v1.28.15` |
| 1.29 | `v1.29.14` | `v1.29.14` |
| 1.30 | `v1.30.14` | `v1.30.14` |
| 1.31 | `v1.31.14` | `v1.31.14` |
| 1.32 | `v1.32.13` | `v1.32.13` |
| 1.33 | Detected server version | `v1.33.13` |
| 1.34 | Detected server version | `v1.34.12` |
| 1.35 | Detected server version | `v1.35.9` |

Unmapped minors use the detected server version, including its patch with
vendor suffixes removed. This applies to Kubernetes 1.33+ on the legacy
profile and 1.36+ on the new profile, as well as older unmapped minors. Such
clusters require a separately supplied offline scheduler image unless the
exact detected tag is already bundled; new-profile pins must not leak into
legacy scheduler selection.

The offline Kubernetes image list packages only the latest Neutree cluster
profile: HAMi `v2.10.0` and the 1.26–1.35 scheduler pins. The legacy 2.9.0 chart
remains embedded for existing Neutree 1.1/1.2 clusters, but its container image
is not included. Offline deployments of legacy clusters must supply their own
matching images.

Bundling or rendering an image is not real-cluster compatibility certification
and does not extend the Kubernetes project's security-support lifecycle.

## Node-Agent Artifacts

Node-agent publishing, builds, and image/version tiers remain independent work.
This change leaves the node-agent image-list entry unchanged; choosing a HAMi
profile does not publish or rebuild a matching node-agent artifact.

## Verification

- `go test ./internal/cluster/version` covers Neutree cluster compatibility
  gates, including HAMi selection and prerelease/base-version handling, plus
  Kubernetes scheduler selection at the cluster-version and Kubernetes-minor
  boundaries.
- `go test ./internal/cluster/component/hami` loads the embedded chart and
  renders every bundled Kubernetes minor, checking pinned images, scheduler
  configuration, absence of DRA, TLS/webhook protection, node scope, device
  configuration overrides/checksums, and zero-unavailable scheduler rollouts.
- `TestHAMiOfflineImages` checks that only the latest HAMi version and the
  latest profile's scheduler pins are in the offline Kubernetes image list.
- Reconciliation checks must distinguish unchanged legacy clusters from an
  explicit Neutree cluster-version upgrade to the 2.10.0 profile. Unit tests
  use fake clients and in-process rendering, not actual cluster certification.
- E2E virtualization coverage lives in
  `tests/e2e/accelerator_virtualization_test.go` and requires a configured
  Neutree deployment and GPU Kubernetes cluster. The reported component version
  must match the selected profile's `ChartVersion`, including when only the
  scheduler extender image changes.

This document does not assert that either profile has passed real-cluster E2E
validation. Local checks and compilation must be reported separately from any
deployment or compatibility certification.

# Neutree Grafana

`neutree/grafana:11.5.3-neutree.1` keeps the official Grafana 11.5.3 server,
configuration, entrypoint and user. It replaces the frontend with a source build
from the matching upstream commit, applying
`patches/0001-preserve-query-transport-errors.patch`.

The patch keeps backend-query transport failures in the error state. Upstream's
`DataSourceWithBackend.query()` otherwise converts errors without an HTTP status
(such as a rejected browser fetch) into successful empty results. Successful
empty queries still use the dashboard's existing no-value display. Existing
query errors and partial response data are preserved.

## Build

From the repository root:

```sh
docker buildx build --platform linux/amd64 --load \
  -t neutree/grafana:11.5.3-neutree.1 observability/grafana
```

The frontend builds on the builder's native architecture; the final server
image supports both `linux/amd64` and `linux/arm64`. The build verifies the
upstream archive checksum, pins both base-image manifests, applies the patch,
runs the upstream datasource and response-conversion tests, and builds the frontend
with its locked Yarn dependencies. Cypress's unused browser download is disabled.
It needs approximately 8 GiB of Node heap.

The `release-grafana` workflow builds both architectures. Its default mode only
builds; enabling `publish` pushes the image and records its digest in the job
summary. Publish this image before releasing a CLI, chart or offline package
that references it. When revising the patch, update its image version in the
Dockerfile, `internal/component/version.go` and the chart values. Keep the Compose
image repository aligned and regenerate the offline image list (`make sync-images-list`).

## Verify and roll back

In a disposable deployment, load the Router dashboard through its cross-origin
Portal iframe. Check successful data, a successful empty response, rejected
browser `/api/ds/query` requests, HTTP errors, a failure affecting only one panel,
and recovery after removing the fault and refreshing. Each failed panel must
show Grafana's native error indicator; empty panels must keep their no-value
display. Verify the current workspace/cluster and time-range filters throughout.

Also check another dashboard using a backend datasource, and replace an
in-flight refresh to check cancellation behavior. No parent-window messaging or
additional datasource probes are required.

To roll back, restore `grafana/grafana:11.5.3` in the deployment's image settings
and recreate Grafana through the original deployment method. Keep the existing
data volume, datasource provisioning and dashboards.

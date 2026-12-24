# neutree-cli

## Process Role

`neutree-cli` is **not** a runtime control-plane component. It's an operator-facing tool that runs on a workstation or jump host and drives:

- **Install / upgrade Neutree** — bootstrap the operational stack (`launch neutree-core`) and observability backends (`launch obs-stack`) via Docker Compose, locally or over SSH.
- **Resource CRUD** — apply / get / delete / wait on Neutree resources by talking to a deployed `neutree-api` over HTTP.
- **Engine package import** — register an engine into a running control plane from a `.tar.gz` / `manifest.yaml`.

It does **not**:
- run reconcile loops,
- expose HTTP endpoints,
- get embedded into `neutree-api` or `neutree-core`.

Entry point: `cmd/neutree-cli/neutree-cli.go` → `cmd/neutree-cli/app/cmd/cmd.go`.

## Subcommand Groups

Subcommands live under `cmd/neutree-cli/app/cmd/`. Each top-level directory is a Cobra subcommand group; resource-aware verbs branch by resource type internally (so adding a resource means touching each verb — see [`playbooks.md#adding-a-new-resource-type`](playbooks.md#adding-a-new-resource-type)).

| Subcommand group | Purpose |
|------------------|---------|
| `apply` | Create/update resources from a YAML/JSON manifest. |
| `get` | Read resources (single or list). |
| `delete` | Soft-delete a resource (sets `deletion_timestamp`; `neutree-core` finishes the job). |
| `wait` | Block until a resource reaches a terminal status — used heavily by E2E and install flows. |
| `cleanup` | Tear down a compose stack deployed by `launch` (`cleanup neutree-core` or `cleanup obs-stack`); `--remove-data` also drops volumes. |
| `launch` | Two subcommands: `launch neutree-core` (operational stack — neutree-api + neutree-core + Postgres/GoTrue/PostgREST + Kong + vmagent + vector) and `launch obs-stack` (VictoriaMetrics + Grafana). Both via Docker Compose. |
| `engine` | Engine-specific operations (import a package, list versions, ...). |
| `image` | Push an arbitrary container image into a Neutree-managed image registry (`image push`). |
| `model` | Model registry / catalog operations. |
| `packageimport` | The `import` command: import engine, cluster, control plane and tool packages. |
| `resource` | Generic resource operations not tied to a single verb. |
| `global` | Persistent flags shared across all subcommands. |

`version.go` holds the embedded version metadata.

## Authentication

Every subcommand that talks to a deployed `neutree-api` requires:

- `--server-url` — the API URL.
- `--api-key` (or env `NEUTREE_API_KEY`) — an API key created via `neutree-api` and resolved by `cmd/neutree-cli/app/cmd/global/global.go`.

The CLI sends the API key on `Authorization`; `neutree-api`'s `auth` middleware decrypts it and converts to a PostgREST JWT in-flight (see [`architecture-neutree-api.md#authentication`](architecture-neutree-api.md#authentication)). The CLI itself never sees a JWT.

`--insecure` disables TLS verification for local / self-signed deployments.

## Deploy Mode

`launch` installs Neutree via **Docker Compose**. The two subcommands render compose files under `deploy/docker/` and run `docker compose up -d` — locally on the operator's host or over SSH on a target node:

- `launch neutree-core` → `deploy/docker/neutree-core/docker-compose.yml`
- `launch obs-stack` → `deploy/docker/obs-stack/docker-compose.yml`

There is currently no Kubernetes-native install path in `neutree-cli`; the Helm chart at `deploy/chart/` is applied with `helm install` directly by operators outside this tool.

Note: this is independent from the runtime cluster mode (K8s vs SSH) — the runtime mode controls how user `Endpoint` resources are scheduled (`Cluster.spec.config`), not how the CP itself is installed.

### PostgreSQL 13 → 17 on upgrade

The compose stack runs `postgres:17.12` on the volume `neutree-core_pg17_data`. Earlier releases used PostgreSQL 13 on `neutree-core_pg_data`. When `launch neutree-core` finds the running `postgres` container on the old volume, it copies the data before `docker compose up` (`pg_migration.go`):

1. Pull missing images, refresh `db/` from the new `neutree-db-scripts`, start PostgreSQL 17 on the new volume as `neutree-pg-migration-target`.
2. Stop the writers (`neutree-core`, `neutree-api`, `postgrest`, `auth`). Kong keeps routing from its cache; vector holds usage records and retries.
3. Run `db-migration/pg-copy.sh copy` in a PostgreSQL 17 container: roles, `pg_dump`/`pg_restore`, scram passwords, then an inventory of both databases (objects, row counts, content checksums) that must match. The result is recorded in table `neutree_pg_migration` of the new server's `postgres` database.
4. `docker compose up` replaces the `postgres` container. The old volume is not in the compose file and is never modified.

If the copy fails, the writers are started again on the old database and `launch` exits non-zero. Running `launch` again is safe: an unfinished copy is discarded and redone.

`pg-copy.sh` and `inventory.sql` live in `db/pg-migration/`, shared with the Helm chart's migration Job; vendir copies the directory into `deploy/docker/neutree-core/db-migration/` and `deploy/chart/neutree/db-migration/`.

Rollback: run `launch neutree-core` of the earlier release (its CLI, its `--version`). Its compose file mounts `neutree-core_pg_data` again, which holds the data as it was when writes stopped; anything written after the upgrade, including login sessions, is not carried back. Upgrading again after a rollback is refused until `docker volume rm neutree-core_pg17_data` discards the earlier copy. `cleanup neutree-core --remove-data` also removes `neutree-core_pg_data`.

## Arbitrary Image Push

`neutree-cli image push <image>` tags a local Docker image into the `ImageRegistry` resource
named by `--image-registry` / `--workspace` and pushes it. The printed reference is what the
platform will pull, which makes it usable verbatim as an engine `image` override (the flex
engine's `engine_args.image`). Credentials come from the registry's stored auth via the
`credentials/image_registries` endpoint (`image_registry:read-credentials`), with
`--registry-username` / `--registry-password` as the fallback for keys that lack the permission.

Neutree only requires a registry's stored credentials to grant **pull** — the account behind them
may well be unable to push. That failure comes back from the registry as an opaque string, so
`explainPushFailure` classifies it by which credentials were actually used (stored / flags /
anonymous / unreadable) and names the thing to change: update the `ImageRegistry` resource, or pass
`--registry-username` / `--registry-password`. Failures that are not authentication failures are
returned untouched, so a missing local image is never misreported as a permission problem.

The target reference uses `util.RelocateImageRef`, **not** the `util.RewriteImageRef` the
orchestrators render pull specs with. The two agree except on Docker Hub prefixes: `RewriteImageRef`
deliberately leaves a reference alone when the registry is Docker Hub (already pullable, no prefix
needed), which on the push side would send the image to whatever registry the *source* reference
names — a different host than the one whose credentials are in play. `RelocateImageRef` always
applies the prefix; `RewriteImageRef` is now the Docker-Hub short-circuit in front of it.

Implementation: `internal/cli/image/` (`push.go` workflow, `pusher.go` Docker primitives).

## Engine Package Import

`neutree-cli` can register a new engine into a running control plane from an `.tar.gz` produced by `scripts/builder/build-engine-package.sh`. The flag surface is intentionally narrow: only `-p <engine-package>` (a tarball or manifest), no per-flag overrides for name/version/image/accelerator. If a needed engine has no package available, the answer is to file a Neutree request for one rather than synthesize a manifest by hand.

## Image Package Import

`import controlplane`, `import cluster` and `import tool` do the same work: load the images of a package from `scripts/builder/build-package.sh` and push them to a registry (`packageimport/images.go`). They differ only in their names and help texts.

A **tool package** holds the image of a tool that the platform runs as a job. The only one is llm-bench, which builds datasets from the access log and runs benchmarks. It is not in the cluster packages, because it is about 1 GB and not every cluster needs it. Build it with `make build-tool-package`. The image version is `component.LLMBench`, which must equal the version in `tools/llm-bench/pyproject.toml`. The dataset and benchmark controllers check that the image is in the image registry before they create a job.

## Adding CLI Behavior

For a new resource: every resource-aware verb (`apply`, `get`, `delete`, `wait`) needs a branch — see [`playbooks.md#adding-a-new-resource-type`](playbooks.md#adding-a-new-resource-type) for the per-verb checklist.

For a new operator workflow (e.g., a new `launch` target): add the subcommand under the matching group and the implementation under `internal/cli/` or `internal/deploy/` — keep `cmd/neutree-cli/app/cmd/<group>/*.go` small (boundary rule **R4**: cmd/ files stay under 500 lines).

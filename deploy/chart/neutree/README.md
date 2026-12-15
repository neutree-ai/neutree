# Neutree Helm chart

## CloudNativePG operator

PostgreSQL runs as a [CloudNativePG](https://cloudnative-pg.io) `Cluster`. The
chart always installs the operator itself, as the subchart `cnpg` (the official
`cloudnative-pg` chart 0.29.1, operator 1.30.1): one `helm install` sets up
everything, in both single and HA mode. The operator runs in the release
namespace and watches only that namespace (`cnpg.config.clusterWide=false`).
All `cnpg.*` values are passed to that chart.

- **Cluster-wide objects.** The operator chart also installs the CNPG CRDs,
  the admission webhook configurations `cnpg-mutating-webhook-configuration`
  and `cnpg-validating-webhook-configuration`, and the ClusterRoles
  `<release>-cloudnative-pg`, `<release>-cloudnative-pg-view`,
  `<release>-cloudnative-pg-edit` with a ClusterRoleBinding. Installing the
  chart therefore needs cluster-admin rights. The webhook names are fixed, so **a Kubernetes cluster can hold one
  Neutree release and no other CloudNativePG installation**. Installing into a
  cluster that already has CloudNativePG fails at render time.
- **Operator upgrades** come with chart upgrades. In-place updates of the
  instance manager are on (`ENABLE_INSTANCE_MANAGER_INPLACE_UPDATES`), so an
  operator upgrade neither restarts the PostgreSQL pods nor switches over.
- **PostgreSQL image upgrades.** A new `db.image` can bring another glibc,
  which sorts text differently. Once every instance runs the new image, the
  migration Job rebuilds the indexes of each database whose collation version
  changed (`REINDEX DATABASE`) and then records the new version; schema
  migrations wait for it. If a unique index cannot be rebuilt because rows are
  duplicates under the new collation, the Job fails and names the index:
  remove the duplicate rows, then run `helm upgrade` again.
- **First install.** The CRDs and the operator's webhook are not ready while
  helm creates the release, so helm does not create the `Cluster` on the
  first install. The migration Job `<release>-pg-migration-<revision>`
  creates it from the ConfigMap `<release>-pg-resources` as soon as the
  operator accepts it, and the next `helm upgrade` takes it over. (The Job
  also creates the Grafana database of HA mode, with SQL.) The same happens on the first upgrade from a
  release with the PostgreSQL Deployment. No manual step is needed; with
  `--wait`, allow a few minutes (`--timeout 15m`).
- **Uninstall keeps the database.** A pre-delete hook (Job
  `<release>-pg-keep`) detaches the `Cluster` from the ConfigMap
  `<release>-pg-resources` and hibernates it: the PostgreSQL pods stop, and
  the `Cluster` and its volumes stay. helm then removes the operator and the
  rest of the release. The CRDs stay too (they are shared by every CNPG
  `Cluster` in the Kubernetes cluster). Delete them only when no other
  `Cluster` exists: deleting a CRD deletes every object of that kind.
- **Reinstall.** `helm install` of the same release name into the same
  namespace finds the kept `Cluster`: the migration Job replaces it with the
  new manifest (single or HA mode, whichever is installed), wakes it, and the
  operator starts PostgreSQL on the kept volumes. Use the same `db.password`
  as before; the other database passwords are fixed or are applied again by
  the operator. A release under another name or namespace starts with a new
  database, and must first take the CRDs over:

  ```bash
  kubectl annotate --overwrite $(kubectl get crd -o name | grep '\.postgresql\.cnpg\.io$') \
    meta.helm.sh/release-name=<release> meta.helm.sh/release-namespace=<namespace>
  ```
- **Deleting the database.** After `helm uninstall`, delete the `Cluster`;
  its volumes go with it. Deleting the namespace does the same.

  ```bash
  kubectl -n <namespace> delete clusters.postgresql.cnpg.io <release>-pg
  ```

  `helm uninstall --no-hooks` skips the hook and deletes the database at once.
  If the operator does not accept changes to the `Cluster`, the hook fails and
  so does `helm uninstall`; fix the operator and run it again, or use
  `--no-hooks`.
- **Rollback.** helm never deletes the `Cluster` itself
  (`helm.sh/resource-policy: keep`); it is owned by the ConfigMap
  `<release>-pg-resources`, so a rollback to a release with the PostgreSQL
  Deployment, which has no such ConfigMap, deletes it (no hook runs on a
  rollback).
- **Offline installs.** `global.image.registry` does not apply to the operator
  image. Mirror `ghcr.io/cloudnative-pg/cloudnative-pg:1.30.1` and the
  PostgreSQL image in `db.image` (`ghcr.io/cloudnative-pg/postgresql:17.12-202611230809-standard-bookworm`),
  then set `cnpg.image.repository=<registry>/cloudnative-pg/cloudnative-pg`
  (and `cnpg.imagePullSecrets` if the registry needs them). Rendering fails
  when `global.image.registry` is set and `cnpg.image.repository` is not.

### Offline install

The offline bundle comes from `scripts/builder/build-package.sh --type
controlplane`. It holds `images/all-images.tar` and `manifest.yaml`. Images in
the tar keep their original names without the `docker.io/` prefix, for example
`kong/kong:3.9` and `cloudnative-pg/postgresql:17.12-202611230809-standard-bookworm`.

1. Load the tar on a host that can reach your registry, then retag and push
   each image under `<registry>`, keeping the rest of the path. The `images`
   list in `manifest.yaml` has the names and tags.

   ```bash
   docker load -i images/all-images.tar
   # For every image: docker tag <name>:<tag> <registry>/<name>:<tag>
   #                  docker push <registry>/<name>:<tag>
   ```

2. Install with three registry settings. The chart prefixes
   `global.image.registry` to its own images and to Victoria Metrics. Grafana
   reads `global.imageRegistry` instead, and the CloudNativePG operator reads
   `cnpg.image.repository`. Set all three, or some images still point at the
   public registries.

   ```bash
   REGISTRY=registry.example.com/neutree
   helm upgrade --install neutree ./deploy/chart/neutree \
     --set jwtSecret=<secret> \
     --set global.image.registry=$REGISTRY \
     --set global.imageRegistry=$REGISTRY \
     --set cnpg.image.repository=$REGISTRY/cloudnative-pg/cloudnative-pg
   ```

   For HA, add `-f deploy/chart/neutree/values-ha.yaml`.

If the registry needs credentials, create a pull secret in the release
namespace and set `global.imagePullSecrets[0].name=<secret>` and
`cnpg.imagePullSecrets[0].name=<secret>`.

## Database layout

PostgreSQL runs as one instance, or as three instances in HA mode (see
below). All components connect through the `<release>-pg-rw` Service, which
follows the primary. PostgREST and the seed Job add the TCP keepalive parameters in
`db.connectionParams`. GoTrue (pgx), golang-migrate (lib/pq) and Kong cannot
take them: the first two send unknown URL keys to the server, which rejects the
connection; Kong has no such option and relies on `pg_timeout` (5s per query).

## High availability

Install or upgrade in HA mode with the bundled overlay:

```bash
helm upgrade --install <release> <chart> -n <namespace> \
  -f <chart>/values-ha.yaml -f <your values>
```

See [High Availability](../../../docs/high-availability.md) for the
architecture, requirements, switching from single mode, and the behavior
under failures.

| Parameter | Default | HA mode (`values-ha.yaml`) |
|---|---|---|
| `ha.enabled` | `false` | `true`. Set it only through `values-ha.yaml`: rendering fails when `ha.enabled=true` is set without the overlay, and when the overlay is used with `ha.enabled=false` |
| `<component>.replicaCount` (`api`, `auth`, `postgrest`, `core`, `kong`, `vector`) | unset: 1 | unset: 3. An explicit value always wins |
| `<component>.affinity` | `{}` | When empty, a required one-pod-per-node anti-affinity. An explicit value is used as given |
| `db.instances` | unset: 1 | unset: 3, synchronous replication (`method: any, number: 1, dataDurability: required`), one instance per node |
| `vmagent.replicaCount` | unset: 1 | unset: 2 |
| `kong.globalRateLimit.enabled` | unset: off (each Kong replica counts API key rps/rpm on its own) | unset: on (Kong counts rps/rpm in PostgreSQL, shared by all replicas). An explicit value always wins |
| `vector.persistence` | one PVC for the Vector Deployment (`Recreate`) | Vector runs as a StatefulSet; each pod gets its own PVC of the same size and storage class |
| `victoria-metrics-cluster.*` | 1 vminsert, vmselect, vmstorage | 3 each, `replicationFactor: 2`, `dedup.minScrapeInterval: 5s` |
| `grafana.replicas`, `grafanaDatabase.enabled` | 1, `false` (SQLite on a volume) | 2, `true` (the `grafana` database of the PostgreSQL Cluster) |

## Upgrading from a release with the PostgreSQL Deployment

Releases before 1.3 ran PostgreSQL 13 as the Deployment `<release>-postgresql`.
A plain `helm upgrade` moves the data into the new Cluster:

1. The chart keeps the old Deployment, Service and PVC exactly as they are (the
   PVC gets `helm.sh/resource-policy: keep`) and creates the Cluster (through
   the migration Job, see [CloudNativePG operator](#cloudnativepg-operator)).
2. The Job `<release>-pg-migration-<revision>` waits until the Cluster is
   ready (in HA mode the Cluster is created with `dataDurability: preferred`
   and the Job sets `required` at this point), then stops writes to the old database: it points the old Service at
   no pod and closes the open connections. Writers get connection errors and
   retry; the running Kong pods keep routing from their cache.
3. It copies roles (`pg_dumpall --roles-only`) and the database
   (`pg_dump` / `pg_restore`), resets the `auth_admin` and `kong_admin`
   passwords (PostgreSQL 17 uses scram-sha-256), and compares the copy with the
   source: roles, schemas, tables, columns, constraints, functions, triggers,
   policies, sequences, and the row count and content checksum of every table.
4. When they match, it records the migration in the `neutree_pg_migration` table
   of the Cluster's `postgres` database and scales the old Deployment to 0.
   Pods that use the database wait for this Job before they start.

If any step fails, the Job puts the old Service back, so the pods that have not
been replaced yet keep working on the old database, and the Job retries
(`db.migration.backoffLimit`). Re-running is safe: each attempt restores into a
freshly created database. Inspect a failure with
`kubectl logs job/<release>-pg-migration-<revision>`.

Writes are unavailable from step 2 until the new PostgREST and auth pods are
ready, typically under a minute plus the copy time (about 10 s for 25 MB).

### Rolling back

Before the cleanup below, the old database is untouched:

```bash
helm rollback <release> <previous-revision>
```

This restores the old Deployment (1 replica), its Service selector and the old
components, and deletes the Cluster. Data written after the upgrade is not
carried back. Upgrading again repeats the migration from the old database.

### Cleaning up

Once the upgrade is confirmed, delete the old objects; the chart never deletes
them on its own:

```bash
kubectl -n <namespace> delete deployment <release>-postgresql
kubectl -n <namespace> delete service <release>-postgresql-service
kubectl -n <namespace> delete pvc <release>-postgresql-pvc
```

After this, rolling back to a release before 1.3 is no longer possible.

## PVC resource policy

`persistence.resourcePolicy` defaults to `keep` for the standalone Vector,
VictoriaLogs and vmagent PVCs. Set it to `""` to omit the
`helm.sh/resource-policy` annotation and allow Helm to delete those PVCs on
uninstall. In HA mode, Vector uses StatefulSet volume claim templates and
vmagent uses ephemeral storage, so this setting only applies to VictoriaLogs.

This setting does not change PostgreSQL retention (including the legacy PVC),
StatefulSet volume retention, or subchart PVC annotations such as
`grafana.persistence.annotations`.

## Grafana access through the API

Browsers access Grafana at `/api/v1/grafana/` on the Neutree API origin.
The existing `system.grafana.url` value and API `--grafana-url` flag specify the
upstream base URL reachable from the API server. When unset, the chart uses
its internal Grafana Service. Grafana defaults to `ClusterIP`; Kong and VMInsert
retain their LoadBalancer defaults.

The API strips the public prefix before forwarding. Grafana therefore uses
`server.root_url=/api/v1/grafana/` and `server.serve_from_sub_path=false`, serving
requests at its backend root while generating browser links under the public
prefix. Its root_url is not used to infer the upstream address.

The entire Grafana proxy is exempt from Neutree authentication. Grafana's own
access controls, including anonymous Viewer access, remain in effect; other API
routes still require authentication. No Neutree Cookie bridge is introduced.

The proxy uses the upstream Host for routing and preserves the public Host in
`X-Forwarded-Host`. Non-empty Origin headers must match the public scheme/host
before translation for Grafana's CSRF and Live checks. A TLS-terminating ingress
must overwrite forwarded headers. Route the public proxy path through the API
Ingress, including WebSocket upgrades. Only proxy trusted Grafana instances,
whose scripts share the Neutree UI origin.

For external Grafana, set `system.grafana.url` to its API-reachable base URL and
configure its public root_url and backend prefix handling consistently. Set
`grafana.enabled=false` if the bundled instance is not needed. Standard Grafana
session/OAuth cookies are supported; custom cookie names, HTTP Basic and
auth-proxy SSO require separate integration.

When upgrading, the existing URL now names an API upstream, rather than a
browser destination. Ensure the API can reach it and update Grafana's public
root_url and prefix handling. A previous public root_url is not an upstream
fallback. Update the UI before switching system/info to return the proxy path,
or deploy the UI and API together. Existing external Grafana links/bookmarks
are outside the product proxy and may need updating.

Rollback must restore the API, UI, Grafana server settings and external
Service/Ingress configuration together. Grafana data and PVCs are unchanged;
a recreated LoadBalancer may receive a different address.

Docker keeps the same networks and uses the existing URL flag:

```bash
neutree-cli launch obs-stack
neutree-cli launch neutree-core --jwt-secret <secret> \
  --grafana-url http://<obs-host>:3030
```

Only the API needs access to the obs-stack host port. No new Grafana URL flags
or separate direct/proxy modes are needed.

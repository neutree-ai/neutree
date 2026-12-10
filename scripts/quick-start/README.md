# Package metadata updater

`package-metadata.py` owns the shared inventory on the artifact server. It reads
completed archive names, byte sizes, checksum companions and Engine manifests;
Producer workflows manage artifact payloads.

Each producer calls it after its existing upload succeeds. The script selects
only that producer's exact version/variants/architectures, merges them under the
runid marker and updates `packageMetadata.json`. Control-plane producers also
freeze the complete JSON in their release directory. Independent Cluster,
Engine and tools updates do not republish Quick Start or rewrite old snapshots.

`PLATFORM_RELEASE_VERSION` associates independent materials with the current
platform release cycle. Update it in this script when starting a release cycle.
Control-plane association derives from the actual packaged version.

Community vLLM, SGLang and llama.cpp use the shared Engine package workflow:
archive/checksum/manifest upload with curl, then exact metadata registration,
then the existing success notification. Configure `ENGINE_PACKAGE_FILE_SERVER_URL`
and `QUICK_START_FILE_SERVER_URL` before enabling real publication.

Enterprise copies this script through its existing `make sync-community` process.
Quick Start script construction and tools packaging remain in Enterprise;
producer workflows own payload and script uploads.

The script accepts parameters or the corresponding workflow environment variables:

```sh
python3 scripts/quick-start/package-metadata.py \
  --kind engine --engine-name sglang --source-version v0.5.10 --arches amd64 \
  --source-url "$ENGINE_PACKAGE_FILE_SERVER_URL" \
  --server-url "$QUICK_START_FILE_SERVER_URL"
```

The artifact endpoints must share an artifact root. Metadata paths are derived
relative to that root. Missing selected packages, checksum companions or Engine
manifests stop registration before the inventory is written.

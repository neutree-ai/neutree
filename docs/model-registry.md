# Model Registry

This document describes how Neutree manages model storage and retrieval through Model Registries.

## Overview

Neutree supports two types of model registries:

- **HuggingFace**: Connects to HuggingFace Hub for downloading public or private models
- **File-based**: Local or network-attached storage using BentoML's model format

This document focuses on the file-based registry, which is recommended for production environments where you need full control over model storage.

## File-based Registry

The file-based registry stores models on filesystem using BentoML's model format. Two connection types are supported:

| Type | URL Format                     | Use Case                              |
| ---- | ------------------------------ | ------------------------------------- |
| NFS  | `nfs://server:/path/to/models` | Multi-node deployment, shared storage |

For NFS, Neutree automatically mounts the remote path to a local mount point during registry connection.

### NFS Server Settings for Uploads

Browser uploads stage files under `.staging/` in the registry and publish them by rename. If an API replica dies while it completes an upload, the NFS server keeps that client's state until its NFSv4 lease expires. Until then, other replicas block on the session's files: completing the upload again waits for the lease to expire, and the session status answers `503 storage_slow` after 5 seconds. Clients keep polling.

On a Linux NFS server (nfsd), these settings control how long this lasts:

- **Lease time** (default 90 seconds, range 10–3600): `lease-time` in the `[nfsd]` section of `/etc/nfs.conf`, or `rpc.nfsd --lease-time`; it is `/proc/fs/nfsd/nfsv4leasetime`, which can only be changed while nfsd is stopped. A shorter lease ends the wait sooner, but clients renew more often and lose their state after shorter network outages. Do not set `grace-time` below the previous lease time.
- **Delegations**: nfsd grants delegations through kernel file leases, so `sysctl fs.leases-enable=0` stops it from granting any. This applies to every file lease on the server, not only NFS.
- **Manual recovery**: writing `expire` to `/proc/fs/nfsd/clients/<id>/ctl` revokes a dead client's state at once (see `clients/<id>/info` to find it).

See rpc.nfsd(8), nfs.conf(5), nfsd(7) and proc_sys_fs(5).

### Concurrent Uploads per API Replica

Each neutree-api replica serves at most 3 file transfers (tus `PATCH` requests) at a time. It computes each file's SHA-256 while the data arrives, which can take up to one CPU core per transfer. A transfer over the limit gets `503 too_many_uploads` with a `Retry-After` header, and the client tries again after that time. To change the limit, set the neutree-api flag `--model-upload-streams`.

## Directory Structure

Models are stored following BentoML's directory layout:

```
$BENTOML_HOME/
└── models/
    └── {model_name}/
        ├── latest              # Points to the latest version
        └── {version}/
            ├── model.yaml      # Model metadata
            └── ...             # Model files
```

The `model.yaml` file contains metadata including:

- `name`: Model name
- `version`: Version identifier (16-char base32 string)
- `module`: Framework module (e.g., transformers)
- `size`: Human-readable size
- `creation_time`: Timestamp

## Model Operations

### Import

Models are imported as `.bentomodel` archives (tar.gz format). The import process:

1. Extract archive to a temporary directory
2. Atomic rename to final destination
3. Update `latest` pointer

### Export

Export packages a model version into a `.bentomodel` archive for distribution.

### List

Traverses the models directory and reads `model.yaml` from each version, returning aggregated model information sorted by creation time.

## Integration with Endpoints

When an Endpoint references a model from a file-based registry:

1. **Kubernetes mode**: The model directory is mounted to the inference container via a Pod NFS Volume
2. **Static Nodes mode**: The model path is mounted into the Ray worker container

## Implementation Notes

The file-based registry implementation avoids calling BentoML CLI (Python) for core operations like listing and importing models. Instead, it directly reads and writes the filesystem structure. This eliminates the overhead of forking Python processes, significantly improving performance for frequent operations.

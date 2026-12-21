# Job Artifacts

A job can upload result files (a JSON summary, a CSV table) to the
control plane. They are stored in PostgreSQL, so they stay after the job's
container is gone, and JSON files can be queried with SQL (`api.job_artifacts.data_json`).

## Uploading from a job

The control plane sets two variables in the job container:

| Variable | Value |
|---|---|
| `CONTROL_PLANE_ARTIFACT_URL` | `<api-external-url>/api/v1/jobs/<workspace>/<name>/artifacts` |
| `CONTROL_PLANE_ARTIFACT_TOKEN` | A token that identifies this job. It can upload artifacts of this job, and a job that builds a Dataset can also read the source records of that Dataset |

The job uploads a file with `PUT $CONTROL_PLANE_ARTIFACT_URL/<file>` before it exits:

```sh
curl --fail --retry 8 --retry-connrefused --retry-max-time 120 --max-time 120 \
  -H "Authorization: Bearer $CONTROL_PLANE_ARTIFACT_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Content-SHA256: $(sha256sum result.json | cut -d' ' -f1)" \
  -T result.json "$CONTROL_PLANE_ARTIFACT_URL/result.json" || exit 1
```

- `--retry` retries only transient errors (timeouts, 408, 429, 5xx). Do not use
  `--retry-all-errors`: it also retries a 413, which cannot succeed.
- Without `--retry-delay`, curl backs off exponentially, and `--retry-max-time`
  keeps retrying for up to 2 minutes. A restart of neutree-api takes about
  12 seconds, so a short fixed delay such as `--retry 5 --retry-delay 2` gives
  up too early.
- An upload with the same name replaces the old file, so a retry is safe.
- `|| exit 1` makes the job fail when the upload fails, so a job never succeeds
  with its result lost. Nothing can be recovered after the container exits.
- `Content-SHA256` is optional. When it is set, the server rejects a body with
  a different hash.

If the image has no curl:

```sh
python3 - result.json <<'EOF' || exit 1
import hashlib, os, sys, time, urllib.error, urllib.request
path = sys.argv[1]
data = open(path, "rb").read()
req = urllib.request.Request(
    os.environ["CONTROL_PLANE_ARTIFACT_URL"] + "/" + os.path.basename(path), data=data, method="PUT",
    headers={"Authorization": "Bearer " + os.environ["CONTROL_PLANE_ARTIFACT_TOKEN"],
             "Content-Type": "application/json",
             "Content-SHA256": hashlib.sha256(data).hexdigest()})
for attempt in range(8):
    try:
        urllib.request.urlopen(req, timeout=120)
        break
    except urllib.error.HTTPError as e:
        if e.code < 500 and e.code not in (408, 429):
            raise
    except OSError:
        pass
    if attempt == 7:
        sys.exit("upload failed")
    time.sleep(2 ** attempt)
EOF
```

## Limits

| Rule | Answer |
|---|---|
| File name not `[A-Za-z0-9._-]{1,128}`, or contains `..` | 400 |
| File name contains a raw `/` (no route matches) | 404 |
| `Content-SHA256` does not match | 400 |
| Token missing, expired or invalid | 401 |
| Token is for another job | 403 |
| Job has ended (Succeeded, Failed, Cancelled) or is being deleted | 409 |
| File over 20 MiB, job over 50 MiB in total, or over 32 files | 413 |

The token expires 7 days after submission, whatever the job's `timeout_seconds`
(on Ray the timeout does not count queue time). Uploads are refused as soon as
the job ends, so the token is only useful while the job runs.

## Reading artifacts

Reading needs `job:read` in the job's workspace.

```sh
neutree-cli artifacts job hello -w default                  # list
neutree-cli artifacts job hello result.json                 # download to ./result.json
neutree-cli artifacts job hello result.json -f - | jq .     # download to stdout
```

The API routes are `GET /api/v1/jobs/<workspace>/<name>/artifacts` and
`GET /api/v1/jobs/<workspace>/<name>/artifacts/<file>`.

Artifacts are deleted with their job.

## Control-plane address

Jobs reach neutree-api at `--api-external-url` of neutree-core:

- `neutree-cli launch neutree-core` sets it to `http://<node-ip>:3000`; change it
  with `--api-external-url`.
- The Helm chart uses `api.externalUrl`, else the API Ingress, else the API
  Service (its NodePort or LoadBalancer address when it has one). A proxy in
  front of the API must allow request bodies of at least 20 MiB.

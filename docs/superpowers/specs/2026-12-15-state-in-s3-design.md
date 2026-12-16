# lmon state in S3/R2: design

Date: 2026-12-15

## Goal

Let lmon keep its config and its users in an S3-compatible object store
(Cloudflare R2 on the k3 cluster), so that:

- UI changes to config persist on Kubernetes, where `config.yaml` is a
  read-only ConfigMap. Today a UI change applies in memory, the save fails with
  a 500, and the change is lost at the next restart.
- The aggregator needs no node-local volume and can move to any node.
- Several lmon instances can share one config and one user list.

## Configuration

- `LMON_STATE_S3_URL`: path-style prefix, for example
  `https://<account>.r2.cloudflarestorage.com/<bucket>/lmon/`. lmon stores:
  - `<prefix>config.yaml`: the same YAML as today's config file.
  - `<prefix>users.json`: the users file from the user-access design.
- `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`: credentials.
- `AWS_REGION`: signing region, default `auto` (what R2 expects).
- `LMON_STATE_REFRESH`: how often to check for changes made by other
  instances, as a Go duration. Default `30s`.
- When `LMON_STATE_S3_URL` is unset, lmon uses local files exactly as today
  (`LMON_CONFIG_FILE`, `LMON_USERS_FILE`).
- A prefix that does not end in `/` gets one added.

## Components

### `objstore` package (new)

An S3 client for single objects, standard library only.

- `Client{Endpoint, Bucket, Prefix, AccessKey, SecretKey, Region, HTTP}` built
  by `FromEnv() (*Client, bool, error)` (false when `LMON_STATE_S3_URL` is unset).
- `Get(ctx, key) (data []byte, etag string, err error)`: `ErrNotFound` on 404.
- `Put(ctx, key, data, ifMatch string) (etag string, err error)`:
  - `ifMatch == ""` sends `If-None-Match: *` (create only).
  - otherwise sends `If-Match: <etag>`.
  - 412 returns `ErrConflict`.
- Requests are signed with AWS Signature Version 4 (`UNSIGNED-PAYLOAD` is not
  used; the payload SHA-256 is signed). Path-style URLs.
- Other non-2xx responses return an error that includes the status and the
  S3 error code from the XML body, never the credentials.
- A 10s timeout per request.

### Backend interface

Both stores read and write through:

```go
type Backend interface {
	Load(ctx context.Context) (data []byte, version string, err error) // ErrNotFound if absent
	Save(ctx context.Context, data []byte, version string) (newVersion string, err error) // ErrConflict on version mismatch
}
```

- File backend: today's behaviour (temp file + rename for users; Viper's file
  writes for config). Version is ignored and always "".
- Object backend: `objstore.Client` with a fixed key.

### Users (`auth.Store`)

- Uses the backend instead of the path. `NewStore` keeps its validation.
- Writes: build the new list, `Save` with the loaded version. On `ErrConflict`,
  reload, reapply the same change once, and save again. A second conflict
  returns `ErrConflict`, which the users API maps to 409.
- `Refresh(ctx)`: reload when the version changed.
- When the object backend can't be loaded at startup (network, auth or parse
  error), `NewStore` returns a store that is not loaded: only the env-var admin
  can sign in, every write returns `ErrNotLoaded` (503), and `Refresh` keeps
  trying. The file backend keeps today's rule: a bad file stops lmon.

### Config (`config.Loader`)

- With the object backend:
  - `Load` gets `config.yaml` from the store and reads it into Viper with
    `ReadConfig(bytes.Reader)`, then applies env overrides and defaults as now.
  - If the object does not exist, it reads the local config file as today and
    seeds the object with it (`If-None-Match: *`). If another instance seeded
    first (`ErrConflict`), it loads that object instead.
  - If the store can't be reached, it falls back to the local file, logs the
    error, and marks the loader not loaded: `Save` returns `ErrNotLoaded` until
    a refresh succeeds.
  - `Save` renders the YAML into a buffer (the same keys and secret handling as
    today: env-supplied webhook and database URLs are not written) and saves
    with the loaded version. On `ErrConflict` it returns the error; the web
    layer reloads and reapplies (see below).
- `Changed(ctx) (bool, error)`: reports whether the stored version differs from
  the loaded one, so the refresh loop can reload.

### Web and main

- `main.go` builds the object client from env once and hands it to the config
  loader and the user store.
- A refresh loop (every `LMON_STATE_REFRESH`) runs while the server runs:
  - users: `store.Refresh`.
  - config: when `Changed`, reload and apply the monitoring config with the
    same code path a UI change uses (`SetConfig`), replacing the in-memory
    config under the server lock. Monitors removed from the config are removed.
    Web host and port changes need a restart and are only logged.
- A UI config change that gets `ErrConflict`: reload from the store, reapply
  the requested change once, save again. A second conflict returns 409.
  `ErrNotLoaded` returns 503 with a message that the state store is unavailable.

## Behaviour summary

| Situation | Result |
|---|---|
| `LMON_STATE_S3_URL` unset | Local files, exactly as today |
| First start, no objects | Config seeded from the local file; empty users object created |
| Later starts | Config and users come from the store; the local file is ignored |
| Two instances change the same object | One wins; the other reloads and reapplies once |
| Another instance changed something | Picked up within `LMON_STATE_REFRESH` |
| Store unreachable at start | Runs on the local config file; only the env admin signs in; changes refused until a refresh succeeds |

## Testing

- SigV4: the AWS documentation example request and signature.
- A fake S3 server (`httptest`) with GET, PUT, ETags, `If-Match` and
  `If-None-Match: *`, and a switch to fail requests:
  - client: get, create-only, conditional update, 412, 404, error bodies;
  - users: load, conflict between two stores resolved by retry, refresh sees
    another store's change, unreachable at start then recovers;
  - config: seed once (two loaders race; one seeds, both load the same),
    save and reload, conflict, unreachable at start then recovers, secrets
    from env are not written to the object;
  - web: a refresh applies another instance's monitor change; a UI change
    retried after a conflict.
- Existing tests run unchanged in file mode.

## Deployment (k3-dev, after release)

- Replicate the R2 credentials Secret into `lmon` and set `LMON_STATE_S3_URL`
  to an `lmon/` prefix in the backup bucket on the aggregator.
- No volume. The ConfigMap stays as the seed for first start.

## Out of scope

- Listing, deleting or versioning objects; multipart uploads.
- Moving secrets (webhook URL, database URL) into the store.

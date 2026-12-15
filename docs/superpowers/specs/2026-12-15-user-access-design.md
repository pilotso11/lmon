# lmon user access: design

Date: 2026-12-15

## Goal

Let lmon decide who may use its web UI, so the k3 cluster aggregator can be
published at `lmon.staging.oshers.com` behind Google SSO. Today lmon has no
login, and its API can change the Slack webhook, add or delete monitors, and
restart containers.

## Turning it on

- `LMON_ADMIN_EMAIL` set: logins are enforced. Unset: lmon behaves as it does
  today. The NAS and the node agents do not set it.
- `LMON_USERS_FILE`: path of the users file. Default `/var/lib/lmon/users.json`.
- The `LMON_ADMIN_EMAIL` user is always an admin. It is not stored in the users
  file, and the UI and API cannot edit or delete it, so the admin cannot be
  locked out.

## Identity

- lmon reads the `X-Auth-Request-Email` header, which oauth2-proxy sets through
  Traefik forwardAuth. Emails are trimmed and compared case-insensitively.
- Anything that reaches the pod directly can forge this header. lmon trusts it
  only while logins are enforced, and the deployment must make sure only the
  proxy reaches lmon. On the cluster, a NetworkPolicy allows ingress to the
  aggregator only from the Traefik namespace.

## Roles and routes

Each user is `view` or `admin`.

| Route | No header | Not listed | view | admin |
|---|---|---|---|---|
| `GET /healthz` | allowed | allowed | allowed | allowed |
| View: `GET /`, `/index.html`, `/mobile`, `/history`, `/static/*`, `/metrics`, `/api/items*`, `/api/history`, `/api/summary` | 401 | 403 page | allowed | allowed |
| Admin: `GET /config`, `GET /api/config`, `/api/users*`, and every non-GET route | 401 | 403 | 403 | allowed |

- A route that is not in either list is treated as admin-only, so a new route is
  closed until someone classifies it.
- Browsers get an HTML 403 page; `/api/*` requests get a JSON error.
- The nav hides the Settings link for `view` users and shows the signed-in
  email and role.

## Cross-site request protection

While logins are enforced, a request with a method other than GET or HEAD is
rejected with 403 unless its `Origin` header (or, if there is none, its
`Referer`) has the same host as the request. The SSO cookie is shared across
`*.staging.oshers.com` with `SameSite=lax`, so without this check a page on
another subdomain could make changes with an admin's session.

## Users file

JSON, so it needs only the standard library:

```json
{"users": [{"email": "someone@example.com", "role": "view"}]}
```

- Loaded at startup. A missing file means no users. A file that cannot be
  parsed, or that holds an invalid email or role, stops lmon at startup with an
  error, rather than starting with nobody allowed in.
- Every change writes a temp file in the same directory, syncs it, and renames
  it over the old file, so a crash never leaves a partial file. The file mode
  is 0600.

## Components

### `auth` package (no dependency on `web`)

- `Role` (`view`, `admin`) and `User{Email, Role}`.
- `Store`: users in memory behind a `sync.RWMutex`, persisted to the users file.
  - `NewStore(path, adminEmail) (*Store, error)`
  - `List() []User` (sorted by email; does not include the env-var admin)
  - `Lookup(email) (Role, bool)` (includes the env-var admin)
  - `Create(email, role) error`, `Update(email, role) error`,
    `Delete(email) error`
  - Errors: invalid email, invalid role, already exists, not found, and
    protected (the env-var admin).
- `Middleware(store) func(http.Handler) http.Handler`: identity, route class,
  role check, Origin check. Puts the `User` on the request context.
  `UserFromContext(ctx)` reads it back.

### `web` changes

- `Server` wraps its router with the middleware when logins are enforced.
- New routes (admin only):
  - `GET /api/users`: list, including the env-var admin marked as locked.
  - `POST /api/users/{email}` with `{"role":"view"}`: create.
  - `PUT /api/users/{email}` with `{"role":"admin"}`: change the role.
  - `DELETE /api/users/{email}`: delete.
  - Errors map to 400 (invalid input), 403 (protected), 404 (not found) and
    409 (exists). `LoggingHandler` passes 404s on `/api/` paths through
    instead of redirecting them to the HTML 404 page.
- Settings page: a new Users card (`config-users.html`) in the existing
  Bootstrap card style. It shows a table of email and role, the env-var admin
  as a locked row, a role dropdown and Delete button for each user, and an add
  form with email and role. It is shown only while logins are enforced. The JS
  follows the `fetch` and `showToast` pattern in `config.js`.
- Templates get the current user, so the nav can hide Settings and show who is
  signed in.

### `main.go`

- Reads `LMON_ADMIN_EMAIL` and `LMON_USERS_FILE`. When the admin email is set,
  it builds the store (exits on error) and passes it to the web server. It works
  in both node and aggregator mode.

## Deployment (k3-dev, after an lmon release)

- Aggregator Deployment:
  - Set `LMON_ADMIN_EMAIL`.
  - Mount a 64Mi local-path PVC at `/var/lib/lmon`. The Deployment already uses
    `Recreate`, so two pods never share the volume.
- NetworkPolicy on the aggregator: allow ingress only from the `traefik`
  namespace. Kubelet probes come from the node and still work.
- Service, `wildcard-tls` Certificate and an IngressRoute for
  `lmon.staging.oshers.com` with the `oauth-auth` middleware only.
- The lmon Flux Kustomization depends on `cert-manager-config` and
  `traefik-config`.
- The NAS does not change.

## Testing

- Table-driven tests with `-race`, in the repo's existing style:
  - middleware: every route class against no header, not listed, view and
    admin; an unknown route defaults to admin-only; the Origin and Referer
    check; logins off leaves everything open.
  - store: CRUD, validation, the env-var admin cannot be changed, case-folding,
    atomic writes (no temp file left behind), a bad file fails at load, and
    concurrent reads and writes.
  - users API: status codes for each error.
- Rod UI tests in `uitest/` (error handling, no `Must*`):
  - as admin, add, change and delete a user from the Users card;
  - as `view`, Settings is hidden from the nav.
- Existing tests run with logins off and must pass unchanged.
- Live check after deploy:
  - Sign in as the env-var admin and add a second Google account as `view`.
  - Check that the second account sees the dashboard and gets 403 on Settings.
  - Check that any other account gets the 403 page.

## Out of scope

- Logins on the NAS (it has no SSO in front of it).
- Groups, audit logs, and per-monitor permissions.

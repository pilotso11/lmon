# lmon - Lightweight Monitoring Service
![go](https://github.com/pilotso11/lmon/actions/workflows/go.yml/badge.svg)
![docker](https://github.com/pilotso11/lmon/actions/workflows/docker.yml/badge.svg)
![Coverage](https://img.shields.io/badge/Coverage-92.2%25-brightgreen)

A lightweight, extensible monitoring service written in Go. lmon monitors system resources, disk usage, and application health, providing a modern web UI and flexible configuration. It can run standalone or deploy across a Kubernetes cluster with a centralized aggregator dashboard.


---

## Features

- Monitor disk usage for any filesystem path
- Monitor CPU and memory usage with configurable thresholds
- Monitor HTTP endpoints with health checks
- Monitor network connectivity via ICMP ping
- Monitor Docker container restart counts with restart capability
- **Kubernetes cluster monitoring** (events, node conditions, service health)
- **Aggregator mode** for cluster-wide visibility across multiple lmon node agents
- **PostgreSQL metrics recording** with history, sparklines, and retention management
- Web UI dashboard with traffic light status indicators
- Add/remove monitors and update thresholds via the web UI
- Webhook notifications for unhealthy states
- Configuration via YAML file and/or environment variables
- Systemd service support (auto/manual install)
- Docker, Podman, and Kubernetes support

---

## Requirements

- Go 1.24 or later (for build)
- Linux, macOS, or Windows for system monitoring
- PostgreSQL (optional, for metrics history)
- Kubernetes cluster (optional, for cluster monitoring and aggregator mode)

---

## Operating Modes

lmon runs in one of two modes, controlled by the `LMON_MODE` environment variable:

| Mode | Default | Description |
|------|---------|-------------|
| `node` | Yes | Standalone monitoring agent. Monitors the local host (disk, CPU, memory, ping, health checks, Docker). Exposes a `/metrics` JSON endpoint for aggregator scraping. |
| `aggregator` | No | Cluster-wide dashboard. Discovers lmon node agents via Kubernetes pod labels, scrapes their `/metrics` endpoints, and presents a unified cluster view. Can also run Kubernetes-native monitors (events, node conditions, service health). |

```bash
# Run as a node agent (default)
LMON_MODE=node ./lmon

# Run as an aggregator
LMON_MODE=aggregator ./lmon
```

---

## Installation

### From Source

```bash
git clone https://github.com/yourusername/lmon.git
cd lmon
go build

```

### Using Docker

```bash
docker build -t lmon .
docker run -p 8080:8080 -v /path/to/config:/etc/lmon lmon
```

### On Kubernetes

See [Kubernetes Deployment Guide](docs/kubernetes-deployment.md) for a complete walkthrough of deploying lmon with node agents, an aggregator, and optional Ingress.

Pre-built manifests are in `deploy/kubernetes/`.

---

## Configuration

lmon uses a YAML configuration file and/or environment variables. By default, it loads `config.yaml` from the current directory,
or `/etc/lmon/config.yaml` if present. You can override the config path using the
`LMON_CONFIG_FILE` or `LMON_CONFIG_PATH` environment variables.  If `LMON_CONFIG_FILE` includes a path it will
override any other specified path.

### Example Configuration (`config.yaml`)

```yaml
web:
  host: 0.0.0.0
  port: 8080

monitoring:
  interval: 60
  disk:
    root:
      path: /
      threshold: 80
      icon: hdd
    home:
      path: /home
      threshold: 80
      icon: hdd-network
  system:
    cpu:
      threshold: 90
      icon: cpu
    memory:
      threshold: 90
      icon: speedometer
    title: "lmon Dashboard"
  healthcheck:
    self:
      url: http://localhost:8080/healthz
      timeout: 10
      icon: activity
    google:
      url: https://google.com
      timeout: 10
      icon: heart-pulse
  ping:
    gateway:
      address: 192.168.1.1
      timeout: 1000
      amberThreshold: 100
      icon: wifi
  docker:
    app_containers:
      containers: "web-app, api-server, worker"
      threshold: 5
      icon: box

webhook:
  enabled: true
  url: http://localhost:8080/testhook
```

**Notes:**
- Disk and healthcheck monitors are keyed by name (e.g., `root`, `home`, `self`, `google`).
- `system.cpu` and `system.memory` thresholds are percentages. Memory usage is total minus available (MemAvailable on Linux), so it includes cache the kernel cannot reclaim, such as tmpfs.
- `ping.amberThreshold` is the response time in milliseconds that triggers amber (warning) status.
- `docker.containers` can be a comma or space-separated list of container names or IDs.
- `docker.threshold` is the maximum restart count before alerting.
- `webhook.enabled` and `webhook.url` control notification integration.

### Kubernetes Monitoring Configuration

When `kubernetes.enabled: true`, additional monitor types are available:

```yaml
kubernetes:
  enabled: true
  in_cluster: true       # Use in-cluster service account (default: true)
  kubeconfig: ""         # Path to kubeconfig (for out-of-cluster, optional)
  namespace: ""          # Default namespace filter (optional)

monitoring:
  k8sevents:
    pod_failures:
      namespaces: "default,production"  # Comma-separated, empty = all
      threshold: 10                      # Event count for Red status
      window: 600                        # Lookback window in seconds
      icon: lightning
  k8snodes:
    cluster:
      icon: hdd-rack
  k8sservice:
    api:
      namespace: production
      service: api-server
      health_path: /healthz
      port: 8080
      threshold: 80        # % healthy pods for Green status
      timeout: 5000  # milliseconds
      icon: globe
  k8scnpg:
    databases:
      namespaces: ""       # Comma-separated, empty = all
      max_backup_age: 36   # Hours (default 36); negative disables the backup age check
      icon: database
```

**Kubernetes Monitor Types:**

| Type | Status Logic |
|------|-------------|
| `k8sevents` | Green: 0 failure events, Amber: events < threshold, Red: events >= threshold |
| `k8snodes` | Green: all nodes Ready with no pressure, Amber: any pressure/cordoned, Red: any NotReady |
| `k8sservice` | Green: >= threshold% pods healthy, Amber: > 50% healthy, Red: <= 50% or zero pods |
| `k8scnpg` | Green: all CloudNativePG clusters healthy. Red: any cluster not in a healthy phase or missing ready instances, WAL archiving failing, last backup failed, no completed backup within `max_backup_age` (only for clusters with a ScheduledBackup or Backup), or an instance pod in CrashLoopBackOff or restarted in the last 15 minutes (init containers included). Reads `postgresql.cnpg.io/v1` resources, so the aggregator needs the CNPG rules in `deploy/kubernetes/rbac.yaml`. |

### Aggregator Configuration

The aggregator discovers and scrapes lmon node agents running as a DaemonSet:

```yaml
aggregator:
  node_label: "app.kubernetes.io/name=lmon-node"  # Pod label selector
  node_port: 8080                                   # Port on node agents
  node_metrics_path: /metrics                       # Metrics endpoint path
  scrape_interval: 30                               # Seconds between scrapes
```

The aggregator sends a webhook when a node agent becomes unavailable or recovers, and when a scraped node monitor changes status or is first seen in a non-Green status. Messages start with the node name. Nodes are identified by their Kubernetes node name, so a DaemonSet rollout does not cause new alerts.

These metric alerts use the raw scraped status. They ignore the node monitor's `alertthreshold`, so a monitor that flaps alerts on every change. Keep webhooks disabled on node agents when you run an aggregator, or you get each alert twice.

### Database Configuration (Optional)

Enable PostgreSQL to persist monitor snapshots for historical reporting, sparklines, and the `/history` page:

```yaml
database:
  url: "postgres://user:password@host:5432/lmon?sslmode=disable"
  retention_days: 7       # Days of history to keep (default: 7)
  batch_size: 1000        # Rows per purge batch (default: 1000)
  write_interval: 0       # Seconds between DB writes, 0 = every check (default: 0)
  prune_interval: 60      # Minutes between retention purge runs (default: 60)
  compact_after: 180      # Minutes of full-resolution data to keep (default: 180 = 3h)
  compact_interval: 15    # Downsampled bucket size in minutes (default: 15)
```

Data older than `compact_after` minutes is downsampled to one snapshot per `compact_interval`-minute bucket per monitor. Data older than `retention_days` is deleted entirely.

The database is always optional. When unavailable:
- The `/history` page shows a friendly message
- The `/api/history` and `/api/summary` endpoints return HTTP 503
- The `/healthz` endpoint is unaffected
- Sparklines render as empty placeholders

### Docker Monitoring

The Docker monitor tracks container restart counts and can restart containers via the web UI:

- **Requirements**: Docker socket access (typically `/var/run/docker.sock`)
- **Containers**: Specify container names or IDs (comma or space-separated)
- **Threshold**: Maximum restart count before triggering alerts
  - Green: Below 90% of threshold
  - Amber: Between 90% and threshold
  - Red: At or above threshold
- **Restart Action**: Click the restart button in the web UI to restart all containers in the monitor

**Security Note**: Docker socket access grants significant privileges. Ensure lmon runs with appropriate permissions and consider using read-only socket access where possible.

### Environment Variables

All config options can be set with the `LMON_` prefix. Examples:
- `LMON_MODE=aggregator` — set operating mode
- `LMON_WEB_HOST=127.0.0.1`
- `LMON_WEB_PORT=8080`
- `LMON_MONITORING_INTERVAL=30`
- `LMON_WEBHOOK_ENABLED=true`
- `LMON_WEBHOOK_URL=https://hooks.slack.com/services/...`
- `LMON_DATABASE_URL=postgres://user:pass@host:5432/lmon`
- `LMON_KUBERNETES_ENABLED=true`
- `LMON_MONITORING_DISK_NAS_PATH=/mnt/nas`
- `LMON_MONITORING_DISK_NAS_THRESHOLD=90`
- `LMON_MONITORING_DISK_NAS_ICON=hdd-network`
- `LMON_ADMIN_EMAIL=you@example.com` — turn on logins (see [Logins](#logins))
- `LMON_USERS_FILE=/var/lib/lmon/users.json`
- `LMON_STATE_S3_URL=https://<account>.r2.cloudflarestorage.com/<bucket>/lmon/` — keep config and users in S3 or R2 (see [State in S3/R2](#state-in-s3r2))

### Logins

lmon has no login of its own. To publish it, put it behind an SSO proxy that
sets `X-Auth-Request-Email` (for example oauth2-proxy with Traefik forwardAuth)
and set:

| Variable | Meaning |
|---|---|
| `LMON_ADMIN_EMAIL` | Turns logins on. This user is always an admin and can't be removed from the UI. |
| `LMON_USERS_FILE` | Users file, default `/var/lib/lmon/users.json`. Put it on a writable, persistent volume. |

Without `LMON_ADMIN_EMAIL`, lmon works as before: no logins. Set it only on
the instance you publish. Node agents scraped by an aggregator must not set it:
`/metrics` then needs a login, and the aggregator's scrapes get 401.

Users are `view` (dashboards and history) or `admin` (also configuration and
user management). Admins manage users in the Users card on the Configuration
page.

lmon trusts `X-Auth-Request-Email`, so only the proxy may reach it. On
Kubernetes, use a NetworkPolicy that allows ingress only from the proxy.

### State in S3/R2

By default lmon keeps its config in `config.yaml` and its users in
`LMON_USERS_FILE`. On Kubernetes the config file is often a read-only
ConfigMap, so changes made in the UI are lost at the next restart. To keep the
config and the users in an S3-compatible store (for example Cloudflare R2), set:

| Variable | Meaning |
|---|---|
| `LMON_STATE_S3_URL` | Path-style prefix: `https://<host>/<bucket>/<prefix>/`. lmon stores `<prefix>config.yaml` and `<prefix>users.json`. A missing trailing `/` is added. |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | Credentials. Required when `LMON_STATE_S3_URL` is set. |
| `AWS_REGION` | Signing region. Default `auto`, which R2 expects. |
| `LMON_STATE_REFRESH` | How often to check for changes made by other instances, as a Go duration. Default `30s`. |

- At the first start the config object does not exist. lmon creates it from
  the local config file once it has started with that config, so a local
  config that lmon can't load or apply is never copied into the store. If
  the write fails, each refresh tries again. The users object is created
  from `LMON_USERS_FILE` if that file exists and is valid, or as an empty
  list if there is no file. An instance without a local config file runs on
  defaults and does not create the object; its first saved change does.
  Later starts ignore the local config file.
- Every instance that shares a prefix runs the same config: the same role and
  the same monitors, for example replicas of one aggregator. Node agents, or
  lmon on different hosts, need their own prefix (or no store). Values from
  `LMON_*` environment variables, other than the webhook and database URLs,
  are written to the shared object like any other setting.
- Each instance applies the others' changes within `LMON_STATE_REFRESH`. Only
  monitors whose config changed are rebuilt; removed monitors are removed.
  Web, Kubernetes, aggregator and database settings keep the values the
  instance started with; lmon logs that a restart is needed when they change.
- Writes are conditional on the object's ETag. If another instance saved
  first, lmon reloads, applies the change again and saves once more. If that
  also fails, the API returns 409. A change that can't be applied or saved is
  undone. If the stored config can't be read or applied, a refresh logs it and
  tries again; the next change in the UI replaces it with that instance's
  config.
- If the config object is deleted while lmon runs, lmon keeps its running
  config and the next change recreates the object.
- If the store can't be reached at start, lmon runs on the local config file
  and only `LMON_ADMIN_EMAIL` can sign in. Changes return 503 until a refresh
  reads the store.
- The same happens if the users object can't be loaded, or is missing and the
  `LMON_USERS_FILE` that would seed it is invalid. The Users card on the
  settings page shows the error and the add form is off until the users load.
- If the store holds a config lmon can't read or apply at start, lmon runs on
  the local config file. A refresh keeps trying the stored config, and the
  next change in the UI replaces it.
- A webhook or database URL that comes from `LMON_WEBHOOK_URL` or
  `LMON_DATABASE_URL` is not written to the store.
- `webhook.url` and `database.url` from the local config file are not copied
  into the store when it is seeded, and later saves leave them out too. The
  instance that has them in its file keeps using them; other instances need
  them from their own file, the environment, or the UI (a URL set in the UI is
  stored).

---

## Running

### Command Line

```bash
./lmon
```

### As a Systemd Service

#### Manual Installation

1. Copy the binary to `/opt/lmon/lmon`
2. Copy `lmon.service` to `/etc/systemd/system/lmon.service`
3. Create the user/group: `sudo useradd -r -s /bin/false lmon`
4. Create `/etc/lmon` and copy your config
5. Enable and start:

```bash
sudo systemctl enable lmon
sudo systemctl start lmon
```

---

### Using Docker

Basic usage:
```bash
docker run -p 8080:8080 -v /path/to/config:/etc/lmon lmon
```

For accurate host metrics:
```bash
docker run -p 8080:8080 -v /path/to/config:/etc/lmon --pid=host --privileged -v /proc:/proc:ro lmon
```

### Using Docker Compose

Example `docker-compose.yml`:

```yaml
version: '3'
services:
  lmon:
    image: lmon
    ports:
      - "8080:8080"
    volumes:
      - ./config:/etc/lmon
      - /proc:/proc:ro
      - /:/host/root:ro
      - /home:/host/home:ro
      - /var/run/docker.sock:/var/run/docker.sock  # For Docker container restart
    environment:
      - LMON_WEB_HOST=0.0.0.0
      - LMON_WEB_PORT=8080
    pid: host
    privileged: true
    restart: unless-stopped
    healthcheck:
      test: ["CMD", "wget", "--no-verbose", "--tries=1", "--spider", "http://localhost:8080/healthz"]
      interval: 30s
      timeout: 10s
      retries: 3
      start_period: 5s

```

**Note:** To enable Docker container restart functionality, mount the Docker socket as shown above. The container needs appropriate permissions to access it:

```yaml
# Option 1: Run as root (simplest, but less secure)
user: "0:0"

# Option 2: Add user to docker group (recommended)
# First, get your docker group ID: getent group docker | cut -d: -f3
# Then add to compose file:
user: "1000:999"  # Replace 999 with your docker group ID
```

Run with:

```bash
docker-compose up -d
```

### Using Podman

Podman is supported as a drop-in replacement for Docker. Use similar flags as above.

### On Kubernetes

See the full [Kubernetes Deployment Guide](docs/kubernetes-deployment.md) for step-by-step instructions.

Quick start:
```bash
kubectl create namespace lmon
kubectl apply -f deploy/kubernetes/
```

---

## Web UI

- Access at `http://localhost:8080` (or your configured host/port).
- **Dashboard** (`/`) — Shows all monitored items with traffic light status (green/amber/red/gray). When Kubernetes is enabled, includes k8s event, node, and service monitors.
- **Aggregator View** (`/`, aggregator mode) — Cluster-wide dashboard showing all discovered node agents with per-node status grids.
- **History** (`/history`) — Detailed metric history with sparklines and status table (requires database).
- **Configuration** (`/config`) — Add/remove monitors and update settings.
- **Mobile View** (`/mobile`) — Mobile-optimized dashboard.

### API Endpoints

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/healthz` | GET | Health check (always 200 when running) |
| `/metrics` | GET | JSON metrics payload for aggregator scraping |
| `/api/items` | GET | Current status of all monitors |
| `/api/config` | GET | Current configuration |
| `/api/history` | GET | Historical snapshots (requires database) |
| `/api/summary` | GET | Aggregated status counts (requires database) |
| `/api/users` | GET | Users and the env-var admin (logins on, admin only) |
| `/api/users/{email}` | POST, PUT, DELETE | Add, change the role of, or remove a user: `{"role":"view"}` |

![Dashboard](screenshots/dashboard.png)
![Configuration](screenshots/config.png)

---

## Webhook Notifications

When a monitored item becomes unhealthy, lmon can send a JSON notification to the configured webhook URL. The payload includes:
- Timestamp
- Item ID and name
- Item type
- Status and value
- Message

Integrate with Slack, Discord, or custom endpoints.

---

## Testing

### Unit Tests

```bash
go test -race ./...
```

### UI Tests

UI tests use [go-rod](https://github.com/go-rod/rod) to verify dashboard and config functionality - they are run as part of the full test suite.
To run independently, use:

```bash
go test -v ./uitest
```


---

## Project Structure

```
lmon/
  main.go                    # Entry point with mode dispatch (node/aggregator)
  config/                    # Configuration management (Viper)
  monitors/                  # Core monitoring system
    disk/                    # Disk usage monitors
    system/                  # CPU and memory monitors
    healthcheck/             # HTTP health check monitors
    ping/                    # ICMP ping monitors
    docker/                  # Docker container monitors
    k8sevents/               # Kubernetes event monitors
    k8snodes/                # Kubernetes node condition monitors
    k8sservice/              # Kubernetes service pod health monitors
    k8scnpg/                 # CloudNativePG cluster monitors
    mapper/                  # Maps config to monitor instances
  aggregator/                # Node discovery and metrics scraping
  auth/                      # Optional logins: users file and route middleware
  objstore/                  # S3/R2 client (SigV4, conditional PUT) for config and users
  db/                        # Database layer (PostgreSQL, buffered writer, retention)
  web/                       # HTTP server, templates, API handlers
  webhook/                   # Webhook notification system
  deploy/kubernetes/         # Kubernetes manifests (RBAC, DaemonSet, Deployment, etc.)
  docs/                      # Documentation
```

---

## License

MIT

---

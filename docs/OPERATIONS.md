# Operations

Runbooks for operating DistTaskQueue in production. For *what* each component does and *why*, see [ARCHITECTURE.md](./ARCHITECTURE.md).

---

## 1. System inventory

What runs where. Current home: a Hetzner cx23 (2 vCPU / 4 GB, fsn1) running k3s.

| Component | Binary / image | Replicas | Health |
|---|---|---|---|
| API | `ghcr.io/smallchungus/disttaskqueue-api:latest` (`/api`) | 1 | `GET /healthz` |
| Worker — fetch | same image, `/worker --stage=fetch` | 1–5 (KEDA) | (no HTTP, relies on heartbeat) |
| Worker — render | same image, `/worker --stage=render` | 1–5 (KEDA) | same |
| Worker — upload | same image, `/worker --stage=upload` | 1–5 (KEDA) | same |
| Worker — test (synthetic demo) | same image, `/worker --stage=test` | 1–5 (KEDA) | same |
| Sweeper | same image, `/sweeper` | 1 | same |
| Scheduler | same image, `/scheduler` | 1 | same |
| Gotenberg | `gotenberg/gotenberg:8` | 1 | `GET /health` |
| Postgres | `postgres:16-alpine` StatefulSet | 1 | `pg_isready` |
| Redis | `redis:7-alpine` StatefulSet | 1 | `redis-cli ping` |
| KEDA | helm chart in `keda` namespace, ScaledObjects per worker pool (§13) | 3 pods | `kubectl -n keda get pods` |
| Ingress | `api` (networking.k8s.io/v1) routed through Traefik | — | `GET /healthz` via public IP |
| TLS / public URL | `https://dtq.willchennn.com` — Route53 A record + cert-manager (Let's Encrypt), terminated by Traefik | — | `curl https://dtq.willchennn.com/healthz` |

Every container-app pod pulls from GHCR. The `dtq-secrets` Kubernetes Secret holds `POSTGRES_PASSWORD`, `TOKEN_ENCRYPTION_KEY`, `GOOGLE_OAUTH_CLIENT_ID`, `GOOGLE_OAUTH_CLIENT_SECRET`.

---

## 2. Environment variables

Every binary is 12-factor. No file-based config.

### Shared

| Var | Default | Used by |
|---|---|---|
| `DATABASE_URL` | `postgres://dtq:dtq@localhost:5432/dtq?sslmode=disable` | all |
| `REDIS_URL` | `redis://localhost:6379/0` | all except oauth-setup |
| `TOKEN_ENCRYPTION_KEY` | required | worker (fetch/upload), scheduler, oauth-setup |
| `GOOGLE_OAUTH_CLIENT_ID` | required (except api / sweeper / worker-render) | worker, scheduler, oauth-setup |
| `GOOGLE_OAUTH_CLIENT_SECRET` | required (same) | same |

### api (`cmd/api`)

| Var | Default | Notes |
|---|---|---|
| `API_ADDR` | `:8080` | Listen address. |
| `DATABASE_URL` / `REDIS_URL` | empty | **If both empty, dashboard is disabled** (pod still serves `/healthz` and `/version`). Set both to enable `/`, `/api/stats`, `/api/jobs/recent`, `/api/demo/*`. |
| `GMAIL_SYNC_STALE_AFTER_SEC` | `300` | How old the last successful Gmail poll may be before `/api/stats` reports `gmail_sync.healthy: false` and the dashboard status line turns red. Keep it several times `SCHEDULER_POLL_INTERVAL_SEC`. |

### worker (`cmd/worker`)

| Var | Default | Notes |
|---|---|---|
| `--stage` flag | required | `fetch`, `render`, `upload`, or `test` |
| `DATA_DIR` | `/data` | Shared PV mount. Holds `mime/`, `pdf/`, `attachments/`, `meta/`. |
| `GOTENBERG_URL` | `http://gotenberg:3000` | Render-worker only. |
| `DRIVE_ROOT_FOLDER_ID` | empty (→ `root`) | Drive folder ID. Empty means "My Drive root." |
| `DRIVE_ROOT_PATH` | empty | Slash-delimited folders ensured under `DRIVE_ROOT_FOLDER_ID`. Example: `02_GmailBackup/Gmail Backup`. |

### sweeper (`cmd/sweeper`)

| Var | Default | Notes |
|---|---|---|
| `STALE_QUEUED_THRESHOLD_SEC` | `60` | How long a queued job without `last_error` can sit before the sweeper re-pushes it. |

### scheduler (`cmd/scheduler`)

Runs two loops in one binary: the primary Gmail History poll, and a secondary safety backfill.

| Var | Default | Notes |
|---|---|---|
| `SCHEDULER_POLL_INTERVAL_SEC` | `60` | Primary loop. Calls Gmail History API per user, enqueues fetch jobs for new messages. Short interval is safe — History API is cheap. |
| `BACKFILL_INTERVAL_SEC` | `3600` | Secondary loop. Safety net against History-cursor misses (e.g., cursor initialized after emails arrived). Set to `0` to disable. |
| `BACKFILL_WINDOW_HOURS` | `24` | How far back `messages.list` looks each backfill tick. Raise cautiously — pulls the whole window every tick. |

Backfill is idempotent: for each candidate message ID it calls `HasJobForMessage` on `pipeline_jobs` (any status) and only enqueues what's unknown. Log line per run: `backfill user done candidates=N enqueued=K skipped=M`.

### oauth-setup (`cmd/oauth-setup`)

| Var | Notes |
|---|---|
| `DATABASE_URL` | Required — target DB where the encrypted token will be written. |
| `GOOGLE_OAUTH_CLIENT_ID` / `SECRET` | Required. |
| `TOKEN_ENCRYPTION_KEY` | Required — same value the workers will use. |

Flags: `--email=wchen1396@gmail.com` — required, must match the Google account that will authorize.

---

## 3. Runbook — swap cloud providers

Time: ~20 min end-to-end. Order matters; skipping steps is what cost us an hour on the DO bring-up.

### 3.1 Provision the new host

```bash
# 2+ GB RAM, 1+ vCPU, 30+ GB disk, Ubuntu 24.04. Attach your SSH key at provision.
ssh root@<NEW_IP>
curl -sfL https://get.k3s.io | sh -
kubectl get nodes   # wait until Ready

# Copy kubeconfig to laptop, rewriting the server address:
ssh root@<NEW_IP> "cat /etc/rancher/k3s/k3s.yaml" \
  | sed "s|https://127.0.0.1:6443|https://<NEW_IP>:6443|" \
  > ~/.kube/dtq-new-config
chmod 600 ~/.kube/dtq-new-config
export KUBECONFIG=~/.kube/dtq-new-config
```

k3s ships with Traefik as the default `LoadBalancer` on :80. `deploy/k8s/27-ingress.yaml` wires `/` → `api:80` through it — no extra tunnel needed for the initial smoke test.

### 3.2 Create Secrets BEFORE applying manifests

The order is load-bearing: if postgres starts before `dtq-secrets` exists, the `POSTGRES_PASSWORD` env resolves to empty and postgres initializes `initdb` with whatever is there. Later creating the Secret does *not* re-initialize the DB, and auth fails with "password authentication failed" on every worker pod. Fix for that case is in §3.6 but it's avoidable by doing Secrets first.

```bash
kubectl apply -f deploy/k8s/00-namespace.yaml

# Image pull secret for the private GHCR image:
kubectl -n disttaskqueue create secret docker-registry ghcr-pull \
  --docker-server=ghcr.io \
  --docker-username=smallchungus \
  --docker-password="$(gh auth token)" \
  --docker-email=wchen1396@gmail.com

# Application secrets. PRESERVE TOKEN_ENCRYPTION_KEY from the old cluster —
# without it, the encrypted oauth_tokens rows you're about to copy in are
# unreadable and every user has to re-run oauth-setup.
OLD_KEY=$(KUBECONFIG=~/.kube/dtq-old kubectl -n disttaskqueue \
  get secret dtq-secrets -o jsonpath='{.data.TOKEN_ENCRYPTION_KEY}' | base64 -d)

kubectl -n disttaskqueue create secret generic dtq-secrets \
  --from-literal=POSTGRES_PASSWORD='dtq' \
  --from-literal=TOKEN_ENCRYPTION_KEY="$OLD_KEY" \
  --from-literal=GOOGLE_OAUTH_CLIENT_ID='<real-client-id>' \
  --from-literal=GOOGLE_OAUTH_CLIENT_SECRET='<real-client-secret>'
```

Keep `POSTGRES_PASSWORD=dtq` unless you also edit `01-config.yaml` to match — `DATABASE_URL` has `dtq:dtq` embedded. Rotating the password is a two-place change; don't half-do it.

### 3.3 Apply the rest of the manifests

```bash
kubectl apply -f deploy/k8s/

kubectl -n disttaskqueue rollout status statefulset/postgres --timeout=120s
kubectl -n disttaskqueue rollout status statefulset/redis --timeout=120s
kubectl -n disttaskqueue rollout status deployment/gotenberg --timeout=180s
kubectl -n disttaskqueue rollout status deployment/api --timeout=60s
kubectl -n disttaskqueue rollout status deployment/worker-fetch deployment/worker-render deployment/worker-upload deployment/sweeper deployment/scheduler --timeout=60s

kubectl -n disttaskqueue get pods     # all 9 Running
```

### 3.4 Copy user identity + OAuth token

Targeted copy, not a whole-DB `pg_dump`. Job history / queue state on the new cluster starts empty by design — only the bits that identify you and authorize Gmail/Drive move over.

```bash
KUBECONFIG=~/.kube/dtq-old kubectl -n disttaskqueue exec -i postgres-0 -- \
  pg_dump -U dtq -d dtq --table=users --table=oauth_tokens --data-only --inserts \
| kubectl -n disttaskqueue exec -i postgres-0 -- psql -U dtq -d dtq
```

The scheduler's first poll on the new cluster initializes `gmail_sync_state` from the current Gmail `historyId` — past emails are not re-processed, forward-sync resumes. `processed_emails` starts empty; that's fine because Drive folder lookups are idempotent (find-or-create by name).

### 3.5 Verify

```bash
curl -sS http://<NEW_IP>/healthz       # → "ok"
curl -sS http://<NEW_IP>/version       # → {"version":"…","commit":"<sha>"}
curl -sS http://<NEW_IP>/metrics | grep '^dtq_'   # gauges present
open http://<NEW_IP>/                  # dashboard loads

kubectl -n disttaskqueue logs deploy/scheduler --tail=20
# Expect: "initialized sync cursor" with user_id + history_id within ~10s of pod start.
```

E2E test: send yourself an email, wait up to 5 min (scheduler poll interval), check `<DRIVE_ROOT_PATH>/YYYY/Month YYYY/DD Month YYYY (Weekday)/` for the PDF.

### 3.6 Troubleshooting known bring-up failures

**Worker / sweeper / scheduler pods crash with `password authentication failed for user "dtq"`.** postgres initialized with a different password than what's now in `dtq-secrets`. Re-align without re-initdb:

```bash
kubectl -n disttaskqueue exec postgres-0 -- \
  psql -U dtq -d dtq -c "ALTER USER dtq WITH PASSWORD 'dtq';"
kubectl -n disttaskqueue rollout restart deploy/api deploy/sweeper deploy/scheduler \
  deploy/worker-fetch deploy/worker-render deploy/worker-upload
```

**gotenberg CrashLoopBackOff with `invalid overriding value 'tcp://…' from API_PORT`.** Should not occur on a fresh apply — `deploy/k8s/12-gotenberg.yaml` sets `enableServiceLinks: false` precisely to stop k8s auto-injecting `API_PORT` from the `api` Service. If you see it, the gotenberg manifest is stale; re-apply from main.

**External `/healthz` returns 404 even though the api pod is Running.** Traefik has no route to the api Service. Confirm `kubectl -n disttaskqueue get ingress` shows the `api` Ingress; if missing, `kubectl apply -f deploy/k8s/27-ingress.yaml`.

### 3.7 Decommission the old cluster

```bash
# Only after §3.5 green on the new cluster:
ssh root@<OLD_IP> "/usr/local/bin/k3s-uninstall.sh"
# Delete the VM at the cloud provider.
```

---

## 4. Runbook — set up a permanent public URL (named Cloudflare Tunnel)

Required: a Cloudflare account (free) and a domain you control (can use Cloudflare-registered domains or transfer DNS).

```bash
# One-time, on your laptop:
cloudflared tunnel login                              # opens browser
cloudflared tunnel create disttaskqueue               # creates tunnel, gives you a UUID
cloudflared tunnel route dns disttaskqueue dtq.yourdomain.com

# Creates ~/.cloudflared/<UUID>.json with credentials.

# Copy credentials file content into a k8s Secret:
kubectl -n disttaskqueue create secret generic cloudflared-tunnel \
  --from-file=credentials.json=$HOME/.cloudflared/<UUID>.json

# Deploy cloudflared as a pod:
cat <<'EOF' | kubectl apply -f -
apiVersion: apps/v1
kind: Deployment
metadata: { name: cloudflared, namespace: disttaskqueue }
spec:
  replicas: 1
  selector: { matchLabels: { app: cloudflared } }
  template:
    metadata: { labels: { app: cloudflared } }
    spec:
      containers:
        - name: cloudflared
          image: cloudflare/cloudflared:latest
          args: ["tunnel", "--no-autoupdate", "--config", "/etc/cf/config.yaml", "run"]
          volumeMounts:
            - { name: config, mountPath: /etc/cf }
      volumes:
        - name: config
          secret:
            secretName: cloudflared-tunnel
            items:
              - { key: credentials.json, path: <UUID>.json }
              - { key: config.yaml, path: config.yaml }
EOF
```

Config file content (as a second key in the Secret):

```yaml
tunnel: <UUID>
credentials-file: /etc/cf/<UUID>.json
ingress:
  - hostname: dtq.yourdomain.com
    service: http://api:80
  - service: http_status:404
```

URL is now stable, TLS is terminated at Cloudflare's edge, no inbound port open on the box.

---

## 5. Runbook — scale workers up/down

```bash
# scale render-worker to 3 replicas
kubectl -n disttaskqueue scale deployment/worker-render --replicas=3

# check
kubectl -n disttaskqueue get pods -l app=worker-render
```

All workers of a stage share the same Redis queue and Postgres claim arena. Adding replicas adds throughput until the shared resource saturates (Gotenberg CPU for render; Drive API rate limits for upload; Gmail API rate limits for fetch).

Observe scaling effect on the dashboard at `https://<public-url>/`: queue depth drops faster; running-count goes up.

### Caveat: PVC is ReadWriteOnce

All worker pods must be scheduled to the same node because they share a RWO PVC. On a single-node k3s cluster this is automatic. On a multi-node cluster, you need to either:

- Set a `nodeSelector` on the worker Deployments to pin them to one node.
- Upgrade the storage class to RWX (longhorn, NFS, cloud-provider RWX volume).
- Replace the filesystem staging with object storage (~1-day engineering task; not done today).

---

## 6. Runbook — recover from a failed deployment

### Symptoms: api pod stuck in `ImagePullBackOff`

Check the imagePullSecret:

```bash
kubectl -n disttaskqueue get secret ghcr-pull -o json \
  | jq -r '.data[".dockerconfigjson"]' | base64 -d
```

If that's missing the current GHCR token or the token expired, recreate it:

```bash
kubectl -n disttaskqueue delete secret ghcr-pull
kubectl -n disttaskqueue create secret docker-registry ghcr-pull \
  --docker-server=ghcr.io \
  --docker-username=smallchungus \
  --docker-password="$(gh auth token)" \
  --docker-email=wchen1396@gmail.com
kubectl -n disttaskqueue rollout restart deployment/api
```

### Symptoms: worker pods stuck in `CrashLoopBackOff`

```bash
kubectl -n disttaskqueue logs -l app=worker-fetch --tail=50
```

Most common cause: missing env var (e.g., `TOKEN_ENCRYPTION_KEY` not in `dtq-secrets`). Fix the Secret, pods self-recover on next restart.

### Symptoms: many jobs in `status='running'` but no heartbeats

Sweeper should be revive them. If sweeper is down:

```bash
kubectl -n disttaskqueue get pods -l app=sweeper
# If CrashLoop: check logs, fix, restart.
# If running but not sweeping: check for Postgres / Redis connection errors in logs.
```

### Symptoms: scheduler not enqueueing anything

```bash
kubectl -n disttaskqueue logs deployment/scheduler --tail=50
```

Likely causes:

- No users in the `users` table yet (run `oauth-setup`).
- OAuth token expired and refresh failed (the Google client auto-refreshes but needs a valid refresh token — re-run `oauth-setup`).
- Gmail API rate-limited (429 in logs — back off).

---

## 7. Runbook — first-time OAuth bootstrap

Use this for a brand-new user with no existing encrypted token anywhere. If you're migrating a user from an old cluster, skip this and use §3.4's targeted row copy — faster and no browser step.

```bash
# On your laptop (needs browser access):
kubectl -n disttaskqueue port-forward svc/postgres 5432:5432 &

export DATABASE_URL='postgres://dtq:dtq@localhost:5432/dtq?sslmode=disable'
export GOOGLE_OAUTH_CLIENT_ID=<from dtq-secrets>
export GOOGLE_OAUTH_CLIENT_SECRET=<from dtq-secrets>
export TOKEN_ENCRYPTION_KEY=<from dtq-secrets>

go run ./cmd/oauth-setup --email=you@gmail.com
# Opens browser → authorize → saves encrypted token. Scheduler picks up within 5 min.
```

The `POSTGRES_PASSWORD` in `dtq-secrets` is the one in use; adjust the connection URL if it differs from `dtq:dtq`.

---

## 8. Runbook — delete a user / revoke access

```bash
kubectl -n disttaskqueue exec -it postgres-0 -- psql -U dtq -d dtq <<'SQL'
DELETE FROM users WHERE email = 'user@to-revoke.com';
SQL
```

The `oauth_tokens`, `gmail_sync_state`, `processed_emails`, and `pipeline_jobs` (for synthetic + that user's real jobs) all cascade on user delete via `ON DELETE CASCADE` / `ON DELETE SET NULL`. Workers will see missing user_id on in-flight jobs and error cleanly.

Browser-side revocation (so Google invalidates the refresh token): https://myaccount.google.com/permissions → DistTaskQueue → Remove access.

---

## 9. Runbook — metrics and dashboards

### 9.1 Prometheus scrape target

`api` serves `/metrics` in Prometheus format. Metrics:

- `dtq_queue_depth{stage="fetch|render|upload|test"}` — gauge, LLEN of each queue.
- `dtq_job_count{status="queued|running|done|dead"}` — gauge.
- `dtq_alive_workers` — gauge, count of live heartbeat keys.
- `dtq_last_poll_success_timestamp_seconds` — gauge, Unix time of the newest successful Gmail poll; `0` when no user has synced. Feeds the "Gmail sync stale" alert (§16).
- Go runtime metrics from `promhttp` (heap, GC, goroutines).

Sample Prometheus scrape config:

```yaml
scrape_configs:
  - job_name: disttaskqueue
    scrape_interval: 10s
    static_configs:
      - targets: ['api.disttaskqueue.svc:80']
```

### 9.2 Dashboards

Today: the built-in HTML dashboard at `/`. Gmail sync status line (green/red, last successful poll, last email archived), queue-depth chart (Chart.js, 60 s window), job counts, live workers, recent jobs.

Future: Grafana dashboard fed by Prometheus. Not built; one-day task when we add Grafana to the cluster.

---

## 10. Backup & disaster recovery

- **Postgres:** nightly `pg_dump | gzip` via the `pg-backup` CronJob (`deploy/k8s/31-pg-backup.yaml`, 03:50 UTC) to `/data/backups/`, 7-day rotation. Restore: `gunzip -c /data/backups/dtq-<date>.sql.gz | psql -h postgres -U dtq dtq` (run inside the postgres pod or a psql pod). Caveat stated plainly: the dump lives on the same node's disk, so this protects against DB corruption or accidental deletion, not node loss. Node loss recovery = re-provision (§3) + `oauth-setup` re-auth.
- **Redis:** not backed up. It holds ephemeral queue state + folder cache. Loss means the sweeper re-pushes queued jobs from Postgres; folder cache rebuilds from Drive lookups on next upload. Acceptable.
- **`TOKEN_ENCRYPTION_KEY`:** the one piece of irreplaceable infra state. Keep a copy in a password manager (1Password etc.) — the cluster Secret is not a backup of itself. Loss = users must re-run `oauth-setup`.
- **Data volume (`DATA_DIR`):** in-flight MIME/PDF/attachments. Loss means the scheduler re-enqueues on next poll (forward-sync advances the cursor AFTER emails are processed, so unprocessed emails are still at `historyId <= cursor` and re-sync). Accept the loss. Files older than 7 days are deleted daily by the `data-gc` CronJob (`deploy/k8s/30-data-gc.yaml`) so the 30 GB volume never fills.

---

## 11. Capacity planning

Guidelines based on measured behavior.

| Scenario | Recommended spec |
|---|---|
| Personal inbox, ~100 emails/day | 1 vCPU, 2 GB RAM, 30 GB disk minimum. In production: Hetzner cx23 (2 vCPU / 4 GB, ~$6.5/mo) with headroom for KEDA scale-out. Runs cold. |
| Personal inbox, ~1,000 emails/day | 2 vCPU, 4 GB RAM. Mostly for the Chromium renders during bursts. |
| Multi-user, 10 users × 100 emails/day | 2 vCPU, 4 GB RAM + managed Postgres. PVC for workers must be RWX. |
| Multi-user, 100+ users | Move Postgres + Redis to managed services (RDS + ElastiCache or equivalent). Scale render-worker to 3–5 replicas. Replace `/data` with object storage. |

Render-worker is always the first bottleneck. Chromium's memory footprint per render (100–300 MB) dominates the box's RAM during bursts.

---

## 12. Runbook — chaos demo (kill a worker mid-job)

Proves the crash-recovery story end to end: a worker dies while processing,
the sweeper notices the expired heartbeat, the job retries on a fresh pod.

Prerequisites: kubeconfig pointing at the cluster, the stack deployed, and
the API reachable:

    kubectl -n disttaskqueue port-forward svc/api 8080:80 &
    export API_URL=http://localhost:8080

Run:

    ./scripts/chaos-demo.sh

What you should see (timings depend on WORKER_HEARTBEAT_TTL_SEC=15 and the
5 s sweep interval):

1. Job enqueued and claimed within a second or two.
2. Pod force-deleted while the job sleeps.
3. ~15–25 s later the sweeper marks it `queued` with `err=worker died`,
   `attempts=1`.
4. The replacement pod (Deployment recreates it in seconds) claims and
   finishes it: `done`.

A captured run lives in `docs/chaos-demo-sample.txt`. If the demo stalls,
check `kubectl -n disttaskqueue logs deploy/sweeper`.

---

## 13. Runbook — queue-depth autoscaling (KEDA)

Worker Deployments scale 1–5 replicas on Redis queue depth via KEDA
ScaledObjects (`deploy/k8s/29-keda-scaledobjects.yaml`). KEDA's redis
scaler runs `LLEN queue:<stage>` every 5 s and drives a standard HPA;
target is 25 queued jobs per replica.

One-time install:

    helm repo add kedacore https://kedacore.github.io/charts
    helm repo update
    helm install keda kedacore/keda --namespace keda --create-namespace

Then `kubectl apply -f deploy/k8s/29-keda-scaledobjects.yaml`.

Inspect scaling state:

    kubectl -n disttaskqueue get scaledobjects
    kubectl -n disttaskqueue get hpa
    kubectl -n disttaskqueue describe scaledobject worker-test

To load-test the scaler and produce the chart, see §14.

---

## 14. Runbook — flood loadtest with scaling chart

Fires /api/demo/flood (1000 synthetic jobs, 250 ms each) while sampling
queue depth and worker-test replicas every 2 s, then renders the chart.

    kubectl -n disttaskqueue port-forward svc/api 8080:80 &
    export API_URL=http://localhost:8080
    OUT=docs/loadtest/flood-run.csv DURATION_SEC=540 ./scripts/hpa-loadtest.sh
    python3 scripts/plot-loadtest.py docs/loadtest/flood-run.csv docs/loadtest/flood-run.png

Knobs: DURATION_SEC (default 300), NAMESPACE (default disttaskqueue).
Expect: depth spikes toward 1000, replicas step 1 -> 5 within ~30 s, the
drain accelerates, and replicas return to 1 roughly 5 minutes after the
queue empties (HPA downscale stabilization; KEDA's cooldownPeriod only
applies when scaling from/to zero). A captured run lives in
docs/loadtest/. Requires the KEDA ScaledObjects from §13.

Depth is sampled from the api /metrics gauge, which refreshes every 10 s —
bursts that drain faster than that window won't appear in the chart even
though KEDA (which polls Redis directly) reacts to them.

---

## 15. Runbook — host firewall (hcloud)

The `dtq` Hetzner firewall allows inbound tcp/22 and tcp/80 from anywhere
and tcp/6443 (kube API) only from the home IP. Everything else is denied
by default.

If kubectl suddenly times out on 6443, the home IP changed. Fix:

    hcloud firewall describe dtq          # see current rules
    hcloud firewall delete-rule dtq --direction in --protocol tcp --port 6443 \
      --source-ips <old-ip>/32 --source-ips <old-v6-prefix>/64
    hcloud firewall add-rule dtq --direction in --protocol tcp --port 6443 \
      --source-ips "$(curl -4 -s ifconfig.me)/32"

Note: for IPv6 sources use the delegated /64 prefix, not the host /128 —
home IPv6 privacy addresses rotate daily.

---

## 16. Runbook — metrics shipping + alerts (Grafana Cloud)

Grafana Alloy (helm chart `grafana/alloy`, namespace `monitoring`) scrapes
the api pod's /metrics every 60 s and remote-writes to Grafana Cloud's
hosted Prometheus. Config: `deploy/k8s/alloy-values.yaml`. Credentials:
Secret `monitoring/grafana-cloud`, key `token` (metrics-write scope only —
it cannot query or manage the account).

Install / update:

    helm upgrade --install alloy grafana/alloy -n monitoring \
      --create-namespace -f deploy/k8s/alloy-values.yaml

Health: `kubectl -n monitoring logs -l app.kubernetes.io/name=alloy` —
remote-write auth failures show as repeating `level=error` lines.

Alert rules live in the Grafana Cloud UI (Alerting → Alert rules), not in
the repo:

1. "Gmail sync stale": `time() - max(dtq_last_poll_success_timestamp_seconds) > 1800`,
   pending 5 m. Fires when no successful poll for 30 min — the dead-token
   detector (WAR-STORIES #1).
2. "Dead jobs": `sum(dtq_job_count{status="dead"}) > 0`, pending 10 m.

Token rotation: mint a new metrics-write token in the Cloud portal
(Prometheus tile → Details), update the Secret, restart the alloy pod.

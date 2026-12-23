---
title: "Deployment Guide"
slug: "deployment-guide"
date: 2026-03-23
tags: ["deployment", "kubernetes", "docker", "helm"]
description: "How to deploy BlogFlow: local dev, K8s sidecar, K8s webhook, Docker production."
---
# Deployment Guide

> How to deploy BlogFlow in four patterns: local development, Kubernetes with
> git-sync sidecar, Kubernetes with webhook + go-git, and Docker production.

## Table of Contents

- [Overview](#overview)
- [Pattern 1: Local Development (watch)](#pattern-1-local-development-watch)
- [Pattern 2: Kubernetes — git-sync Sidecar](#pattern-2-kubernetes--git-sync-sidecar)
- [Pattern 3: Kubernetes — Webhook + go-git Pull](#pattern-3-kubernetes--webhook--go-git-pull)
- [Pattern 4: Docker Production (Webhook)](#pattern-4-docker-production-webhook)
- [Client IP resolution](#client-ip-resolution)
- [Health & Readiness Endpoints](#health--readiness-endpoints)
- [Observability](#observability)
- [Helm Chart Installation](#helm-chart-installation)
- [Server timeout rules](#server-timeout-rules)
- [Static asset rules](#static-asset-rules)
- [Authentication Reference](#authentication-reference)
- [Environment Variable Reference](#environment-variable-reference)

---

## Overview

BlogFlow supports three content sync strategies plus an in-process git puller.
Choose a deployment pattern based on your environment and update-latency needs:

| Pattern | Strategy | Trigger | Latency | Replicas | Network requirement |
|---|---|---|---|---|---|
| Local dev | `watch` | fsnotify file events | Instant (< 1 s) | 1 | None |
| K8s sidecar | `sidecar` | git-sync symlink swap | ≤ poll period (default 60 s) | 1+ (**recommended for HA**) | Egress to git remote |
| K8s webhook | `webhook` | GitHub push webhook | Instant on push | 1 | Ingress (webhook) + egress (git clone) |
| K8s webhook + poll | `webhook` | Webhook + `poll_interval` — **not supported yet, see [#381](https://github.com/khaines/blogflow/issues/381)** | Instant on the pod that receives the push only | — | Ingress (webhook) + egress (git clone) |
| Docker prod | `webhook` | GitHub push webhook | Instant on push | 1 | Ingress (webhook) + egress (git clone) |

All patterns share the same binary and container image. Only the `sync.strategy`
config value and surrounding infrastructure differ.

```mermaid
graph TD
    classDef primary fill:#2563eb,stroke:#1e40af,color:#fff
    classDef success fill:#16a34a,stroke:#15803d,color:#fff
    classDef muted fill:#6b7280,stroke:#4b5563,color:#fff

    Start{{Which environment?}}:::muted -->|Local / dev| P1["Pattern 1: watch<br/>(fsnotify)"]:::primary
    Start -->|Kubernetes| K8s{{How many replicas?}}:::muted
    Start -->|Docker / VM| P4["Pattern 4: Docker webhook<br/>(go-git pull)"]:::primary

    K8s -->|"1 replica"| Single{{Inbound webhook<br/>available?}}:::muted
    K8s -->|"2+ replicas (HA)"| P2["✅ Pattern 2: git-sync sidecar<br/>(recommended for HA)"]:::success

    Single -->|"Yes"| P3["Pattern 3: K8s webhook<br/>(instant updates)"]:::primary
    Single -->|"No"| P2
```

---

## Pattern 1: Local Development (watch)

### Architecture

```mermaid
graph LR
    classDef primary fill:#2563eb,stroke:#1e40af,color:#fff
    classDef external fill:#059669,stroke:#047857,color:#fff
    classDef storage fill:#d97706,stroke:#b45309,color:#fff

    Editor["✏️ Editor"]:::external -->|"writes .md"| Content["📁 ./content/"]:::storage
    Content -->|"fsnotify<br/>file events"| BF["⚙️ BlogFlow<br/>(watch mode)"]:::primary
    BF -->|"serves on :8080"| Browser["🌐 Browser"]:::external
```

The `watch` strategy uses [fsnotify](https://github.com/fsnotify/fsnotify) to
recursively monitor content directories. Changes to `.md`, `.html`, `.css`, and
`.yaml` files trigger a debounced content reload (500 ms window). Temporary
files, swap files, and `.git` paths are ignored.

### Option A: docker compose

```bash
# Start with live-reload (volumes mounted read-write, --dev flag)
docker compose -f docker-compose.yml -f docker-compose.dev.yml up
```

This mounts `./examples/content` and `./examples/config` into the container
with read-write access and passes the `--dev` flag for development niceties.
The port is bound to `127.0.0.1:8080` only.

### Option B: make dev

```bash
# Build and run locally (no Docker)
make dev
```

This compiles the binary and runs it with `--dev`. If `./data/content` or
`./data/theme` directories exist, they are passed automatically.

### Config (site.yaml)

```yaml
site:
  title: "My Dev Blog"
  base_url: "http://localhost:8080"

sync:
  strategy: "watch"

cache:
  enabled: false          # disable cache during development
```

### Volume strategy

| Path | Source | Access |
|---|---|---|
| `/data/content` | Bind mount to your local content dir | Read-write |
| `/data/config` | Bind mount to your config dir | Read-write |

No persistent volumes are needed — you are editing files directly on your host.

### Security notes

- The dev compose overlay disables `read_only` on the root filesystem for
  convenience. Do **not** use `docker-compose.dev.yml` in production.
- Port is bound to `127.0.0.1` only in dev mode.

---

## Pattern 2: Kubernetes — git-sync Sidecar

### Architecture

```mermaid
graph LR
    classDef primary fill:#2563eb,stroke:#1e40af,color:#fff
    classDef external fill:#059669,stroke:#047857,color:#fff
    classDef storage fill:#d97706,stroke:#b45309,color:#fff
    classDef muted fill:#6b7280,stroke:#4b5563,color:#fff

    Git["Git Remote<br/>(GitHub)"]:::external -- "HTTPS poll<br/>(every 60 s)" --> GS

    subgraph Pod ["☸ Kubernetes Pod"]
        GS["git-sync<br/>sidecar"]:::external -- "symlink swap" --> Vol[("Shared Volume<br/>/data/content")]:::storage
        Vol -- "fsnotify<br/>detects swap" --> BF["BlogFlow<br/>(sidecar mode)"]:::primary
    end

    BF --> Svc["K8s Service<br/>:8080"]:::muted
```

**How it works:** The [git-sync](https://github.com/kubernetes/git-sync)
sidecar container polls the git remote on a configurable interval (default
60 s). When new commits are found, it clones them into a new directory and
atomically swaps a symlink to point at the new content. BlogFlow's `sidecar`
strategy watches `/data/content` with fsnotify and detects the symlink
Create/Remove/Rename events, then triggers a debounced content reload.

**Why choose this pattern:**
- No inbound webhook needed — ideal for restricted networks or air-gapped clusters
- git-sync is a mature, well-tested Kubernetes-native tool
- BlogFlow never needs git credentials — git-sync handles authentication
- Clean separation of concerns: git-sync manages git, BlogFlow manages content

### Quick Start

Production-ready manifests (Deployment, Service, ConfigMap, Namespace) are in
[`examples/k8s/sidecar/`](../examples/k8s/sidecar/). Deploy with Kustomize:

```bash
kubectl apply -k examples/k8s/sidecar/
```

> **Tip:** Edit the `--repo` arg in `deployment.yaml` and create a
> `blogflow-git-credentials` Secret before applying. See the manifests for
> full details.

### Key Sidecar Excerpt

The critical piece is the git-sync sidecar container definition (see
[`examples/k8s/sidecar/deployment.yaml`](../examples/k8s/sidecar/deployment.yaml)
for the full Deployment):

```yaml
        # --- git-sync sidecar container ---
        - name: git-sync
          image: registry.k8s.io/git-sync/git-sync:v4.4.0
          args:
            - --repo=https://github.com/your-org/blog-content.git
            - --ref=main
            - --root=/data/content
            - --period=60s
            - --link=current
          env:
            - name: GITSYNC_USERNAME
              value: "x-access-token"
            - name: GITSYNC_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: blogflow-git-credentials
                  key: token
          securityContext:
            runAsUser: 65532
            runAsNonRoot: true
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities:
              drop: ["ALL"]
```

### Config (site.yaml)

```yaml
site:
  title: "My Blog"
  base_url: "https://blog.example.com"

server:
  tls_terminated: true        # behind ingress TLS termination
  hsts_max_age: 63072000

sync:
  strategy: "sidecar"

cache:
  enabled: true
  ttl: "1h"
```

Deploy this as a ConfigMap:

```bash
kubectl create configmap blogflow-config \
  --from-file=site.yaml=site.yaml \
  -n blogflow
```

### Volume strategy

| Volume | Type | Writer | Reader | Purpose |
|---|---|---|---|---|
| `content` | `emptyDir` | git-sync | BlogFlow (read-only mount) | Shared content via symlink swap |
| `config` | `ConfigMap` | — | BlogFlow | `site.yaml` configuration |
| `cache` | `emptyDir` | BlogFlow | BlogFlow | Rendered page cache (ephemeral) |
| `tmp` | `emptyDir` (Memory) | BlogFlow | BlogFlow | Go temp files in RAM |
| `tmp-gitsync` | `emptyDir` (Memory) | git-sync | git-sync | git-sync temp files in RAM |

The content volume is an `emptyDir` shared between both containers. git-sync
writes to it; BlogFlow mounts it as `readOnly: true`. Using `emptyDir` instead
of a PVC is intentional — git-sync fully repopulates it on startup, so there is
nothing to persist across pod restarts.

### Authentication setup

git-sync handles all git authentication. BlogFlow itself needs no git
credentials in this pattern.

**Option A: Personal Access Token (PAT) or GitHub App token**

```bash
kubectl create secret generic blogflow-git-credentials \
  --from-literal=token=ghp_YourTokenHere \
  -n blogflow
```

The Deployment YAML above references this secret via `GITSYNC_PASSWORD`.

**Option B: SSH key**

```bash
kubectl create secret generic blogflow-git-ssh \
  --from-file=ssh-key=/path/to/deploy_key \
  --from-file=known_hosts=/path/to/known_hosts \
  -n blogflow
```

Update the git-sync container to use SSH:

```yaml
args:
  - --repo=git@github.com:your-org/blog-content.git
  - --ref=main
  - --root=/data/content
  - --period=60s
  - --ssh-key-file=/etc/git-secret/ssh-key
  - --ssh-known-hosts-file=/etc/git-secret/known_hosts
volumeMounts:
  - name: git-ssh
    mountPath: /etc/git-secret
    readOnly: true

# Add to volumes:
- name: git-ssh
  secret:
    secretName: blogflow-git-ssh
    defaultMode: 0400
```

### Security notes

- Both containers run as UID 65532 (nonroot) with all capabilities dropped.
- Root filesystem is read-only; only explicit `emptyDir` volumes are writable.
- No inbound webhook endpoint is needed — no ingress path to protect.
- Network policy: allow egress TCP 443 (git HTTPS) and UDP/TCP 53 (DNS) only.
- See [Container Security Guide](engineering/container-security.md) for the
  full security context reference.

---

## Pattern 3: Kubernetes — Webhook + go-git Pull

### Architecture

```mermaid
graph LR
    classDef primary fill:#2563eb,stroke:#1e40af,color:#fff
    classDef external fill:#059669,stroke:#047857,color:#fff
    classDef storage fill:#d97706,stroke:#b45309,color:#fff
    classDef muted fill:#6b7280,stroke:#4b5563,color:#fff

    Dev["Developer<br/>git push"]:::external -->|"push event"| GH["GitHub<br/>Webhooks"]:::external
    GH -->|"POST /api/webhook"| BF

    subgraph K8s ["☸ Kubernetes"]
        BF["BlogFlow<br/>(webhook mode)"]:::primary -->|"go-git<br/>clone/pull"| Vol[("Content Volume<br/>/data/content")]:::storage
        Vol -->|"re-scan<br/>& reload"| BF
    end

    BF -->|":8080"| Ingress["Ingress"]:::muted
```

**How it works:** GitHub sends a push webhook to BlogFlow's `/api/webhook`
endpoint. BlogFlow validates the HMAC-SHA256 signature, checks the branch
filter, answers `200` — and *then* uses [go-git](https://github.com/go-git/go-git)
to clone (first time) or pull (subsequent) the content repository to a
read-write volume and rescans it.

The delivery is acknowledged **before** the pull runs. That is what keeps a
slow or unreachable remote from turning a push into a failed delivery, but it
means a `200` in GitHub's delivery log says the delivery was *accepted*, not
that the content is live. Read the `webhook sync:` log line or
`blogflow_sync_pull_total` to find out what happened to the pull.

Deliveries that arrive while a pull is running are folded into one more pull,
and pull starts are at least **10 seconds** apart, so a push can take up to 10
seconds longer to appear than GitHub's timestamp suggests.

```mermaid
sequenceDiagram
    participant Dev as Developer
    participant GH as GitHub
    participant BF as BlogFlow
    participant Repo as Git Remote

    Dev->>GH: git push (main)
    GH->>BF: POST /api/webhook<br/>(X-Hub-Signature-256)
    BF->>BF: Validate HMAC-SHA256
    BF->>BF: Check event & branch filters, budgets
    BF-->>GH: 200 OK (accepted, sync queued)
    Note over BF,Repo: Asynchronous: one worker goroutine
    BF->>Repo: go-git pull (or clone)
    Repo-->>BF: Content
    BF->>BF: Re-scan & reload content
    BF->>BF: Log "webhook sync:" + count blogflow_sync_pull_total
```

**Why choose this pattern:**
- Instant updates — no polling delay
- Single container — simpler than the sidecar pattern
- BlogFlow manages git directly via go-git (shallow clone, single-branch)

**Trade-offs:**
- A push can take up to 10 s longer to appear (minimum gap between pull starts)
- Requires inbound webhook access (Ingress must expose `/api/webhook`)
- Requires egress to git remote (HTTPS or SSH)
- BlogFlow needs git credentials (unlike the sidecar pattern)

### Quick Start

Production-ready manifests (Deployment, Service, Ingress, Secret, ConfigMap,
Namespace) are in [`examples/k8s/webhook/`](../examples/k8s/webhook/). Deploy
with Kustomize:

```bash
kubectl apply -k examples/k8s/webhook/
```

> **Tip:** Set `sync.repo` and `sync.branch` in `configmap.yaml` (the Deployment
> passes `--content=/data/content` so the pulled checkout is the layer that is
> served), create secrets (see [Secrets](#secrets) below), and update the Ingress
> host before applying.

### Key Webhook Excerpt

The webhook pattern uses a single container with environment-injected secrets
(see [`examples/k8s/webhook/deployment.yaml`](../examples/k8s/webhook/deployment.yaml)
for the full Deployment):

```yaml
          env:
            - name: BLOGFLOW_SYNC_STRATEGY
              value: "webhook"
            - name: BLOGFLOW_WEBHOOK_SECRET
              valueFrom:
                secretKeyRef:
                  name: blogflow-webhook-secret
                  key: webhook-secret
            - name: BLOGFLOW_GIT_TOKEN
              valueFrom:
                secretKeyRef:
                  name: blogflow-secrets
                  key: git-token

          # --content must name the content volume: it is what makes the pulled
          # checkout a layer of the overlay that is served. Without it BlogFlow
          # logs an ERROR at startup and neither webhook nor poll sync pulls.
          # --config must name the config volume: without it BlogFlow reads only
          # the embedded defaults (sync.strategy: watch), so the webhook route is
          # never registered and the mounted site.yaml is ignored.
          args:
            - --content=/data/content
            - --config=/data/config

          volumeMounts:
            - name: content
              mountPath: /data/content       # read-write — go-git pulls here
            - name: config
              mountPath: /data/config
              readOnly: true
```

### Secrets

```bash
# Generate a strong webhook secret (min 32 characters)
WEBHOOK_SECRET=$(openssl rand -hex 32)

kubectl create secret generic blogflow-secrets \
  --from-literal=webhook-secret="$WEBHOOK_SECRET" \
  --from-literal=git-token=ghp_YourTokenHere \
  -n blogflow
```

### Config (site.yaml)

```yaml
site:
  title: "My Blog"
  base_url: "https://blog.example.com"

server:
  tls_terminated: true
  hsts_max_age: 63072000
  # Your ingress controller's pod addresses, so allowed_ips and per-IP
  # webhook budgets see the real client (see Client IP resolution). If this
  # has to be a pod range, pair it with the NetworkPolicy below so only the
  # ingress controller can reach BlogFlow; otherwise any pod could set
  # X-Forwarded-For.
  # trusted_proxy_cidrs:
  #   - 10.244.0.0/16

sync:
  strategy: "webhook"
  # repo and branch are restart-scoped: a runtime config reload applies them to
  # the handlers but not to the pull target, and logs a WARN that says so.
  # repo: "https://github.com/your-org/your-content.git"
  # branch: "main"
  webhook:
    path: "/api/webhook"
    branch_filter: "main"
    allowed_events:
      - push
    rate_limit: 10            # per client IP per minute: N rejected + N verified deliveries

cache:
  enabled: true
  ttl: "5m"                   # lower TTL to reduce stale window after deploys
```

### GitHub Webhook Setup

1. Go to your **content repository** → Settings → Webhooks → Add webhook.
2. Set **Payload URL** to `https://blog.example.com/api/webhook`.
3. Set **Content type** to `application/json`.
4. Set **Secret** to the same value as `BLOGFLOW_WEBHOOK_SECRET`.
5. Under **Which events?**, select **Just the push event**.
6. Save.

Alternatively, use the GitHub Actions workflow from
[Content Deploy Setup](content-deploy-setup.md) for a CI-driven webhook that
computes the HMAC signature via a GitHub Actions secret.

**Verifying the webhook:**

```bash
# Send a test payload (use printf to avoid trailing-newline mismatch with HMAC)
BODY='{"ref":"refs/heads/main"}'
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$WEBHOOK_SECRET" | cut -d' ' -f2)
curl -s -X POST \
  -H "Content-Type: application/json" \
  -H "X-Hub-Signature-256: sha256=$SIG" \
  -d "$BODY" \
  https://blog.example.com/api/webhook
```

A `200` means the delivery was **accepted**, not that the content is live. The
pull runs afterwards, on BlogFlow's worker. Confirm it landed with the
`webhook sync: content updated` log line, or with
`blogflow_sync_pull_total{trigger="webhook",outcome="changed"}`.

### Webhook status codes

| Response | Meaning |
|---|---|
| `200 ok` | Accepted; the pull and rescan are queued. Check `webhook sync:` logs or `blogflow_sync_pull_total` for the outcome |
| `202 <ref> (no action)` | Signature verified but the push was to another branch (see `branch_filter`) |
| `400` | The body could not be read, or the payload is not valid JSON (so the branch filter cannot be evaluated) |
| `401` / `403` | Missing or invalid signature, source IP not in `allowed_ips`, or event type not allowed |
| `405` | A method other than `POST` reached the webhook path (the router normally answers this first) |
| `413` | Body larger than `max_body_size` |
| `429` | Per-client-IP budget exhausted (rejected or verified budget; the `outcome` label says which) |
| `500 reload failed` | Only reachable when **no puller is wired** (no `sync.repo`, or `--content` unset); the synchronous rescan failed. With a puller wired the rescan failure is reported in the logs and in `blogflow_sync_pull_total{outcome="reload_failed"}`, never as a 5xx |

### Volume strategy

| Volume | Type | Access | Purpose |
|---|---|---|---|
| `content` | PVC (`ReadWriteOnce`) | Read-write | go-git clone/pull target |
| `config` | `ConfigMap` | Read-only | `site.yaml` |
| `cache` | `emptyDir` | Read-write | Rendered page cache |
| `tmp` | `emptyDir` (Memory) | Read-write | Temp files in RAM |

The content volume uses a PVC (not `emptyDir`) so that cloned content survives
pod restarts. On startup, go-git detects the existing `.git` directory and
pulls instead of re-cloning.

A failed pull never takes the site's content offline: the checkout keeps
serving templates, static files and media **until the next successful sync — in
webhook mode, the next delivery**. A failed webhook sync is **not retried
automatically**: push again, re-run the Deploy Content workflow, or use
**Redeliver** in GitHub's webhook settings. GitHub's delivery log shows success
even when the pull failed, because the delivery was accepted before the pull ran;
check the `webhook sync:` log lines or
`blogflow_sync_pull_total{outcome="pull_failed"}` instead. The configured
`sync.repo` URL is always the source of content, so a repository that moves or
is renamed is adopted on the next fetch. Credentials saved in `.git/config` by
an older clone are not sent to a different URL: set `BLOGFLOW_GIT_TOKEN` or an
SSH key for the new remote. If a sync still does not converge (for example the
new remote has an unrelated history that the configured `sync.branch` cannot
resolve), fall back to the manual step below.

Sync failures are classified exactly once. An automatic re-clone runs only for
local repository state that a fresh clone actually repairs:

* a `.git` directory that cannot be opened, or a `HEAD` that cannot be read;
* a local repository that has lost its remote configuration (`.git/config`);
* local refs or objects that the fetch itself cannot read.

Everything else is reported and left alone: transport, DNS and authentication
failures, a remote that is down, a `sync.branch` that does not exist on the
remote (the error text says "check `sync.branch`"), and any failure after the
fetch (a worktree or reset error). Those leave the checkout serving its current
content, which means content deleted upstream keeps being served until a sync
succeeds. A **corrupt or missing object store is not repaired by a re-clone**:
the next successful fetch re-downloads the objects and the worktree is hard-reset
from the remote.

The replacement checkout is built in a staging directory inside the content
volume and swapped in per top-level name. The previous checkout stays in place
until the new `.git` is installed, which is the commit point of the swap, so the
window in which a served name is briefly absent is two adjacent local renames
rather than the whole swap. Only one process may pull into a content volume:
replicas must never share a read-write content volume, and every sync path
(including the webhook) goes through the same serialised pull.

**Size the content volume for two checkouts.** A re-clone stores the new
checkout beside the old one before swapping, so the volume needs at least twice
the clone size:

* **PVC** — size the claim that backs the content volume to at least 2× the
  clone. If you supply your own claim (`persistence.content.existingClaim`),
  resize it before upgrading; expanding a bound claim requires
  `allowVolumeExpansion` on the StorageClass. Without the headroom a re-clone
  fails with `ENOSPC` while staging: the checkout is kept and still served, but
  it stays stale and the full clone is retried on every sync (the log carries a
  "no space left on the content volume" warning).
* **`emptyDir` (the chart default when `persistence.content.enabled` is false)** —
  the doubling is charged to node ephemeral storage, which has no separate
  knob in that shape. Set `resources.requests.ephemeral-storage` to at least 2×
  the clone so the scheduler accounts for it, and enable the content PVC for
  repos above a few hundred MiB. Do not use an `emptyDir` `sizeLimit`: going
  over it evicts the pod, possibly in the middle of a swap.

One residual to know about: a swap that fails and is rolled back returns an
error, so no content reload runs for it. A page that was cached as "missing"
during that window keeps resolving to the embedded defaults until the next sync
that changes content, or a restart. Restarting the pod is the quickest fix.

#### Recovering from an interrupted re-clone

`<content>/.blogflow-reclone-*` is a staged clone; `<content>/.blogflow-old-*` is
the previous checkout parked for the swap. Both are in the reserved namespace:
the overlay refuses and hides every path under `.blogflow-`, so neither is ever
scanned or served.

The engine marks its own scaffolding. Before the first rename a swap writes a
record into the staged clone's `.git` (`blogflow-swap`) naming the holding
directory, the staging directory and the names the swap adds; the record commits
with the checkout, because the new `.git` is installed last. The next sync uses
it to finish an interrupted swap: with the record in a staging `.git` the swap did
not commit, so the parked checkout is restored and only the names the record
lists as new are removed; with the record in the live `.git` the swap committed,
so only the named directories are removed. On a committed swap the record is
dropped only after its directories are gone, so a cleanup that fails is retried
on the next sync; on a restore it is dropped once the parked checkout is back,
and the leftovers are removed on the next sync. Each removal is logged at Info
and a restore at Warn.

Directories the engine did not create are left alone. A record can only be
written inside a real `.git`, which a content repository cannot commit, so a
repo-tracked `.blogflow-*` path is never treated as scaffolding: it is not
deleted, not restored from, and not counted, and it is never served either. The
engine logs one warning per process ("content repo commits reserved paths") and
carries on syncing. A warning that names a `.blogflow-*` directory the content
repo does **not** contain is leftover engine state from a crash inside a removal:
it is never served, and the procedure below reclaims it at a convenient time.

This recovery covers a **process crash only**. The record file is fsynced; the
renames and directory entries are not.

**Never delete scaffolding directories by hand.** The engine recovers by itself on
the next sync, restart included. If sync stops with a refusal error, use the one
procedure that is safe in every state:

1. Copy the whole content directory aside (on a PVC; an `emptyDir` is discarded
   with the pod — see the steps per deployment shape below).
2. Delete the content directory.
3. Restart, and let BlogFlow clone it fresh. The remote must be reachable; until
   it is, the site serves the embedded defaults and the copy you set aside is the
   fallback.
4. Once the fresh clone is serving correctly, delete the copy you set aside. It
   can hold content removed upstream — for example under a takedown — and git
   objects for it, so treat it as you would any backup of that content.

| Symptom | Meaning | Action |
|---|---|---|
| `ls -a <content>/` shows `.blogflow-old-*` or `.blogflow-reclone-*` | The swap did not finish, or its cleanup was interrupted | Nothing: the next sync finishes it. Do not delete it by hand; use the procedure above only if sync actually stops |
| Sync stops with `invalid swap record` | The `blogflow-swap` record is damaged (truncated, bad magic, or names outside the checkout) | The engine refuses to guess and touches nothing. Use the procedure above |
| Sync stops with `holds N swap records` | More than one record exists (two interrupted re-clones, or manual interference) | Use the procedure above |
| A warning names a `.blogflow-*` directory that is not in the content repo | Leftover engine state from a crash inside a removal | Never served. The procedure above reclaims it when convenient; nothing is wrong with the running site |
| `.blogflow-*` directories keep coming back | Re-clone fails repeatedly (remote down, auth, `ENOSPC`) | Fix the underlying sync failure; check the `gitops.reclone` span and the log lines named above |
| The repo itself contains `.blogflow-*` paths | Content repos must not commit reserved paths; they are hidden and left alone, and the sync continues | Remove them upstream if they are unexpected. Nothing is served from them |
| Sync errors mention `check sync.branch` | The configured branch is not in the fetched repository | Correct `sync.branch`, then let the next sync pull; no volume work needed |
| Auth failures after changing `sync.repo` | Credentials stored only in `.git/config` are not forwarded to the new URL (the "sync.repo no longer matches" warning says so) | Configure `BLOGFLOW_GIT_TOKEN` or an SSH key for the new remote; deleting the content directory is the last resort |
| Webhook pod shows no new content after a push | Either the pull failed (the delivery was still acked) or `--content` is unset so pulled content is not served | Check the `webhook sync:` log lines and `blogflow_sync_pull_total{trigger="webhook"}`; if the log says `--content is not set`, add `--content` to the args |
| Poll deployment never picks up changes | `--content` is unset, so the poll strategy logs an ERROR and does not pull at all (the checkout would land outside the served overlay) | Add `--content` to the container args; the startup log says which arm was taken |
| A hot config reload changed `sync.repo` or `sync.branch` and nothing moved | Both fields are restart-scoped: the pull target is captured at startup, and the reload logs `sync.repo change ignored until restart` | Restart the pod to apply the new target |

Steps for that procedure, per shipped deployment shape (the BlogFlow image has no
shell):

* `emptyDir`: the volume is discarded with the pod, so there is nothing to put a
  copy back into. Make sure the remote is reachable, then delete the pod; the next
  pod starts with an empty volume and clones fresh. The image has no shell and no
  `tar`, so `kubectl cp` from the BlogFlow container does not work.

* PVC, in this order:

  1. Scale the BlogFlow Deployment to 0 and wait for the pod to terminate before
     touching the claim. The claim is `ReadWriteOnce`, so a second pod would
     otherwise get stuck on Multi-Attach, or race a running sync.
  2. Mount the claim in a temporary helper pod. Its image must have a shell and
     `tar`, and it must run as the same uid/fsGroup (65532).
  3. Copy the data out.
  4. Delete the **contents** of the content directory, including dot entries. The
     directory itself is the mount root and cannot be removed.
  5. Delete the helper pod.
  6. Scale the Deployment back up. BlogFlow clones fresh.

Deleting the content directory removes the parked working-tree copy of content
that must no longer be served, **not** the content itself: removed files can
still exist as git objects in the old `.git` (never served, since the overlay
refuses `.git`) and in any volume snapshot or backup taken while it existed. For
a true erasure, rewrite history upstream, then use this procedure so the next
sync does a fresh clone from the rewritten history, and handle snapshots and
backups separately.

Manual switch of remote or branch follows the same procedure: copy the content
directory aside, delete it, and let the next sync clone from the corrected
`sync.repo` or `sync.branch`.

### Authentication setup

BlogFlow's go-git puller needs credentials to access private content repos.
Credentials are loaded from environment variables at startup.

**Option A: Personal Access Token (PAT) or GitHub App installation token**

```bash
# Set via environment variable
BLOGFLOW_GIT_TOKEN=ghp_YourTokenHere
```

go-git uses this as `x-access-token` basic auth (GitHub convention).

> **Repo URL transport:** use `https://`, `ssh://` or `user@host:path`.
> BlogFlow refuses `http://`, `git://`, `file://` and local paths at startup
> unless a development opt-in is set, and never sends a git token over an
> unencrypted connection. See
> [Repository URL rules](#repository-url-rules).
>
> **Credentials in the repo URL:** prefer `BLOGFLOW_GIT_TOKEN` over
> embedding credentials in `BLOGFLOW_SYNC_REPO`
> (`https://user:token@host/...`). If you do embed them, BlogFlow moves them
> out of the URL and into HTTP basic auth, so they never appear in errors,
> logs, traces or `.git/config`. The URL shown in a log line, span or error is
> redacted fail-closed: userinfo, query and fragment are removed, and a
> repository URL BlogFlow cannot prove safe (an scp-style remote carrying a
> password, or an unusual local path containing `@`) is shown as
> `[unparseable URL redacted]`. That redaction is display-only — it never
> changes what is fetched — so over-redacting an odd path costs readability,
> not correctness. When `BLOGFLOW_GIT_TOKEN` or an SSH key is
> also configured, that explicit auth wins and the URL credentials are
> ignored; a warning is logged once. Clones made by older versions (or by
> another process) may have the credential saved in `.git/config`:
>
> - If `BLOGFLOW_GIT_TOKEN`, an SSH key or URL credentials are configured,
>   it is removed on the next pull. If `.git/config` is not writable (for
>   example a read-only volume), a WARN line is logged once and sync
>   continues; remove the credential by hand.
> - If nothing else is configured and both the saved and the configured URL are
>   `https://`, the saved credential is the only one BlogFlow has, so it is left
>   in place and a WARN line is logged once. Set `BLOGFLOW_GIT_TOKEN` so it can
>   be removed.
> - If either URL is `http://` or `git://`, the saved credential is never used.
>   BlogFlow fetches from the configured URL without it and logs a WARN line.
>   Where `.git/config` is writable, a saved `http://` or `git://` URL is replaced
>   with the configured one, unless that is also `http://` or `git://`; in that
>   case a credential saved in an `http://` URL is removed. If a credential was
>   saved in an `http://` URL, replace it, because it may have been sent
>   unencrypted, and follow the order in
>   [Repository URL rules](#repository-url-rules). If the server needs a login,
>   sync fails and the site keeps its current content. Use an `https://` URL with
>   `BLOGFLOW_GIT_TOKEN`, or an `ssh://` URL with `BLOGFLOW_GIT_SSH_KEY`.

**Option B: SSH deploy key**

```bash
# Set via environment variable
BLOGFLOW_GIT_SSH_KEY=/etc/blogflow/ssh/deploy_key
```

Mount the key as a Kubernetes Secret:

```yaml
env:
  - name: BLOGFLOW_GIT_SSH_KEY
    value: /etc/blogflow/ssh/deploy_key
volumeMounts:
  - name: git-ssh
    mountPath: /etc/blogflow/ssh
    readOnly: true

# Add to volumes:
volumes:
  - name: git-ssh
    secret:
      secretName: blogflow-git-ssh
      defaultMode: 0400   # required: key must be 0600 or 0400
```

> **SSH key permissions:** BlogFlow validates that the SSH key file has
> permissions `0600` or `0400`. Keys with group/other access are rejected.

**Option C: No auth (public repos)**

If your content repository is public, no credentials are needed. BlogFlow
defaults to `AuthNone`.

### Security notes

- The webhook endpoint validates HMAC-SHA256 signatures on every request.
  Requests with a missing or malformed `X-Hub-Signature-256` header are
  rejected before the body is read. Requests with an invalid signature are
  rejected after it is read.
- Branch filtering prevents non-target branches from triggering reloads.
- `rate_limit` (default 10) sets two separate per-client-IP budgets per
  minute:
  - **Rejections** — source IPs outside `allowed_ips`, missing or invalid
    signatures, oversized bodies and body read errors. Within the budget
    they get 403/401/413/400 and a WARN log line. Past it they get 429
    without the WARN line. This caps the extra log lines per source IP; the
    access log still records every request, and traffic spread over many
    source IPs gets up to `rate_limit` WARN lines from each.
  - **Verified deliveries** — correctly signed deliveries that pass the
    event and branch filters (the ones that would reload content). Past
    this budget they get 429. Pushes to other branches and filtered events
    do not use it up. A 429 here means that push was not applied; content
    catches up on the next accepted push, so alert on
    `verified_budget_exceeded` and raise `rate_limit` if it fires.

  Because the budgets are separate, unsigned traffic from the same IP as
  GitHub (for example every caller behind an ingress when
  `trusted_proxy_cidrs` is not set) cannot block real deliveries.
- Every POST to the webhook path is counted in
  `blogflow_webhook_requests_total{outcome=...}` (`ok`,
  `forbidden_ip`, `missing_signature`,
  `invalid_signature`, `body_too_large`, `body_read_error`,
  `failure_budget_exceeded`, `verified_budget_exceeded`, `event_rejected`,
  `invalid_payload`, `branch_skipped`, `reload_failed`).
  `ok` means the delivery was accepted, not that the pull succeeded — the pull
  outcome is in `blogflow_sync_pull_total`. `reload_failed` only fires when no
  puller is wired (no `sync.repo`, or `--content` unset), because otherwise the
  rescan runs on the worker and reports there.
  Alert on `failure_budget_exceeded` to see sustained forgery attempts that
  are no longer logged. Once a source is over its budget, its rejections
  (including `forbidden_ip`) are counted as `failure_budget_exceeded`
  instead, so `forbidden_ip` stops rising while that source floods.
- **Deliveries are not replay-protected.** The signature covers the body only:
  there is no `X-GitHub-Delivery` deduplication and no timestamp window, so
  someone holding one captured signed body can replay it and cause fetches.
  What bounds that today is the 10 s minimum gap between pull starts and the
  verified-delivery budget, which is per client IP. Replay protection is
  tracked in [#320](https://github.com/khaines/blogflow/issues/320) and
  [#366](https://github.com/khaines/blogflow/pull/366). Do not describe the
  webhook path as replay-proof.
- Request body size is capped at 1 MB by default.
- Behind a reverse proxy, set `server.trusted_proxy_cidrs` so per-IP
  budgets and `allowed_ips` see the real client address (see
  [Client IP resolution](#client-ip-resolution)).
- The webhook secret must be set via `BLOGFLOW_WEBHOOK_SECRET` environment
  variable — never in `site.yaml` (BlogFlow rejects YAML containing secrets).
- Consider restricting webhook ingress to [GitHub's webhook IP
  ranges](https://api.github.com/meta) via NetworkPolicy or ingress annotations.
- Apply a NetworkPolicy restricting ingress to TCP 8080 from the ingress
  controller and egress to DNS (UDP/TCP 53) and HTTPS (TCP 443) to git remotes.
  See the [Container Security Guide](engineering/container-security.md#network-policy)
  for a ready-to-use NetworkPolicy manifest.

### High Availability (Multi-Replica Deployments)

#### Decision matrix

| Replicas | Recommended strategy | Update latency | Content staleness | Complexity |
|----------|---------------------|----------------|-------------------|------------|
| 1 | **Webhook** | Instant | None | Low — single container, no sidecar |
| 2+ | **Sidecar** ✅ | ≤ `--period` (default 60 s) | None — all pods converge | Low — git-sync is battle-tested |
| 2+ (sidecar not possible) | Webhook + `poll_interval` — **not supported yet, see [#381](https://github.com/khaines/blogflow/issues/381)** | Instant on the receiving pod only | Indefinite for N−1 pods | Low, but the other replicas never converge |

#### ⚠️ What does NOT work

> **Do NOT use webhook alone with multiple replicas.** A GitHub webhook POST
> reaches exactly one pod (whichever the Service selects). The remaining
> replicas never receive the event and will serve stale content **indefinitely**
> — until a pod restart or another webhook happens to land on them.

```mermaid
graph LR
    classDef external fill:#059669,stroke:#047857,color:#fff
    classDef success fill:#16a34a,stroke:#15803d,color:#fff
    classDef danger fill:#dc2626,stroke:#991b1b,color:#fff
    classDef muted fill:#6b7280,stroke:#4b5563,color:#fff

    Dev["Developer<br/>git push"]:::external -->|"push event"| GH["GitHub"]:::external
    GH -->|"POST /api/webhook"| Svc["K8s Service"]:::muted
    Svc -->|"routed to one pod"| Pod1["Pod 1 ✅<br/>(instant update)"]:::success

    Pod2["Pod 2 ❌<br/>(stale indefinitely)"]:::danger -.->|"never receives webhook"| Pod2
    Pod3["Pod 3 ❌<br/>(stale indefinitely)"]:::danger -.->|"never receives webhook"| Pod3
```

---

#### ✅ Recommended: Sidecar for multi-replica HA

The [sidecar pattern](#pattern-2-kubernetes--git-sync-sidecar) is **the
recommended strategy** for multi-replica deployments:

- **Every pod** runs its own git-sync sidecar that independently polls the git
  remote — no webhook routing concerns.
- **All replicas converge** within the git-sync `--period` (typically 60 s).
- **No shared storage** — each pod uses its own `emptyDir` volume.
- **No inbound endpoint** required — only outbound HTTPS to the git remote.
- **Self-healing** — pod restarts automatically get a fresh clone on startup.

```mermaid
graph LR
    classDef primary fill:#2563eb,stroke:#1e40af,color:#fff
    classDef external fill:#059669,stroke:#047857,color:#fff
    classDef muted fill:#6b7280,stroke:#4b5563,color:#fff

    Git["Git Remote"]:::external -- "poll every 60s" --> GS1["git-sync"]:::external
    Git -- "poll every 60s" --> GS2["git-sync"]:::external
    Git -- "poll every 60s" --> GS3["git-sync"]:::external

    subgraph Pod1 ["Pod 1"]
        GS1 --> BF1["BlogFlow"]:::primary
    end
    subgraph Pod2 ["Pod 2"]
        GS2 --> BF2["BlogFlow"]:::primary
    end
    subgraph Pod3 ["Pod 3"]
        GS3 --> BF3["BlogFlow"]:::primary
    end

    BF1 & BF2 & BF3 --> Svc["K8s Service<br/>:8080"]:::muted
```

No additional configuration is needed beyond the standard
[sidecar deployment](#pattern-2-kubernetes--git-sync-sidecar). Set
`replicas: N` in your Deployment and each pod independently stays current.

---

#### Webhook is best for single-replica deployments

For **single-replica** deployments, webhook is the best choice:

- **Instant updates** — content reloads the moment GitHub pushes, with zero
  polling delay.
- **Simpler** — no sidecar container needed; BlogFlow handles git directly.
- The single-replica problem (only one pod gets the webhook) does not apply.

See the [webhook pattern above](#pattern-3-kubernetes--webhook--go-git-pull)
for full setup instructions.

---

#### Webhook + poll is not supported yet

Earlier versions of this guide described "webhook + `poll_interval`" as a way
to keep N−1 replicas converging. **That topology does not exist.**
`gitops.NewStrategy` builds exactly one strategy from `sync.strategy`, so with
`strategy: webhook` the poller is never wired and `poll_interval` is ignored —
the process now logs a WARN at startup that says so. Tracking issue:
[#381](https://github.com/khaines/blogflow/issues/381).

What that means in practice: **with `strategy: webhook` and `replicas > 1`,
only the pod that receives the delivery pulls.** The other replicas keep
serving whatever they last pulled, indefinitely.

What a multi-replica operator should do instead:

- **Use the sidecar strategy** (recommended). Every pod runs git-sync and
  converges within `--period`, independent of which pod got the event.
- **Or stay at `replicas: 1`** with the webhook strategy. One pod, one puller,
  instant updates — see the "What does NOT work" note above.
- **Or fan out the delivery yourself:** a CI step or CronJob can curl each
  pod's webhook endpoint individually (pod IPs, or a headless Service), so every
  replica receives its own accepted delivery and each pulls on its own worker.
  This works today and costs operational complexity.

Do not rely on `poll_interval` alongside `strategy: webhook`; it is inert.

---

#### Kubernetes considerations for multi-replica deployments

- **Egress** — Each pod needs egress to the git remote. Ensure your
  NetworkPolicy allows HTTPS (TCP 443) outbound.
- **Auth** — Pass git credentials via `BLOGFLOW_GIT_TOKEN` environment variable
  sourced from a Kubernetes Secret.
- **Storage** — For webhook multi-replica, use a StatefulSet so each replica
  gets its own PVC, or switch to `emptyDir` volumes (content is re-cloned on
  restart). The sidecar pattern already uses `emptyDir` by default.
- **Readiness probes** — Use the `/readyz` endpoint so traffic is not routed
  to pods that haven't completed their initial content load. The probe returns
  `200 OK` when ready and `503 Service Unavailable` during startup. Use
  `/readyz?strict=true` only where the pod pulls for itself (poll or sidecar);
  a single-replica webhook pod must stay on plain `/readyz`, because a pod that
  is removed from the Service can never receive the delivery that would fill it.

---

## Pattern 4: Docker Production (Webhook)

### Architecture

```mermaid
graph LR
    classDef primary fill:#2563eb,stroke:#1e40af,color:#fff
    classDef external fill:#059669,stroke:#047857,color:#fff
    classDef storage fill:#d97706,stroke:#b45309,color:#fff
    classDef muted fill:#6b7280,stroke:#4b5563,color:#fff

    Dev["Developer<br/>git push"]:::external -->|"push event"| GH["GitHub<br/>Webhooks"]:::external
    GH -->|"POST /api/webhook"| BF

    subgraph Docker ["🐳 Docker Host"]
        BF["BlogFlow<br/>(Docker)"]:::primary -->|"go-git pull"| Vol[("Named Volume<br/>blogflow-content")]:::storage
        Vol -->|"re-scan<br/>& reload"| BF
    end

    BF -->|":8080"| Proxy["Reverse Proxy<br/>(TLS)"]:::muted
```

This is the same webhook + go-git pull pattern as Pattern 3, but deployed with
docker compose instead of Kubernetes.

### docker-compose.yml

```yaml
services:
  blogflow:
    image: ghcr.io/your-org/blogflow:latest   # pin by digest in production
    command: ["serve", "--content", "/data/content", "--config", "/data/config"]
    ports:
      - "8080:8080"
    volumes:
      - blogflow-content:/data/content        # persistent R/W volume for go-git
      - ./config:/data/config:ro              # site.yaml
    environment:
      - BLOGFLOW_SYNC_STRATEGY=webhook
      - BLOGFLOW_WEBHOOK_SECRET=${BLOGFLOW_WEBHOOK_SECRET}
      - BLOGFLOW_GIT_TOKEN=${BLOGFLOW_GIT_TOKEN}
      - BLOGFLOW_SERVER_PORT=8080
    restart: unless-stopped
    read_only: true
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
    tmpfs:
      - /tmp:rw,noexec,nosuid,size=64m
      - /data/cache:rw,noexec,nosuid,size=128m
    deploy:
      resources:
        limits:
          memory: 256M
          cpus: "1.0"
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"

volumes:
  blogflow-content:               # named volume persists across restarts
```

### Config (site.yaml)

Place this in `./config/site.yaml` on the Docker host:

```yaml
site:
  title: "My Blog"
  base_url: "https://blog.example.com"

server:
  tls_terminated: true
  hsts_max_age: 63072000
  # Only the reverse proxy's own address (see Reverse proxy below), so
  # allowed_ips and per-IP webhook budgets see the real client. Do not trust
  # a whole Docker range: see Client IP resolution.
  trusted_proxy_cidrs:
    - 172.30.0.10/32

sync:
  strategy: "webhook"
  webhook:
    path: "/api/webhook"
    branch_filter: "main"
    allowed_events:
      - push
    rate_limit: 10

cache:
  enabled: true
  ttl: "5m"
```

### Environment file

Create a `.env` file alongside `docker-compose.yml` (never commit this):

```bash
BLOGFLOW_WEBHOOK_SECRET=your-webhook-secret-min-32-chars
BLOGFLOW_GIT_TOKEN=ghp_YourTokenHere
```

### Reverse proxy

Place a reverse proxy (nginx, Caddy, Traefik) in front of BlogFlow for TLS
termination. Example with Caddy added to the compose file. Caddy gets a
fixed address on a fixed-subnet network, and that one address is what
`trusted_proxy_cidrs` trusts:

```yaml
services:
  blogflow:
    # Remove the "8080:8080" ports entry once Caddy fronts BlogFlow. A
    # published port is reached through Docker's gateway address, and
    # anything that can reach it could send its own X-Forwarded-For.
    networks:
      - web

  caddy:
    image: caddy:2-alpine
    ports:
      - "80:80"
      - "443:443"
    volumes:
      - ./Caddyfile:/etc/caddy/Caddyfile:ro
      - caddy-data:/data
      - caddy-config:/config
    depends_on:
      - blogflow
    networks:
      web:
        ipv4_address: 172.30.0.10   # matches trusted_proxy_cidrs

networks:
  web:
    ipam:
      config:
        - subnet: 172.30.0.0/24

volumes:
  caddy-data:
  caddy-config:
```

Caddy's `reverse_proxy` replaces any client-supplied `X-Forwarded-For` with
the real peer address unless you configure `trusted_proxies` in Caddy, so
BlogFlow sees the true client.

```
# Caddyfile
blog.example.com {
    reverse_proxy blogflow:8080
}
```

### GitHub Webhook Setup

Follow the same steps as [Pattern 3](#github-webhook-setup):

1. Content repo → Settings → Webhooks → Add webhook.
2. Payload URL: `https://blog.example.com/api/webhook`
3. Content type: `application/json`
4. Secret: same as `BLOGFLOW_WEBHOOK_SECRET`
5. Events: push only.

### Volume strategy

| Volume | Type | Access | Purpose |
|---|---|---|---|
| `blogflow-content` | Named Docker volume | Read-write | go-git clone/pull target; persists across restarts |
| `./config` | Bind mount | Read-only | `site.yaml` |
| `/tmp` (tmpfs) | tmpfs | Read-write | Temp files in RAM, 64 MB |
| `/data/cache` (tmpfs) | tmpfs | Read-write | Render cache in RAM, 128 MB |

The named volume `blogflow-content` persists the cloned content repo across
container restarts. go-git detects the existing clone and pulls incrementally.

### Authentication setup

Set credentials via environment variables in `.env`:

| Variable | Purpose |
|---|---|
| `BLOGFLOW_GIT_TOKEN` | PAT or GitHub App token for private content repos |
| `BLOGFLOW_GIT_TOKEN_FILE` | Path to a file holding that token, for mounted secrets |
| `BLOGFLOW_GIT_SSH_KEY` | Path to SSH deploy key (mount into container) |
| `BLOGFLOW_WEBHOOK_SECRET` | HMAC-SHA256 shared secret (min 32 chars) |

For SSH auth, mount the key into the container:

```yaml
volumes:
  - /path/to/deploy_key:/etc/blogflow/ssh/deploy_key:ro
environment:
  - BLOGFLOW_GIT_SSH_KEY=/etc/blogflow/ssh/deploy_key
```

### Security notes

- Container runs with `read_only: true`, `cap_drop: ALL`, and
  `no-new-privileges`.
- Secrets are injected via environment variables, never baked into the image.
- Use a reverse proxy for TLS termination — BlogFlow listens on plain HTTP
  (port 8080).
- Restrict webhook access at the reverse proxy level (e.g., IP allowlist for
  GitHub's webhook ranges).
- Pin the image by SHA256 digest in production (see
  [Container Security Guide](engineering/container-security.md#image-pinning)).

---

## Client IP resolution

BlogFlow uses the client IP for access logs, webhook `allowed_ips` and
per-IP webhook budgets. Forwarded headers are only trusted when the
connection comes from an address in `server.trusted_proxy_cidrs`:

```yaml
server:
  trusted_proxy_cidrs:
    - 10.0.0.0/8          # your ingress / load balancer range
```

When the peer is trusted, the client IP is resolved like this:

1. All `X-Forwarded-For` header lines are joined in order and walked from
   right to left.
2. Each hop is normalised: whitespace, a trailing `:port`, IPv6 brackets and
   IPv6 zones are removed. Empty hops are skipped.
3. The first hop that is **not** in `trusted_proxy_cidrs` is the client IP.
4. A hop that is still not an IP address (for example `unknown`) ends the
   walk; the left-most trusted hop reached so far is used, or the peer
   address if there is none.
5. If every hop is trusted, the left-most one is used.
6. `X-Real-IP` is only used when there is **no** `X-Forwarded-For` header
   (or it has no non-empty hop), and only if it is a valid IP.

When the peer is not trusted, the connection's remote address is always
used and forwarded headers are ignored.

Every proxy you list in `trusted_proxy_cidrs` must append the address it
received the connection from to `X-Forwarded-For` (or overwrite the header).
Setting only `X-Real-IP` is not enough: BlogFlow prefers `X-Forwarded-For`,
so a client-supplied one passed through unchanged would decide the client IP.
With nginx, use:

```nginx
proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
```

Trust only the proxies' own addresses, not a whole network that other
workloads or a published host port can reach.

---

## Health & Readiness Endpoints

BlogFlow exposes three health endpoints. Choose the right one for your deployment:

### Endpoint Reference

| Endpoint | Status | Response | Use case |
|----------|--------|----------|----------|
| `GET /healthz` | 200 always (if server is listening) | `ok` | **Liveness probe** — restart if BlogFlow crashes |
| `GET /readyz` | 200 always (warns if no content) | `ready` or `ready (no content)` | **Graceful readiness** — serve embedded defaults while waiting for sync |
| `GET /readyz?strict=true` | 503 until posts exist | `not ready (no content)` → `ready` | **Strict readiness** — hold traffic until content is synced |
| `GET /readyz/content` | 503 until posts exist | `no content` → `content available` | **Content-only check** — dedicated endpoint for content availability |

### How Content Readiness Works

BlogFlow counts **real posts only** — the embedded defaults include zero posts (only a placeholder `about` page). This means:

- **Before first sync**: `PostCount() == 0` → readyz reports "no content"
- **After content syncs**: `PostCount() > 0` → readyz reports "ready"
- **Content deleted/cleared**: `PostCount()` drops back to 0 → readyz warns again

This is checked atomically on every request — no caching or delay.

`/readyz/content` and `/readyz?strict=true` answer 200 once at least one post is
published, not once every post is. A skipped post does not turn them red while
any other post is published; see
[Skipped content files](#skipped-content-files).

### Choosing a Readiness Strategy

#### Local Development / Docker

Use `/readyz` (graceful) — you want the server available immediately, even before content is mounted:

```yaml
# docker-compose.yml
healthcheck:
  test: ["/app", "healthcheck"]  # checks /healthz
  interval: 30s
```

#### Kubernetes — Single Replica

Which probe to use depends on whether the pod fills itself:

* **Webhook strategy** — use plain `/readyz` (this is what
  `examples/k8s/webhook/deployment.yaml` does). A single webhook pod fills only
  when it receives a delivery; if `/readyz?strict=true` takes it out of the
  Service while it is empty, the delivery that would fill it never arrives and
  the pod stays unready forever. Plain `/readyz` reports `ready (no content)`,
  which is the honest state.
* **Poll or sidecar strategy** — use `/readyz?strict=true`. The pod pulls on
  its own, so holding traffic until content exists costs only the first sync.

```yaml
readinessProbe:
  httpGet:
    path: /readyz            # /readyz?strict=true for poll and sidecar
    port: 8080
  initialDelaySeconds: 5
  periodSeconds: 5
livenessProbe:
  httpGet:
    path: /healthz
    port: 8080
  initialDelaySeconds: 10
  periodSeconds: 10
```

#### Kubernetes — Multi-Replica (HA)

Use `/readyz?strict=true` with the **sidecar** or **poll** strategy — each pod independently syncs content and only receives traffic once ready. Do not use strict readiness with the webhook strategy: only the pod that receives a delivery pulls, so an unready webhook pod cannot fill itself:

```yaml
readinessProbe:
  httpGet:
    path: /readyz?strict=true
    port: 8080
  initialDelaySeconds: 10
  periodSeconds: 5
  failureThreshold: 12  # allow 60s for initial clone
```

### Ops Port

When `server.ops_port` is configured, the health and readiness endpoints (`/healthz`, `/readyz`, `/readyz/content`) are served on **both** the main port and the ops port, and `/metrics` moves to the ops port only.

> `server.metrics_port` (`BLOGFLOW_SERVER_METRICS_PORT`) is a **deprecated alias** for `ops_port`, retained for backward compatibility — it still works but logs a deprecation warning at startup. Prefer `ops_port` / `BLOGFLOW_SERVER_OPS_PORT`. Setting both to different values is a validation error.
>
> **Migration & timeline:** `metrics_port` is deprecated and **scheduled for removal in v1.0.0**. Before upgrading to v1.0.0, rename `metrics_port` → `ops_port` (env `BLOGFLOW_SERVER_METRICS_PORT` → `BLOGFLOW_SERVER_OPS_PORT`; Helm `service.metricsPort` → `service.opsPort`). Because config parsing is strict (`KnownFields(true)`), a `site.yaml` that still contains `metrics_port` after the alias is removed will fail to load.

| Port | `/healthz` | `/readyz` | `/readyz/content` | `/metrics` |
|------|-----------|-----------|-------------------|------------|
| Main (8080) | ✅ | ✅ | ✅ | ❌ (when ops_port set) |
| Ops (9090) | ✅ | ✅ | ✅ | ✅ |

### Private Health — isolate probes from public traffic

Set `server.private_health: true` (requires `server.ops_port`) to **remove** `/healthz`, `/readyz` and `/readyz/content` from the public port and serve them **only** on the internal ops port. On the public port these paths return a cheap `404` *before* any tracing or access logging runs, so floods to them cost almost nothing.

This protects against denial-of-service floods and readiness-state probing on the public listener while keeping lifecycle management intact: Kubernetes and Azure Container Apps execute probes against the container port **directly** — that traffic never traverses public ingress — so simply point your probes at the ops port.

| Port | `/healthz` | `/readyz` | `/readyz/content` | `/metrics` |
|------|-----------|-----------|-------------------|------------|
| Main (8080) | ❌ 404 | ❌ 404 | ❌ 404 | ❌ |
| Metrics/ops (8081) | ✅ | ✅ | ✅ | ✅ |

```yaml
# Probes target the internal ops port, not the public ingress port
readinessProbe:
  httpGet:
    path: /readyz?strict=true
    port: 8081
livenessProbe:
  httpGet:
    path: /healthz
    port: 8081
```

> With `private_health` enabled **via environment variables** (`BLOGFLOW_SERVER_PRIVATE_HEALTH` + `BLOGFLOW_SERVER_OPS_PORT`, or the deprecated `BLOGFLOW_SERVER_METRICS_PORT`), the built-in `healthcheck` subcommand automatically targets the ops port, so the Docker `HEALTHCHECK` keeps working with no override. The healthcheck process does **not** read `site.yaml`, so if you configure `private_health`/`ops_port` through the config file instead, pass the ops port explicitly: `["/app", "healthcheck", "--port", "8081"]`.
>
> **Residual note:** moving the endpoints off the public port (and cheap-404ing floods) removes per-request tracing/logging cost, but volumetric floods still open TCP connections and count toward the platform's HTTP autoscaler. For full volumetric protection, front the app with a WAF/rate limiter (e.g. Azure Front Door) or a custom scale rule.

---

## Observability

BlogFlow exposes metrics via Prometheus (built-in) and supports OpenTelemetry
tracing and metrics export (opt-in). Both systems work independently — enable
one, both, or neither.

### Prometheus (built-in)

Prometheus metrics are always available. No extra configuration is needed.

| Feature | Details |
|---------|---------|
| Endpoint | `/metrics` on the main port, or on a dedicated `ops_port` |
| RED metrics | Request rate, error rate, and duration (p50/p95/p99) per path |
| Content analytics | Views per content item: `blogflow_content_views_total{type, slug}` |
| Overlay FS metrics | Layer hit rate, cache hit ratio, resolve duration, negative-cache size |
| Webhook outcomes | `blogflow_webhook_requests_total{outcome}` — every webhook request by result (see [Pattern 3](#pattern-3-kubernetes--webhook--go-git-pull) security notes) |
| Sync pulls | `blogflow_sync_pull_total{trigger,outcome}` and `blogflow_sync_pull_duration_seconds{trigger,outcome}` — the *pull* a delivery triggered, by result: `changed`, `unchanged`, `pull_failed`, `reload_failed` |
| Content scan skips | `blogflow_content_scan_skipped_files{reason}` — files the most recent successful scan left off the site, by `reason`: `size`, `read`, `parse`, `render`, `slug` |
| Go runtime | Goroutines, memory, GC pause duration, open file descriptors |
| Grafana dashboard | [Pre-built JSON](../examples/grafana/) — import and go |

To move metrics off the main port:

```yaml
server:
  port: 8080
  ops_port: 9090   # /metrics (and health/readiness) served here
```

> `metrics_port` remains a deprecated alias for `ops_port`.

#### Sync pull health

A webhook delivery is acknowledged before its pull runs, so
`blogflow_webhook_requests_total{outcome="ok"}` only says the delivery was
accepted. The pull is reported separately:

```promql
# Any failed sync in the last 30 minutes (warning severity)
sum(increase(blogflow_sync_pull_total{outcome=~"pull_failed|reload_failed"}[30m])) > 0
```

A firing alert means **content is stale while the site is still serving** — the
previous snapshot is still up, so this is a warning, not a page. A pull that was
cancelled because the process was shutting down is **not** counted: it is logged
as `action=pull_cancelled` and leaves both failure outcomes untouched, so a
rolling restart does not look like a content problem. A pull that hit its
2-minute budget is a failure and is counted. After a `pull_failed` the next sync
republishes once there is content to publish: a pull can fail after it has already
checked out new content, and that content would otherwise stay on disk and off the
site. Note that
`increase()` over a window resolves itself on the next successful pull, so a
firing alert that has already gone quiet can still describe a site that has not
caught up: read the `webhook sync:` log lines to see the current state, and
`blogflow_sync_pull_total{outcome="changed"}` to see whether a pull has
succeeded since.

#### Skipped content files

`blogflow_content_scan_skipped_files{reason}` is a gauge, not a counter: it
describes the index currently being served. All five reasons are published on
every successful scan, zeros included, and the value only moves when a scan
publishes, so fixing a file returns its reason to zero on the next scan.

```promql
# A content file was skipped; the "skipping file" log line names it
max by (job, reason) (blogflow_content_scan_skipped_files) > 0
```

`max`, not `sum`: every replica scans the same content, so summing would
multiply the count by the replica number. Warning severity, not a page — the
site is serving. It usually keeps firing until the file is fixed and rescanned,
and `/readyz/content` stays green throughout, which is why the alert exists.

| `reason` | Means |
|----------|-------|
| `size` | the file is over the file cap, or its body is over the 10 MiB render cap, or the file grew past the cap while it was being read |
| `read` | an I/O error |
| `parse` | front matter that is not valid YAML, is over 64 KiB, is missing its closing `---`, or names a `slug`, `template` or `image` that is refused; or a post with no `date` |
| `render` | the Markdown could not be rendered |
| `slug` | the filename cannot be used as a URL, and the front matter sets no `slug` |

A duplicate slug is **not** a skip: it aborts the scan, so a starting process
exits and a running one keeps its previous content.

Valid drafts and files with no front matter block are not counted. A draft is
counted if its front matter is refused, and any `.md` file in the posts or pages
directory is counted if it is over the file cap or cannot be read. The skip
reasons, the per-file caps and the cause-and-fix table are in
[Size Limits and Skipped Files](content-authoring.md#size-limits-and-skipped-files).

**Memory.** The caps are per file. They do not guarantee that a scan fits in a
memory limit: peak use grows with the number of posts, and a reload briefly holds
the old and new indexes side by side. Measured in review, the **peak RSS of a
scan-only process** reading **one** post at the 10 MiB body cap was about
**137 MiB** (10.5 MB file on disk, through the overlay; the same process on an
empty content directory peaked at about **18 MiB**). A running server needs more
than that: it holds templates, the search index when search is enabled, and
in-flight responses on top of the content index. 137 MiB is already above the Helm chart's default
`resources.limits.memory: 128Mi`, so a site with large posts needs a higher
limit; size it from the largest expected scan, not from one post. Bounding scan
memory itself is tracked in [#403](https://github.com/khaines/blogflow/issues/403).

#### Blocked link and image destinations

BlogFlow blocks a link or image destination that is not `http`, `https`,
`mailto`, a path on your own site or a `#fragment`. The file is still published,
so it is not counted as skipped. Every completed scan logs one line per affected
file, then a total:

```
level=WARN msg="blocked link or image destinations" path=posts/links.md blocked_destinations=2
level=INFO msg="content scan completed" … blocked_destinations=2
```

To list them:

```bash
# Kubernetes (add -n <namespace>; the examples/k8s manifests use -n blogflow)
kubectl logs deployment/blogflow -c blogflow | grep 'blocked_destinations='

# Docker Compose
docker compose logs blogflow | grep 'blocked_destinations='
```

Read the last scan in the output. `blocked_destinations=0` on its
`content scan completed` line means no link or image in a published file was
blocked. A refused front matter `image` skips the whole file instead; see
[Skipped content files](#skipped-content-files). **No output does not mean
that**: the process may be an older version, or its log may have rotated.
Restart it to scan again. The log never contains the destination itself, because
it can hold private data. The line repeats on every scan until the file is fixed,
and drafts are not checked until they are published.

After upgrading from a version without this check:

1. Finish the rollout, so that no replica still serves the old pages.
2. Purge the **whole** CDN cache. Cached pages can still hold the old links.
3. Fix the files named in the log. Also check for `skipping file` lines: a post
   whose `image` is now refused is no longer published. See **Links and images** under
   [Markdown Features](content-authoring.md#markdown-features). The list includes
   destinations that earlier versions already blocked, such as `tel:`, so a
   listed file was not necessarily exposed.
4. Once the fixes are live, purge those pages again or let them expire. A cached
   `#blocked` link is broken but safe.

Rolling back publishes the old links again, so purge the cache again after you
return to the new version.

#### Content analytics

`blogflow_content_views_total` is a Prometheus counter incremented on every
successful content serve. Use it to answer "which posts are popular?":

```promql
# Top 10 posts in the last 7 days
topk(10, increase(blogflow_content_views_total{type="post"}[7d]))

# Total views by content type
sum by (type) (increase(blogflow_content_views_total[24h]))
```

| Label | Values | Description |
|-------|--------|-------------|
| `type` | `post`, `page`, `tag`, `list`, `posts_list`, `home` | Content type served |
| `slug` | e.g. `hello-world`, `about` | Content identifier (empty for list/posts\_list; page slug for home) |

### OpenTelemetry (opt-in)

OpenTelemetry is **disabled by default**. When the `OTEL_*` environment
variables below are unset, BlogFlow registers a no-op tracer and meter —
**zero overhead**.

#### Tracing

Set `OTEL_TRACES_EXPORTER=otlp` and point `OTEL_EXPORTER_OTLP_ENDPOINT` at
your collector or backend:

```bash
OTEL_TRACES_EXPORTER=otlp
OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318
OTEL_SERVICE_NAME=blogflow        # default: "blogflow"
```

**What gets traced:**

- HTTP requests (method, path, status, duration)
- Content views — span attributes: `content.type`, `content.slug`, `content.title`, `content.tags`
- Content scans (directory walk, front-matter parsing)
- Git operations (clone, pull, diff)
- Template rendering (template name, render duration)
- Config reloads (reload trigger, changed keys)
- Overlay FS resolution (layer lookups, cache hits/misses)

**Propagation:** W3C Trace Context and Baggage headers are propagated
automatically.

#### Metrics bridge

Set `OTEL_METRICS_EXPORTER=otlp` to **dual-export** metrics — Prometheus
scraping via `/metrics` continues to work while the same metrics are pushed
to your OTel backend via OTLP:

```bash
OTEL_METRICS_EXPORTER=otlp
OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318
```

The bridge reads from the default Prometheus gatherer and exports every 30
seconds.

#### Log correlation

When tracing is active, `trace_id` and `span_id` are automatically injected
into every `slog` log line. Use these fields to jump from a log entry to its
distributed trace in your backend.

```json
{"time":"…","level":"INFO","msg":"request","trace_id":"abc123…","span_id":"def456…","method":"GET","path":"/"}
```

### Example: docker-compose with OTel Collector

```yaml
services:
  blogflow:
    image: ghcr.io/khaines/blogflow:latest
    environment:
      OTEL_TRACES_EXPORTER: otlp
      OTEL_METRICS_EXPORTER: otlp
      OTEL_EXPORTER_OTLP_ENDPOINT: http://otel-collector:4318
      OTEL_SERVICE_NAME: blogflow

  otel-collector:
    image: otel/opentelemetry-collector:latest
    ports:
      - "4318:4318"    # OTLP HTTP receiver
      - "4317:4317"    # OTLP gRPC receiver
    volumes:
      - ./otel-collector-config.yaml:/etc/otelcol/config.yaml
```

### Example: Kubernetes with sidecar collector

Add the OTel env vars to your Deployment spec:

```yaml
env:
  - name: OTEL_TRACES_EXPORTER
    value: "otlp"
  - name: OTEL_METRICS_EXPORTER
    value: "otlp"
  - name: OTEL_EXPORTER_OTLP_ENDPOINT
    value: "http://localhost:4318"   # sidecar on same pod
  - name: OTEL_SERVICE_NAME
    value: "blogflow"
```

Deploy the collector as a sidecar container in the same pod, or as a
DaemonSet that all pods forward to. The [OpenTelemetry Operator for
Kubernetes](https://opentelemetry.io/docs/kubernetes/operator/) can inject
sidecars automatically.

### Provider examples

BlogFlow uses standard OTLP — no provider-specific dependencies. Point
`OTEL_EXPORTER_OTLP_ENDPOINT` at any OTLP-compatible receiver:

| Provider | Endpoint target |
|----------|----------------|
| **Grafana Tempo** | Tempo distributor (`http://tempo:4318`) |
| **Jaeger** | Jaeger OTLP receiver (`http://jaeger:4318`) |
| **Datadog** | Datadog Agent OTLP ingestion (`http://datadog-agent:4318`) |
| **Azure Monitor** | Azure Monitor OTLP endpoint, or route through an OTel Collector |

> **Tip:** Run a local collector during development to inspect traces before
> configuring a production backend. The `debug` exporter in the OTel Collector
> prints spans to stdout.

---

## Helm Chart Installation

A Helm chart is available in [`deploy/helm/blogflow/`](../deploy/helm/blogflow/)
for deploying BlogFlow to Kubernetes with a single command. It supports all
three sync strategies (`watch`, `sidecar`, `webhook`) via Helm values.

### Quick Start

```bash
# Sidecar pattern
helm install blogflow deploy/helm/blogflow/ \
  --set sync.strategy=sidecar \
  --set sync.sidecar.repo=https://github.com/your-org/blog-content.git

# Webhook pattern
helm install blogflow deploy/helm/blogflow/ \
  --set sync.strategy=webhook \
  --set sync.webhook.secret="$WEBHOOK_SECRET"

# Watch pattern (default — local/dev use)
helm install blogflow deploy/helm/blogflow/
```

### Configuration

All options are documented in
[`deploy/helm/blogflow/values.yaml`](../deploy/helm/blogflow/values.yaml).
Key configuration areas:

| Section | What it controls |
|---|---|
| `sync.strategy` | `watch`, `sidecar`, or `webhook` |
| `sync.sidecar.*` | git-sync image, repo URL, branch, poll period, resources |
| `sync.webhook.*` | Webhook path, secret, branch filter, rate limit |
| `siteConfig` | Full `site.yaml` content (title, base URL, cache, feed, etc.) |
| `ingress` | Ingress class, TLS, hosts (disabled by default) |
| `resources` | CPU/memory requests and limits |

### Upgrading

```bash
helm upgrade blogflow deploy/helm/blogflow/ --set sync.sidecar.repo=https://github.com/your-org/new-content.git
```

---

## Server timeout rules

| Setting | Environment variable | Default | What it limits |
|---|---|---|---|
| `server.read_timeout` | `BLOGFLOW_SERVER_READ_TIMEOUT` | `5s` | Receiving a whole request, including the body. Headers have their own fixed 5s limit, which applies even when this value is lower |
| `server.write_timeout` | `BLOGFLOW_SERVER_WRITE_TIMEOUT` | `10s` | The time from the end of the request headers until the response is sent, including the time to build it. A response that takes longer is cut off |
| `server.idle_timeout` | `BLOGFLOW_SERVER_IDLE_TIMEOUT` | `120s` | Waiting for the next request on an open connection |

Each value must be a duration of at least `1s`, with a unit, such as `5s` or `2m`.
BlogFlow does not start with a lower value, including `0`. There is no maximum: a
very long timeout is accepted but protects no better than no timeout. The values
apply to the main port and to `server.ops_port`.

An environment variable overrides `site.yaml`. One that is set but empty also
stops BlogFlow from starting: remove it, or give it a value.

BlogFlow reads `site.yaml` only when it is started with `--config`. The Helm chart
([#383](https://github.com/khaines/blogflow/issues/383)) and `examples/k8s/sidecar`
([#387](https://github.com/khaines/blogflow/issues/387)) do not pass it yet. The
Compose example in Pattern 4 does, but BlogFlow ignores it there, because `serve`
comes first in `command`
([#407](https://github.com/khaines/blogflow/issues/407)). In all three, only the
environment variables count. For the chart, set them under `env` in your values.
Correct low values in the unread files too, because they will apply once `--config`
takes effect.

**If BlogFlow does not start**

Look for this line in the log of the new pod, container or revision:

```
level=ERROR msg="failed to load configuration" error="config validation failed (1 errors): server.read_timeout: must be at least 1s (got 200ms)"
```

The error names the `site.yaml` setting even if the value came from the environment
variable, so check both. Raise the value to at least `1s`. You do not need to roll
back. In `site.yaml`, a number without a unit, including a bare `0`, is refused
earlier: the error then starts with `parsing site.yaml` and gives the line number.
Write the value with a unit, such as `5s`.

- **Kubernetes:** with the default rolling update, the new pod crash-loops, the
  previous pod keeps serving, and the rollout stalls. A plain `helm upgrade` still
  reports success, so check `kubectl rollout status`. Correct the value and apply
  it. If you changed only a ConfigMap from `examples/k8s`, also restart the pods:
  `kubectl rollout restart deployment/blogflow -n blogflow`.
- **Docker Compose:** the site is down, and the container restarts until the value
  is fixed. After a change to `site.yaml`, run `docker compose restart blogflow`.
  After a change to an environment variable, run `docker compose up -d`.
- **Azure Container Apps:** the new revision does not become healthy, and traffic
  stays on the previous one. The `Deploy` workflow in this repository fails. Correct
  the variable where you set it. If that is `container-app.bicep`, run a full Bicep
  deployment: with the `Deploy` workflow, push the change to `main`, or select
  `full_deploy` in a manual run. An image-only update keeps the old value.

**Changing a timeout**

Restart BlogFlow after the change and check the `server timeouts effective` line,
which it logs once at each successful start. Don't leave the restart for later: a
refused value can go unnoticed until the next restart, and then BlogFlow does not
start.

A content sync also reloads the config, but it does not change the running timeouts:

- A changed timeout logs a WARN, `server.<name>_timeout change ignored until restart`,
  with the running and the configured value.
- A timeout below `1s` logs `config reload failed`. Nothing from the new config is
  applied, but content still updates. Fix it before the next restart.

**Upgrading from v0.5.0 or older**

Those versions accept values between `0` and `1s`. Raise them before the upgrade or
together with it: v0.5.0 accepts the higher values too.

If you also move to the current `examples/k8s/webhook` manifest, check your existing
ConfigMap first. The v0.5.0 manifest did not pass `--config`, so BlogFlow never read
that file, and now it does. Raise low timeouts, and remove `theme.path: /data/theme`,
which the v0.5.0 example contained: BlogFlow does not start with an absolute
`theme.path`.

**Rolling back to v0.5.0 or older**

The timeouts need no change, because those versions accept every value that this one
accepts. The rollback itself is not always safe. `helm rollback`,
`kubectl rollout undo` or an old Azure Container Apps revision can bring back an old
repository URL, and v0.5.0 can then send the current git credential to it, even over
`http://`. Follow the rollback steps in
[Repository URL rules](#repository-url-rules) first.

---

## Static asset rules

BlogFlow serves files from `static/` under `/static/`. It looks in the theme, the
content directory, the config directory and the embedded defaults, in that order,
and the first match wins. It never serves a directory or a hidden file. A file is
hidden if its name, or the name of a directory above it, starts with `.`.

| Request | Response |
|---|---|
| `/static/css/main.css` | The file |
| `/static/`, `/static/css`, `/static/css/` | 404. Directories are not listed |
| `/static/docs/index.html` | Redirects to `/static/docs/`, which returns 404. Give the file another name |
| `/static/.env`, `/static/.well-known/security.txt` | 404 |
| A symbolic link to a hidden file, into `.git`, or to a file outside the theme, content or config directory that holds the link | 404 |
| A file that BlogFlow has no permission to read, or any public name in a directory that it has no permission to enter | 403. Fix the permissions. If the path goes through a link into such a directory, the response is 404 |

Every refused request gets the same 404 as a missing file. A link to any other file in
the same directory tree is followed, so that file is public. File types are not
restricted: a file with a public name, such as `static/backup.sql`, is served. Files
mounted from a Kubernetes ConfigMap or Secret work as usual, although Kubernetes links
them through hidden directories.

`site.homepage: "static:<path>"` may name an `index.html`. If the file is a link to a
hidden file, BlogFlow shows the post list and logs `static homepage refused`. This
includes a path that goes through git-sync's link, such as
`static:current/docs/index.html`, because git-sync keeps its checkouts in a hidden
directory. Use one of these instead:

- `page:<slug>` shows a Markdown page from your pages directory.
- `static:home.html` shows an HTML file that you save as `home.html` in the directory
  that you pass with `--config`, for example as a second key in the ConfigMap that
  holds `site.yaml`. This file does not update from the repository.

After you change `site.homepage` in `site.yaml`, or this file, BlogFlow can show the old
homepage until the next content reload or restart. `BLOGFLOW_SITE_HOMEPAGE` overrides
`site.yaml`, and a new value takes effect only when BlogFlow starts with it.

Do not point `--content` at git-sync's link to keep the old path. BlogFlow follows that
link only at startup ([#319](https://github.com/khaines/blogflow/issues/319)), so your
posts can disappear at the next git-sync update.

At startup and after each content reload, BlogFlow checks `static/` and logs the
hidden files and refused links that it finds, naming the first 20:

```
level=WARN msg="static file refused" path=static/.env
level=INFO msg="static scan completed" refused=1 unreadable=0 linked_dirs_skipped=0 complete=true
```

These lines are a notice. They do not replace the `find` command below. Only `refused=0`
together with `complete=true` means that BlogFlow found nothing to refuse when the check
ran. `complete=false` means that there can be more files that it did not report: it
stopped at 10,000 entries, could not read a file or directory, or skipped a directory
that is a link (`linked_dirs_skipped`), as it does on every check. Check those
directories and files yourself, as described under "Upgrading from v0.5.0 or older"
below.

The totals count every file found, also those not named. A hidden directory is reported
once, without the files in it. The check does not report a file only because it is named
`index.html`, although it cannot be opened under `/static/`. It also does not report
`.gitkeep` files, `.git`, names that start with `.blogflow-` or, in a directory that has
a `..data` link, `..data` itself and names like `..2026_01_31_10_00_00.123`, which
Kubernetes creates for a mount. With the `watch` strategy, only a change to a `.md`,
`.html`, `.css` or `.yaml` file starts a reload, so a new `static/.env` alone is not
reported until the next reload or restart.

**Publishing a security.txt file**

Save it as `static/security.txt`. Then set up your proxy, ingress or CDN to answer
`/.well-known/security.txt` with `/static/security.txt`, or to redirect to it.

**Upgrading from v0.5.0 or older**

Those versions list directories and publish hidden files and the targets of links to
them. This applies if BlogFlow ran with `--content`, `--theme` or `--config`. The
v0.5.0 Helm chart and `examples/k8s` manifests passed none of them, so they served
only the built-in static files unless you added one. The current
`examples/k8s/webhook` manifest passes `--content`, so it publishes your repository's
`static/` directory.

Do the steps below before the upgrade. Do not stop, restart or upgrade BlogFlow until
you have done step 1. If it shows that personal data was public, or if you removed such
a file earlier, also save the log entries (step 4) before you stop, restart or upgrade.
Personal data includes the names and email addresses in the history in `.git`.

1. In a clone of your content repository, and of your theme repository if you have
   one, go to the directory that contains `static/` and run:

   ```bash
   ls -ld static
   find static/ \( -name '.*' -o -name index.html -o -type l \) -ls
   ```

   Do the same in the source directory of a bind mount or ConfigMap. The BlogFlow
   image has no shell, so you cannot run it in the container.

   If the first command shows `static -> …`, `static` itself is a link: check where it
   leads. If it is not a link and `find` prints nothing, `static/` needs no changes now,
   but still do the homepage check below and read steps 2 to 4. For each link, check
   the final target and every directory on the way to it. For a hidden directory, or a
   link to a directory, check the files in it too.

   If `site.homepage` starts with `static:`, check whether that file, or a directory in
   its path, is a link.
2. Handle each result. More than one row can apply:

   | Found | What to do |
   |---|---|
   | A hidden file, or a link to one, that contains a password, token or key, personal data or other private data | It was public. Remove the file or link now. Replace each password, token or key (step 3). For personal data, also start step 4 now: there can be a legal deadline |
   | A link into `.git` | Remove it. If the repository URL ever contained a username, password or token, replace that credential (step 3). If the link was to the whole `.git` directory and the repository is private, its history can have been public too, with removed files and the names and email addresses of authors. Check it as in steps 3 and 4 |
   | `static` itself, or something in it, is a link to a hidden file or directory, or leads through one, and your pages need it | Replace the link with a copy that has a public name, without any private files. Otherwise those files return 404 after the upgrade |
   | Another hidden file that a page, app or service uses by its URL, such as `.well-known/security.txt` | If it contains nothing private, save it under a public name and update the URL. If the URL must stay the same, have your proxy or CDN answer it from the new name, as described above for `security.txt` |
   | `index.html` | Rename it, for example to `guide.html`, and update links to it and to its directory |
   | `site.homepage` goes through git-sync's link, such as `static:current/docs/index.html` | Change it before the upgrade to one of the two replacements described above; both also work in v0.5.0. Otherwise the homepage becomes the post list |
   | Any other hidden file with nothing private in it, such as `.gitkeep` | Nothing. It returns 404 after the upgrade |

   Step 1 does not show a `static` link that you made on the content volume yourself.
   If that link goes through git-sync's link, such as `static -> current/static`,
   BlogFlow refuses it, and the files behind it return 404 after the upgrade. Before you
   upgrade, serve those files from a real `static/` directory that is still there when
   the pod or container is replaced, for example `static/` inside the directory that you
   pass with `--theme`. Do not make it by hand on an `emptyDir` volume.

3. Replace every disclosed secret at the service that issued it, revoke the old one,
   and do not put the new one in the repository. Steps 2 and 3 also apply to a file that
   was removed earlier: it was public while it was there, and it is still in the git
   history.

   The git credential that BlogFlow uses is the exception, because v0.5.0 can expose
   the new one too. If it was disclosed, anyone who has it can use it until you revoke
   it, so upgrade now. As soon as no old version is running, give BlogFlow the new
   credential and restart it, as in step 4 of the upgrade steps in
   [Repository URL rules](#repository-url-rules). Check that the log then says
   `content bootstrap: repository already up to date` or
   `content bootstrap: repository cloned successfully`, and revoke the old credential.

   If you cannot upgrade now, stop v0.5.0 and revoke the credential. Then start the
   new version with a new credential. Never start v0.5.0 with the new one. If the
   repository URL has ever been `http://`, also follow all the upgrade steps in
   [Repository URL rules](#repository-url-rules).
4. If a disclosed file contained personal data, this can be a data breach that you
   must report, even if you removed the file earlier.

   - Before you stop, restart or upgrade BlogFlow, save the access log entries for the
     file and for any link to it, from BlogFlow and from your proxy or CDN. Otherwise
     the container logs can be lost. The entries can show who opened the file, but BlogFlow
     does not log requests that a CDN answered from its cache. They contain IP
     addresses, so save only the entries that you need, limit who can read them, and
     delete them when you no longer need them.
   - Find out now whether you must tell a data protection authority or the people
     affected, but do not wait for the answer before you upgrade: v0.5.0 can keep the
     file public. The rules and deadlines depend on the laws that apply to you. For
     example, the GDPR requires many breaches to be reported to the authority within
     72 hours after you become aware of them.
   - The data is still in the git history. If people who must not see it can read the
     repository, remove it from the history too.

Then upgrade. v0.5.0 does not pull when a webhook arrives, so it can keep publishing a
removed file until the upgrade replaces it. When the rollout is finished and no old
version is running, purge the **whole** CDN cache. In Azure Container Apps, deactivate
every older revision first: in `Multiple` mode they keep running. Without the purge,
the CDN can keep serving a hidden file that it has cached.

To check the result, open `/static/` on your site: it must return 404. Then look for
`static file refused` and `static scan completed` in the log. Handle each file named
there as in steps 2 to 4: v0.5.0 may have published it.

**Rolling back to v0.5.0 or older**

Those versions publish hidden files, link targets and directory listings again, and
do not log `static file refused`. Before you roll back:

1. Remove hidden files that contain private data, and links to them, from the content
   and theme repositories, or from the source of a bind mount or ConfigMap. Clean the
   repository, not only the volume: with an `emptyDir` volume, the old version makes a
   fresh clone. Run the `find` command above again. Rely on its result, because the log
   names only the first 20 files and does not check every directory.

   Then restart BlogFlow and check that the change has arrived. If BlogFlow pulls the
   content, the log must say `content bootstrap: repository already up to date` or
   `content bootstrap: repository cloned successfully`. If git-sync fetches it, the
   git-sync log must show your new commit. No `static file refused` line may name a
   file that you removed. Harmless hidden files can stay.

   After the rollback, v0.5.0 does not pull when a webhook arrives, so a file you
   remove then stays public until a restart.
2. Follow the rollback steps in [Repository URL rules](#repository-url-rules).
   `helm rollback`, `kubectl rollout undo` or an old Azure Container Apps revision
   can bring back an old repository URL, and v0.5.0 can then send the current git
   credential to it.

Purge the whole CDN cache again after you return to the new version.

---

## Authentication Reference

BlogFlow loads git authentication from environment variables at startup via
`LoadAuthFromEnv()`. The precedence order:

| Priority | Environment variable | Auth method | Use case |
|---|---|---|---|
| 1 | `BLOGFLOW_GIT_SSH_KEY` | SSH public key | Deploy keys, machine users |
| 2 | `BLOGFLOW_GIT_TOKEN_FILE` or `BLOGFLOW_GIT_TOKEN` (the file wins if both are set) | Token (basic auth) | PATs, GitHub App installation tokens |
| — | *(none set)* | None | Public repositories |

### SSH key requirements

- File permissions must be `0600` or `0400` (no group/other access).
- BlogFlow validates permissions at startup and rejects unsafe keys.
- The key is passed to go-git's SSH transport as the `git` user.

### Token auth

- Tokens are sent as HTTP basic auth with username `x-access-token` (GitHub
  convention for fine-grained PATs and GitHub App tokens).
- Classic PATs (`ghp_*`) and fine-grained PATs both work.
- For GitHub Apps: generate an installation access token and set it as
  `BLOGFLOW_GIT_TOKEN`. Tokens expire (typically 1 hour), so use a sidecar or
  cron job to refresh them.

### Repository URL rules

These rules apply to `sync.repo`, `BLOGFLOW_SYNC_REPO` and `--content-repo`, for
every `sync.strategy`. BlogFlow exits at startup if the value is refused. A value
in `site.yaml` is refused even when `--content-repo` overrides it, because the
config file is validated first. If a config reload is refused, it logs
`config reload failed` and keeps the running configuration.

| Repository URL | Default | With `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO=true` |
|---|---|---|
| `https://`, `ssh://`, `user@host:path` | Allowed | Allowed |
| `http://`, `git://` | Refused | Allowed, unless a git token is configured or the URL contains a username or password |
| `file://`, a local path | Refused | Allowed, also with a git token, because nothing is sent over a network |
| Another scheme, a URL that cannot be read, or a value that is blank or has whitespace around it | Refused | Refused |

"A git token is configured" means `BLOGFLOW_GIT_TOKEN` or
`BLOGFLOW_GIT_TOKEN_FILE` is set, even if `BLOGFLOW_GIT_SSH_KEY` is set too. A
git token works only with `https://`. For `ssh://` or `user@host:path`, use
`BLOGFLOW_GIT_SSH_KEY`.

`user@host:path` is refused if the user name contains `:` or the path contains
`@`, because a token typed without `https://` looks like that. Use an `https://`
or `ssh://` URL instead, and write `@` in the path as `%40`.

The opt-in is for local development only. While an unencrypted or local
repository is in use, BlogFlow logs a WARN that starts with
`insecure content repository` at startup and after every successful config
reload. A local source also needs the `git` command, so it does not work in the
published container image. Restart BlogFlow after changing `sync.repo` or
`sync.allow_insecure_repo`.

On Linux and macOS, and in the container, git reads `C:/content` as an SSH
address on a host named `C`, not as a Windows folder. BlogFlow accepts it and the
clone then fails.

**Upgrading from v0.5.0 or older**

Check `sync.repo` in `site.yaml`, `BLOGFLOW_SYNC_REPO` and the `--content-repo`
argument. Then find your row. If more than one fits, use the lowest one:

| Repository URL, now or at any time in the past | What to do |
|---|---|
| Not set, or always `https://`, `ssh://` or `user@host:path` | Nothing. Upgrade as usual |
| `file://`, a local path, or a value with whitespace around it | Correct it together with the version |
| `git://`, or `http://` if no git token, username or password has been used then or since | Change it to `https://`, `ssh://` or `user@host:path` together with the version. For `ssh://` or `user@host:path`, add `BLOGFLOW_GIT_SSH_KEY` in the same change. Do not add a git token until the upgrade is finished |
| `http://`, if a git token, or a username, password or token in the URL, was used then or at any time since | Follow the steps below |

The steps are needed because v0.5.0 ignores a changed repository URL when it
already has a checkout. It keeps fetching from the URL that the checkout was
cloned from, and sends the configured git token there. **During the upgrade, v0.5.0 must never
start with the new credential.**

1. Keep the current credential. Do not change or revoke it yet, because v0.5.0
   may delete the checkout when a fetch fails. If you must revoke it now, stop
   v0.5.0 first, revoke the credential, and start the new version with the new URL
   and a new credential.
2. Change the URL and the version together. If you move to `ssh://` or
   `user@host:path`, add `BLOGFLOW_GIT_SSH_KEY` in this step too.
   - **Kubernetes:** use one rollout. Wait for
     `kubectl rollout status deployment/blogflow` to finish, then check with
     `kubectl get pods` that only new pods are left. Add `-n <namespace>` to both
     commands; the `examples/k8s` manifests use `-n blogflow`.
   - **Docker Compose:** edit the image and the URL, then run
     `docker compose up -d`.
   - **Bare metal:** stop BlogFlow, replace the binary and the URL, and start it.
   - **Azure Container Apps:** deploy the new image and the URL together, in one new
     revision. In `Multiple` revision mode, which `deploy/azure` uses, older
     revisions keep running, and a changed secret can reach them too. List the
     revisions with the command in
     [`SETUP.md`](../deploy/azure/SETUP.md#7-first-deploy). When the new revision is
     healthy and receives all traffic, deactivate every older one that is still
     active, then list them again to check. The `Deploy` workflow in this repository
     deactivates them for you once the new revision is healthy, so there you only
     need to check.

     ```bash
     az containerapp revision deactivate --name <app-name> \
       --resource-group <rg-name> --revision <old-revision>
     ```
3. Check the startup log. `content bootstrap: repository already up to date` or
   `content bootstrap: repository cloned successfully`, with the new URL, means
   that the sync worked. If it says `pull failed` or `clone failed`, fix that
   before you continue.
4. Set the new credential, restart BlogFlow, and check the log again. With Docker
   Compose, use `docker compose up -d`, because `docker compose restart` does not
   read a changed `.env` file.

   In Azure Container Apps, restart the active revision after you change a secret,
   because the change alone does not restart it:

   ```bash
   az containerapp revision restart --name <app-name> \
     --resource-group <rg-name> --revision <new-revision>
   ```
5. Revoke the old credential. It was sent unencrypted.

If BlogFlow refuses a value after the upgrade:

- **Kubernetes, with the default rolling update:** the new pod crash-loops, the
  previous pod keeps serving, and the rollout stalls.
- **Docker or Compose:** the site is down until the value is fixed.

If you need the development opt-in, set `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO` rather
than the `site.yaml` key. You can set it before the upgrade, because v0.5.0
ignores it. With the key in a ConfigMap, an older pod that restarts during the
rollout will not start.

**Rolling back to v0.5.0 or older**

Before every rollback:

1. Remove `sync.allow_insecure_repo` from `site.yaml` if it is there. Those
   versions exit with `field allow_insecure_repo not found`.
   `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO` can stay, because they ignore it.
2. Check that the repository can be reached and that the credential works. Set the
   credential with `BLOGFLOW_GIT_TOKEN` or `BLOGFLOW_GIT_SSH_KEY`, not in the URL.
   v0.5.0 may delete the checkout when a fetch fails, and the site then has only
   the embedded defaults until a clone succeeds.

Then think of every repository URL that this deployment or its content volume has
ever had, in `site.yaml`, `BLOGFLOW_SYNC_REPO`, `--content-repo`, or the `--repo`
argument of a git-sync sidecar. Ignore a username, password or token in the URL
when you compare.

- **There was never one, or it was always the same `https://`, `ssh://` or
  `user@host:path` URL:** go back to the old version as usual. `helm rollback` and
  `kubectl rollout undo` also bring back a credential written directly in the old
  settings, so check that it still works. A credential in a Kubernetes Secret that
  you manage separately is not changed.
- **Anything else, however long ago it changed:** follow all the steps below.

In the second case, v0.5.0 can send the current credential to the old URL, even
over `http://`. The old URL can come back from the old settings or from the old
checkout. Emptying the volume does not protect you from the old settings, and
correct settings do not protect you from the old checkout.

1. **Keep the current settings, and change only the version.** Do not use
   `helm rollback`, `kubectl rollout undo`, an old Azure Container Apps revision,
   a reverted Git commit, or an old manifest, values, Compose, `.env` or unit
   file, even if the content volume is empty. They can bring back the old URL.
   Make sure that every place that sets the URL has the current one, and that it
   is `https://`, `ssh://` or `user@host:path`. If Argo CD or Flux manages the
   deployment, pause its sync first, and commit the version change before you
   resume it.
2. **Remove the old checkout,** even if the log says that the saved URL was
   replaced. When v0.5.0 already has a checkout, it ignores the configured URL and
   fetches from the URL saved in the checkout.

   With `emptyDir` in Kubernetes or Azure Container Apps there is nothing to do: the
   pod or replica created in step 3 starts with an empty volume. In every other case, stop BlogFlow (with Docker
   Compose, `docker compose down`) and empty the content volume, including hidden
   files. Never put an old copy back. The site is down until v0.5.0 finishes its
   clone in step 3.
   - **Kubernetes, PVC:** follow PVC steps 1 to 5 in
     [Recovering from an interrupted re-clone](#recovering-from-an-interrupted-re-clone).
     Skip step 3, the copy. Before you delete the helper pod, check that `ls -A` on
     the content directory prints nothing. Do not scale up yet.
   - **Docker Compose, named volume:** find the full volume name with
     `docker volume ls`, then run the commands below. Keep the volume itself,
     because BlogFlow may not be able to write to a new one.

     ```bash
     docker compose down
     docker volume inspect <volume> && \
       docker run --rm -v <volume>:/v busybox find /v -mindepth 1 -delete
     ```

   - **Bind mount or bare metal:** on the host, run
     `find <content>/ -mindepth 1 -delete`, where `<content>` is the content
     directory. Keep the `/` at the end: without it, nothing is deleted if
     `<content>` is a symbolic link. `ls -A <content>/` must then print nothing.
   - **If the files are read-only:** do the same as their owner or as root. If the
     volume cannot be written at all, attach a new, empty one that BlogFlow can
     write to.
3. Change the version in the current settings, and start BlogFlow:
   - **kubectl** (add `-n <namespace>` to both commands; the second one is only
     needed if you scaled to 0, with your own replica count):

     ```bash
     kubectl set image deployment/blogflow blogflow=ghcr.io/khaines/blogflow:0.5.0
     kubectl scale deployment/blogflow --replicas=1
     ```

   - **Helm** (this also restores the replica count; add `-n <namespace>` if you use
     one, and add `--force-conflicts` if Helm reports a conflict on
     `.spec.replicas`):

     ```bash
     helm upgrade blogflow deploy/helm/blogflow/ --reuse-values --set image.tag=0.5.0
     ```

   - **Azure Container Apps** (this changes only the image, in a new revision):

     ```bash
     az containerapp update --name <app-name> --resource-group <rg-name> \
       --container-name blogflow --image ghcr.io/khaines/blogflow:0.5.0
     ```

   - **Docker Compose:** set the old image, then run `docker compose up -d`.
   - **Bare metal:** put the old binary back and start it.
4. Check the log for `clone complete` with the current repository URL. If a
   git-sync sidecar fetches the content, check the git-sync log instead.

### Webhook secret

- Set via `BLOGFLOW_WEBHOOK_SECRET` (environment variable only — never YAML).
- Must be at least 32 characters.
- Used for HMAC-SHA256 signature validation on incoming webhooks.
- Must match the secret configured in GitHub's webhook settings.

---

## Environment Variable Reference

The table below covers the most common deployment variables. For server tuning
and feed options, see the inline comments in the config examples above.

| Variable | Description | Default | Used by |
|---|---|---|---|
| `BLOGFLOW_SYNC_STRATEGY` | Sync strategy: `watch`, `webhook`, `sidecar` | `watch` | All patterns |
| `BLOGFLOW_SYNC_REPO` | Content repo URL: `https://`, `ssh://` or `user@host:path`. See [Repository URL rules](#repository-url-rules) | — | Patterns with a content repo |
| `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO` | Allow plaintext (`http://`, `git://`) and local (`file://`, bare path) repo URLs — development only | `false` | Local development |
| `BLOGFLOW_WEBHOOK_SECRET` | HMAC-SHA256 webhook secret (≥ 32 bytes) | *(required for webhook)* | Webhook patterns (3, 4) |
| `BLOGFLOW_GIT_TOKEN` | Git PAT or GitHub App token | — | Webhook patterns (3, 4) |
| `BLOGFLOW_GIT_TOKEN_FILE` | Path to a file holding the git token, for mounted secrets. Used instead of `BLOGFLOW_GIT_TOKEN` if both are set | — | Webhook patterns (3, 4) |
| `BLOGFLOW_GIT_SSH_KEY` | Path to SSH private key file | — | Webhook patterns (3, 4) |
| `BLOGFLOW_SERVER_PORT` | HTTP listen port | `8080` | All patterns |
| `BLOGFLOW_SERVER_TLS_TERMINATED` | Enable HSTS header | `false` | Production patterns |
| `BLOGFLOW_SERVER_HSTS_MAX_AGE` | HSTS max-age in seconds | `63072000` | Production patterns |
| `BLOGFLOW_SERVER_READ_TIMEOUT` | HTTP read timeout (Go duration, at least 1s) | `5s` | All patterns |
| `BLOGFLOW_SERVER_WRITE_TIMEOUT` | HTTP write timeout (Go duration, at least 1s) | `10s` | All patterns |
| `BLOGFLOW_SERVER_IDLE_TIMEOUT` | HTTP idle timeout (Go duration, at least 1s) | `120s` | All patterns |
| `BLOGFLOW_SITE_BASE_URL` | Canonical site URL | `http://localhost:8080` | All patterns |
| `BLOGFLOW_CACHE_ENABLED` | Enable/disable render cache | `true` | All patterns |
| `BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT` | Per-IP webhook budgets per minute (rejected and verified, counted separately) | `10` | Webhook patterns (3, 4) |
| `BLOGFLOW_FEED_TYPE` | Feed format: `atom` or `rss` | `atom` | All patterns |
| `OTEL_TRACES_EXPORTER` | Enable OTel tracing (set to `otlp`) | *(disabled)* | All patterns |
| `OTEL_METRICS_EXPORTER` | Enable OTel metrics bridge (set to `otlp`) | *(disabled)* | All patterns |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTLP collector/backend URL | — | All patterns |
| `OTEL_SERVICE_NAME` | Service name in traces/metrics | `blogflow` | All patterns |

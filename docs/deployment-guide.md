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
- [Content repository rules](#content-repository-rules)
- [Server timeout rules](#server-timeout-rules)
- [Static asset rules](#static-asset-rules)
- [Content-Security-Policy rules](#content-security-policy-rules)
- [Metrics exposure rules](#metrics-exposure-rules)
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
| K8s webhook + poll | `webhook` | GitHub push webhook, and a pull by itself after `sync.poll_interval` ([details](#webhook-with-poll_interval)) | Instant on the pod that receives the push; within `poll_interval` plus the pulls before and after it on the others | 1+ | Ingress (webhook) + egress (git clone) |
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
A directory with such a file that you create in or move into the content directory
also triggers a reload. A link to a directory, or a directory with an ignored name such
as `node_modules`, `vendor` or `dist`, starts no reload.
Moving a whole directory that holds such a file out of the content directory also
triggers a reload, and its posts answer `404` afterwards — including moving it to the
Trash in a file manager. Renaming a directory that has subdirectories needs no restart,
also on Linux.

If the content directory itself is a link, BlogFlow follows it when it starts and
watches the directory it leads to, and the start log names both. Replacing that link
later needs a restart. A link that git-sync manages belongs to the
[sidecar strategy](#pattern-2-kubernetes--git-sync-sidecar), which follows its swaps.

If a reload fails, the previous content stays online, and BlogFlow tries again when the
next change to a watched file arrives — a `.md`, `.html`, `.css` or `.yaml` file, not a
temporary or swap file — or when it restarts.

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
        Vol -- "checks the link<br/>every second" --> BF["BlogFlow<br/>(sidecar mode)"]:::primary
    end

    BF --> Svc["K8s Service<br/>:8080"]:::muted
```

**How it works:** [git-sync](https://github.com/kubernetes/git-sync) runs beside
BlogFlow and checks the git remote at a fixed interval, every 60 seconds in the
configuration below. It puts each new commit into a new directory, called a checkout. Then it points a
symbolic link, `/data/content/current`, at that directory. You pass this link to
BlogFlow with `--content`. The `sidecar` strategy checks every second where the link
leads. When it leads to a new commit, BlogFlow reads the posts, pages, static files and
templates from there. You do not need to restart it.

This needs a BlogFlow version after 0.5.0 and all the settings in
[Key Sidecar Excerpt](#key-sidecar-excerpt). Do not use these settings with 0.5.0 or
older. After a push, those versions show an empty site, or they keep showing the old
content, including posts that you removed, until you restart them. If you have to go back
to one of those versions, follow "Before every rollback" in
[Repository URL rules](#repository-url-rules).

**Why choose this pattern:**
- No inbound webhook needed — ideal for restricted networks or air-gapped clusters
- git-sync is a mature, well-tested Kubernetes-native tool
- BlogFlow never needs git credentials — git-sync handles authentication
- Clean separation of concerns: git-sync manages git, BlogFlow manages content

### Quick Start

The example manifests (Deployment, Service, ConfigMap, Namespace) are in
[`examples/k8s/sidecar/`](../examples/k8s/sidecar/).

> **The example and the Helm chart do not show your repository yet.** They start
> BlogFlow without `--content` and install version 0.1.0, so the site shows only
> BlogFlow's built-in pages
> ([#387](https://github.com/khaines/blogflow/issues/387),
> [#383](https://github.com/khaines/blogflow/issues/383),
> [#422](https://github.com/khaines/blogflow/issues/422)). Change the example as
> described here.

1. Copy the directory `examples/k8s/sidecar/`.
2. In `deployment.yaml`, change the pod to match the
   [excerpt below](#key-sidecar-excerpt). Keep the ports, the resource
   limits, the other probes and the other volumes. In `readinessProbe`, change the path to
   `/readyz?strict=true`, so that a pod without posts gets no visitors.
3. In `configmap.yaml`, replace the whole `site.yaml` with the one under
   [Config](#config-siteyaml-1).
4. Apply your copy:

   ```bash
   kubectl apply -k ./your-copy/
   ```

5. For a private repository, create the secret as described under
   [Authentication setup](#authentication-setup). The pod waits until the secret exists.

### Key Sidecar Excerpt

This is the part of the pod that matters for the sync. Use all of it together.

```yaml
# spec.template.spec of the Deployment
spec:
  # BlogFlow and git-sync do not use the Kubernetes API.
  automountServiceAccountToken: false

  securityContext:
    runAsUser: 65532
    runAsGroup: 65532
    fsGroup: 65532
    runAsNonRoot: true
    seccompProfile:
      type: RuntimeDefault

  initContainers:
    # Fetches the repository once, so that the link exists when BlogFlow starts.
    - name: git-sync-init
      image: registry.k8s.io/git-sync/git-sync:v4.4.0
      args:
        - --repo=https://github.com/your-org/blog-content.git
        - --ref=main
        - --root=/data/content
        - --link=current
        - --period=60s
        - --stale-worktree-timeout=10s
        - --one-time
      env:
        - name: GITSYNC_USERNAME
          value: "x-access-token"
        - name: GITSYNC_PASSWORD
          valueFrom:
            secretKeyRef:
              name: blogflow-git-credentials
              key: token
      securityContext:
        readOnlyRootFilesystem: true
        allowPrivilegeEscalation: false
        capabilities:
          drop: ["ALL"]
      volumeMounts:
        - name: content
          mountPath: /data/content
        - name: tmp-gitsync
          mountPath: /tmp

  containers:
    - name: blogflow
      # Replace <version> with a version after 0.5.0.
      image: "ghcr.io/khaines/blogflow:<version>"
      args:
        - --content=/data/content/current   # the link, not /data/content
        - --config=/data/config
      env:
        - name: BLOGFLOW_SYNC_STRATEGY
          value: "sidecar"
      securityContext:
        readOnlyRootFilesystem: true
        allowPrivilegeEscalation: false
        capabilities:
          drop: ["ALL"]
      volumeMounts:
        - name: content
          mountPath: /data/content
          readOnly: true
        - name: config
          mountPath: /data/config
          readOnly: true
        - name: tmp
          mountPath: /tmp

    # Fetches new commits for as long as the pod runs.
    - name: git-sync
      image: registry.k8s.io/git-sync/git-sync:v4.4.0
      args:
        - --repo=https://github.com/your-org/blog-content.git
        - --ref=main
        - --root=/data/content
        - --link=current
        - --period=60s
        - --stale-worktree-timeout=10s
        - --max-failures=-1
      env:
        - name: GITSYNC_USERNAME
          value: "x-access-token"
        - name: GITSYNC_PASSWORD
          valueFrom:
            secretKeyRef:
              name: blogflow-git-credentials
              key: token
      securityContext:
        readOnlyRootFilesystem: true
        allowPrivilegeEscalation: false
        capabilities:
          drop: ["ALL"]
      volumeMounts:
        - name: content
          mountPath: /data/content
        - name: tmp-gitsync
          mountPath: /tmp

  volumes:
    - name: content
      emptyDir: {}
    - name: config
      configMap:
        name: blogflow-config
    - name: tmp
      emptyDir:
        medium: Memory
        sizeLimit: 64Mi
    - name: tmp-gitsync
      emptyDir:
        medium: Memory
        sizeLimit: 64Mi
```

For a public repository, remove `GITSYNC_USERNAME` and `GITSYNC_PASSWORD` from both
git-sync containers. For a private one, keep both: git-sync does not start with a
password but no username.

| Setting | Why you need it |
|---|---|
| `--content=/data/content/current` | BlogFlow follows this link. The path is `--root` plus `--link` of git-sync. A content repository without `--content` refuses the start ([Content repository rules](#content-repository-rules)) |
| `BLOGFLOW_SYNC_STRATEGY=sidecar` | Only this strategy follows the link |
| `--link=current` | Gives the link a fixed name. Without it, the link has the name of your repository |
| `--stale-worktree-timeout=10s` | Keeps the old commit on disk until BlogFlow has changed to the new one. Without it, static files can be missing for about a second after a push |
| `--max-failures=-1` | git-sync tries again when it cannot reach the git remote. Without it, git-sync stops at the first failed sync |
| Init container with `--one-time` | Creates the link before BlogFlow starts. It has no `--max-failures`, so a wrong URL or credential shows at once as a failed init container |

#### What BlogFlow follows

- **The next commit.** BlogFlow follows the link to a directory in the same place whose
  name is another full commit hash. If the link leads anywhere else, or nowhere, the old
  posts and pages stay online. BlogFlow tries again until the link is right.
  If you switch a link yourself, to directories with other names, restart BlogFlow after
  each switch.
- **Links in `--content`, `--theme` and `--config`.** BlogFlow follows links in all three
  paths, under the same rules: another full commit hash in the same place, or nothing. A
  path that goes through a link that leads to no checkout keeps the directory it has at
  startup: restart BlogFlow after each switch. Keeping the config and theme directories
  outside the git-sync directory, as in the excerpt, is the simpler setup. You can keep
  templates and static files in your content repository, in `templates/` and `static/`.
  Following a link in `--theme` or `--config` needs a version after 0.6.0: 0.6.0 and older
  read those two paths only when they start.
- **Also a subdirectory.** If your content is in `docs/` in the repository, use
  `--content=/data/content/current/docs`. This directory must exist in every commit.
  Otherwise the old posts stay online, including posts that you removed. Git does not keep
  an empty directory, so keep a file in it, such as `docs/.gitkeep`.
- **The checkout can supply the configuration too.** A `--config` path inside a followed
  link is read from the new checkout on the next reload, so settings that apply on reload
  (`site.title`, `site.base_url`, `site.homepage`, `feed.type` and `feed.items`, the search tunables)
  change without a restart. Settings fixed at startup keep their startup values until the
  process restarts, and a reload logs a warning saying so when they differ: `server.port`,
  `server.ops_port`, `server.ops_host`, `server.metrics_public`, `server.private_health`,
  `server.trusted_proxy_cidrs`, the timeouts, the Content-Security-Policy (`server.csp.*`),
  `server.tls_terminated`, `server.hsts_max_age`, `server.cross_origin_resource_policy`,
  the sync strategy and its settings, and the webhook settings including its secret.
  `feed.enabled` is fixed at startup too: the `/feed.xml` route is registered once, and the
  feed link in the pages follows the value the router was built with, so a reload that
  changes `feed.enabled` logs `feed.enabled change ignored until restart` until a restart
  applies it. A change to `site.base_url` still does not recompute the Content-Security-Policy header:
  the policy is composed once at startup, so `upgrade-insecure-requests` does not follow a
  `site.base_url` change until BlogFlow restarts. `content.posts_dir`, `content.pages_dir` and
  `content.summary_length` are read once at startup and also need a restart: a reload that
  changes one logs `content.<name> change ignored until restart` — for example
  `content.posts_dir change ignored until restart` — and keeps the startup value. A different
  spelling of the same directory, `posts` against `posts/`, is not a change.

Paths in `site.yaml` start at the directory in `--content`. Write `posts_dir: posts`, not
`posts_dir: current/posts`.

With the `sidecar` strategy, BlogFlow does not create the directories in `--content`,
`--theme` and `--config`. If one of them does not exist when BlogFlow starts, BlogFlow logs
a line such as `content directory not found` and exits. In Kubernetes, the init container
creates the link in time. With Docker or Compose, run git-sync once before BlogFlow, or give
the BlogFlow container a restart policy.

If `--config` goes through git-sync's link, set the strategy with `BLOGFLOW_SYNC_STRATEGY`
and not only in `site.yaml`: BlogFlow cannot read that file before the link exists, and it
would create a directory where git-sync needs its link.

### Check an update

After a push, look for this line in the BlogFlow log:

```
level=INFO msg="sidecar sync: content updated" dir=/data/content/current revision=4b825dc642cb6eb9a060e54bf8d69288fbee4904
```

`revision` is the commit that the site now shows. After a problem, the line is
`sidecar sync: working again, content updated`. After a start of BlogFlow, it is
`sidecar strategy started`. When `--content` leads to a git-sync checkout, both also have
`revision`. If the start line has no `revision`, `--content` did not lead to a git-sync
checkout. BlogFlow then does not follow a link in this path: restart it after each switch.
The line also follows a switch of a followed link in `--theme` or `--config` alone; its
`revision` is the content checkout's commit, and does not change then.

With `poll`, and with `webhook` when BlogFlow pulls (a puller is wired), the line after a push is
`poll sync: content updated` or `webhook sync: content updated`, and it carries the same
`revision`: the commit that the pod that ran the pull now shows. Without a puller, a delivery
logs `webhook delivery accepted` with no `revision`, and the gauge still updates when the rescan
succeeds. Another replica can show an earlier commit until it pulls
([Sync pull health](#sync-pull-health)). The `already up to date` line has no `revision`.

If the update line does not appear after a push, check the git-sync log first: it shows
whether git-sync has fetched your commit. Then look for one of these lines in the BlogFlow
log:

| Log line | What it means | What to do |
|---|---|---|
| `sidecar sync: cannot follow the link` with `reason="no such file or directory"` | The link leads nowhere, or the directory in `--content`, `--theme` or `--config` is not in the new commit. The line names the path that failed with `flag=--content`, `--theme` or `--config`, and the update is held back until it exists again | Check the git-sync log. If the path names a subdirectory, such as `docs/`, check that the new commit has it. If it is missing, add a file to it, such as `docs/.gitkeep`, and push — the same fix works for a missing `--theme` or `--config` directory. BlogFlow continues by itself when the directory exists |
| `sidecar sync: cannot follow the link` with `reason="link does not lead to a git-sync checkout in the same place as at startup"` | Something other than git-sync changed the link, or the git-sync settings changed. The line names the path that failed with `flag=--content`, `--theme` or `--config` | Check where the link leads. If that is correct, restart BlogFlow: when it starts, it accepts the directory that the link leads to. If it is not correct, do not restart BlogFlow, because a restart accepts that directory too. Find out what changed the link first |
| `sidecar sync: cannot follow the link` with `reason="permission denied"` | BlogFlow may not read the new directory. The line names the path that failed with `flag=--content`, `--theme` or `--config` | Give UID 65532 permission to read and to enter it |
| `sidecar sync: content reload failed` | A file in the new commit stops the update, for example because two posts have the same slug, or the directory in `--content` is not found or is not a directory | Correct the file that `err` names, and push again. If `err` names the directory in `--content` as not found or is not a directory, check the content volume and restore that directory. If `err` contains `disappeared during the scan` or names that directory, wait: BlogFlow tries again about every 30 seconds, and logs `sidecar sync: working again, content updated` when it succeeds. If it does not succeed, check the content volume |
| `theme reload failed` | `templates/base.html` or a file in `templates/partials/` has an error, a template cannot be read, or BlogFlow cannot follow a link under `templates/`. The new posts are online with all the old templates | Correct the file that `error` names, and push again. Do not restart BlogFlow before that, because it does not start with this error |
| `page template failed to parse` | Another template in the new commit, such as `post.html` or `list.html`, has an error. The new posts are online, but every page that uses this template answers 500 | Correct the file that `template` names, and push again |

BlogFlow repeats the first four lines once an hour while the problem lasts. The last two
lines do not stop an update, so `content updated` appears too. Look for them after every
change to a template. See also
[Template errors](theme-development.md#template-errors).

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
| `tmp` | `emptyDir` (Memory) | BlogFlow | BlogFlow | Go temp files in RAM |
| `tmp-gitsync` | `emptyDir` (Memory) | git-sync | git-sync | git-sync temp files in RAM |

The content volume is an `emptyDir` shared between both containers. git-sync
writes to it; BlogFlow mounts it as `readOnly: true`. Using `emptyDir` instead
of a PVC is intentional — git-sync fully repopulates it on startup, so there is
nothing to persist across pod restarts.

### Removing a post

To take a post offline, delete its file from the content repository and push. Remove its
images and other static files in the same way. The steps below need a version after 0.5.0 and
all the settings in [Key Sidecar Excerpt](#key-sidecar-excerpt). For v0.5.0 and older, see "Before every rollback" in
[Repository URL rules](#repository-url-rules).

1. **Check the log of every pod.** Each pod logs a line with `revision=` and the
   commit that it serves, when it starts and each time it has published a push. The newest one must be the commit that
   removed the post, or a later one:

   ```bash
   kubectl logs -n blogflow -l app.kubernetes.io/name=blogflow -c blogflow \
     --tail=-1 --prefix | grep 'revision='
   ```

   Save this line if you may have to show when the post went offline.
2. **Open the old addresses.** `/posts/<slug>` must answer `404`, and so must the static files
   that you removed. If BlogFlow has a built-in file with the same name, such as
   `/static/css/main.css`, you see that file instead.
3. **Purge the whole CDN cache.** Browsers and proxies may also keep the feed and the sitemap
   for one hour. Feed readers and search engines can keep their copies for longer.

**If the new revision does not appear, the post is still online.** Look for a warning or an
error in BlogFlow's log, and correct its cause as described under
[Check an update](#check-an-update). BlogFlow then tries again by
itself. If there is none, read git-sync's log: BlogFlow does not notice when git-sync cannot
fetch. Deleting files on the volume does not help, because BlogFlow keeps the posts in memory.
To take the post offline without waiting, first restart BlogFlow. Each new pod fetches the
newest commit before it starts:

```bash
kubectl rollout restart deployment/blogflow -n blogflow
```

If the new pods do not become ready, the old pods stay and still show the post. Then stop all
pods. This takes the whole site offline:

```bash
kubectl scale deployment/blogflow --replicas=0 -n blogflow
```

If `--theme` or `--config` also goes through git-sync's link, the same rules apply to a
template or a file there: BlogFlow follows the switch, and the old files stay in use until
it can (see [What BlogFlow follows](#what-blogflow-follows)). This needs a version after
0.6.0; with 0.6.0 and older, restart BlogFlow after each switch.

**Offline is not erased.** git-sync keeps the replaced checkout on the volume for a while
(`--stale-worktree-timeout`). BlogFlow does not serve it. The history of your repository also
still contains the post. To erase it, rewrite the history upstream and then delete the pods:
their `emptyDir` volumes, with git-sync's copies, are deleted with them. Handle forks, clones
and backups separately.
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

Change **both** git-sync containers, `git-sync-init` and `git-sync`:

1. Remove `GITSYNC_USERNAME` and `GITSYNC_PASSWORD`.
2. Change `--repo`, and add the two `--ssh-…` arguments. Keep all the other arguments.
3. Add the `git-ssh` mount. Keep the other mounts.
4. Add `runAsUser: 65533` to the `securityContext` of both git-sync containers, and keep its
   other lines. SSH works only with a user that the git-sync image knows. BlogFlow keeps UID
   65532.

```yaml
args:
  - --repo=git@github.com:your-org/blog-content.git
  - --ssh-key-file=/etc/git-secret/ssh-key
  - --ssh-known-hosts-file=/etc/git-secret/known_hosts
volumeMounts:
  - name: git-ssh
    mountPath: /etc/git-secret
    readOnly: true
```

Add the volume to the pod:

```yaml
volumes:
  - name: git-ssh
    secret:
      secretName: blogflow-git-ssh
      defaultMode: 0400
```

### Security notes

- All containers run as UID 65532 (nonroot) with all capabilities dropped. With an SSH key, the git-sync containers run as UID 65533 (nonroot).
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
>
> Set the image tag in `deployment.yaml` to a version after 0.5.0. The default, 0.1.0, does
> not know `sync.repo` and does not start with this ConfigMap. 0.5.0 starts, but it fetches
> the repository only when it starts, not after a push.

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
          # exits at startup with the ERROR that names --content (see Content
          # repository rules).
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
# Generate a strong webhook secret (min 32 bytes)
WEBHOOK_SECRET=$(openssl rand -hex 32)

kubectl create secret generic blogflow-webhook-secret \
  --from-literal=webhook-secret="$WEBHOOK_SECRET" \
  -n blogflow

kubectl create secret generic blogflow-secrets \
  --from-literal=git-token=ghp_YourTokenHere \
  -n blogflow
```

If you deploy with `kubectl apply -k examples/k8s/webhook/`, put the webhook secret in
`secret.yaml` instead of using the first `kubectl` command. Otherwise `apply` replaces your
secret with the placeholder from that file, and BlogFlow does not start. That Deployment
reads no git token: for a private repository, add the `BLOGFLOW_GIT_TOKEN` entry shown above.

### Config (site.yaml)

```yaml
site:
  title: "My Blog"
  base_url: "https://blog.example.com"

server:
  tls_terminated: true
  hsts_max_age: 63072000
  # Your ingress controller's pod addresses, so allowed_ips and per-IP
  # webhook budgets see the real client. First make the ingress remove the
  # headers named in Client IP resolution. If this has to be a pod range,
  # pair it with the NetworkPolicy below so only the ingress controller can
  # reach BlogFlow; otherwise any pod could choose client_ip and request_id.
  # trusted_proxy_cidrs:
  #   - 10.244.0.0/16

sync:
  strategy: "webhook"
  # repo and branch are restart-scoped: a runtime config reload applies them to
  # the handlers but not to the pull target, and logs a WARN that says so.
  # repo: "https://github.com/your-org/your-content.git"
  # branch: "main"
  # poll_interval: "5m"   # also pull without a delivery: see Webhook with poll_interval
  webhook:
    path: "/api/webhook"
    branch_filter: "main"     # the same branch as sync.branch
    allowed_events:
      - push
    rate_limit: 10            # per client IP per minute: N rejected + N verified deliveries
```

**Set `sync.branch` and `sync.webhook.branch_filter` to the same branch.** Both are `main` by
default, so if your content is on another branch, set both. If `branch_filter` is set and
differs from the branch BlogFlow pulls — the `--content-branch` value if you set it, otherwise
`sync.branch` — BlogFlow starts no pull for a push to that branch. In the webhook strategy,
when BlogFlow pulls from git, it logs one WARN at startup, `sync.webhook.branch_filter differs
from the branch BlogFlow pulls`, with the value of each, and the WARN's `effect` field says
what that means in your setup. Without `sync.poll_interval`, a push to the pulled branch starts
no pull, so the site shows it only after a restart or a delivery that starts a pull. With
`sync.poll_interval`, a push to the pulled branch starts no pull; BlogFlow picks it up on the
next pull on `sync.poll_interval` that succeeds, which can be more than one interval later. The
interval counts from the end of the last run, a pull and its rescan, so a push that arrives
while BlogFlow is pulling waits longer, and a failed pull is followed by another pull one
interval later. A push to `branch_filter` starts a pull of the pulled branch too, when
`allowed_events` allows `push` and the verified budget has room. The metric
`blogflow_webhook_requests_total{outcome="branch_skipped"}` counts a delivery that the branch
filter skips. Without `sync.poll_interval`, correcting `branch_filter` is what lets a push to
the pulled branch start a pull; with it, correcting `branch_filter` is optional, because the
pull on the interval publishes such a push once a pull succeeds. 0.6.0 and older log no
warning for it.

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
  -H "X-GitHub-Event: push" \
  -H "X-Hub-Signature-256: sha256=$SIG" \
  -d "$BODY" \
  https://blog.example.com/api/webhook
```

A `200` means the delivery was **accepted**, not that the content is live. The
pull runs afterwards, on BlogFlow's worker. Confirm it with a log line that has
`trigger=webhook` (0.6.0 does not write this field) and says `webhook sync:
content updated`, or `webhook sync: already up to date` if an earlier pull
already brought the commit.

### Webhook status codes

| Response | Meaning |
|---|---|
| `200 ok` | Accepted; the pull and rescan are queued. Check `webhook sync:` logs or `blogflow_sync_pull_total` for the outcome |
| `202 <ref> (no action)` | The signature is valid, but the push was not to the branch in `sync.webhook.branch_filter`. If `<ref>` is your content branch, correct `branch_filter` |
| `400` | The body could not be read, or the payload is not valid JSON (so the branch filter cannot be evaluated) |
| `401` / `403` | Missing or invalid signature, source IP not in `allowed_ips`, or event type not allowed |
| `405` | A method other than `POST` reached the webhook path (the router normally answers this first) |
| `413` | Body larger than `max_body_size` |
| `429` | Per-client-IP budget exhausted (rejected or verified budget; the `outcome` label says which) |
| `500 reload failed` | Only reachable when **no puller is wired** (`sync.repo` is not set, or the git puller could not be built, for example the credentials could not be loaded); the synchronous rescan failed. With a puller wired the rescan failure is reported in the logs and in `blogflow_sync_pull_total{outcome="reload_failed"}`, never as a 5xx |

### Volume strategy

| Volume | Type | Access | Purpose |
|---|---|---|---|
| `content` | PVC (`ReadWriteOnce`) | Read-write | go-git clone/pull target |
| `config` | `ConfigMap` | Read-only | `site.yaml` |
| `tmp` | `emptyDir` (Memory) | Read-write | Temp files in RAM |

The content volume uses a PVC (not `emptyDir`) so that cloned content survives
pod restarts. On startup, go-git detects the existing `.git` directory and
pulls instead of re-cloning.

A failed pull never takes the site's content offline: the checkout keeps
serving templates, static files and media **until the next successful sync**:
after the next delivery or, with `sync.poll_interval`, when BlogFlow next pulls
by itself. Without `sync.poll_interval`, a failed webhook sync is **not retried
automatically**: push again, re-run the Deploy Content workflow, or use
**Redeliver** in GitHub's webhook settings. To let BlogFlow try again by itself,
set [`sync.poll_interval`](#webhook-with-poll_interval). GitHub's delivery log shows success
even when the pull failed, because the delivery was accepted before the pull ran;
check the `webhook sync:` log lines or
`blogflow_sync_pull_total{outcome="pull_failed"}` instead. The configured
`sync.repo` URL is always the source of content, so a repository that moves or
is renamed is adopted on the next fetch. Credentials saved in `.git/config` by
an older clone are not sent to a different URL: set `BLOGFLOW_GIT_TOKEN`
for the new remote. If a sync still does not converge (for example the
new remote has an unrelated history that the configured `sync.branch` cannot
resolve), fall back to the manual step below.

Sync failures are classified exactly once. An automatic re-clone runs only for
local repository state that a fresh clone actually repairs:

* a `.git` directory that cannot be opened, or a `HEAD` that cannot be read;
* a local repository that has lost its remote configuration (`.git/config`);
* local refs or objects that the fetch itself cannot read.

Everything else is reported, and the checkout stays in place. This includes transport,
DNS and authentication failures, a remote that is down, a `sync.branch` that does not exist
on the remote (the error text says "check `sync.branch`"), and any failure after the fetch,
such as a full disk. Content deleted upstream then stays online until a sync succeeds. A
**corrupt or missing object store is not repaired by a re-clone** either. The next fetch can
download missing objects again. If the error comes back, use the procedure under
[Recovering from an interrupted re-clone](#recovering-from-an-interrupted-re-clone).
[BlogFlow overwrites the content directory](#blogflow-overwrites-the-content-directory) says
what a sync does to your files.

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
  clone. You create this claim yourself, also with the
  [Helm chart](#helm-chart-installation). If the claim already exists,
  resize it before upgrading; expanding a bound claim requires
  `allowVolumeExpansion` on the StorageClass. Without the headroom a re-clone
  fails with `ENOSPC` while staging: the checkout is kept and still served, but
  it stays stale. BlogFlow then backs repeated download failures off instead of
  retrying on every sync: the next attempt comes one minute after the failed
  one, doubling with each further failure to a cap of one hour, and the log
  names the next attempt (the "no space left on the content volume" warning
  carries on). Restart BlogFlow to retry at once. A download that fails at the
  start backs the first worker attempt off by up to a minute; that is intended.
* **`emptyDir` (the chart default when `persistence.content.enabled` is false)** —
  the doubling is charged to node ephemeral storage, which has no separate
  knob in that shape. Set `resources.requests.ephemeral-storage` to at least 2×
  the clone so the scheduler accounts for it, and use a claim instead for
  repos above a few hundred MiB. Do not use an `emptyDir` `sizeLimit`: going
  over it evicts the pod, possibly in the middle of a swap.

One residual to know about: a swap that fails and is rolled back returns an
error, so no content reload runs for it. A page that was cached as "missing"
during that window keeps resolving to the embedded defaults until the next sync
that publishes content, or a restart. Restarting the pod is the quickest fix.

#### BlogFlow overwrites the content directory

If `sync.repo` is set, BlogFlow resets the content directory to the newest commit of
`sync.branch`:

* at the first successful fetch after every start;
* at every new commit that BlogFlow fetches (with `watch` or `sidecar`, it fetches only at
  its start);
* at the next successful fetch after an update that failed, or that left entries that
  BlogFlow could not remove.

This repairs a checkout that a kill, a crash or a full disk left half-updated. It also
undoes your own edits and deletes files that are not in the repository or are outside
`sync.sparse_dirs`, even if `.gitignore` lists them. BlogFlow does not check out submodules,
and it also deletes files inside their directories. Do not use a clone that you work in as
the content directory. Between the resets, BlogFlow does not check the files.

To remove a post, delete it in the repository. If you delete only the file in the content
directory, BlogFlow brings it back at the next reset.

While pulls fail, the old content stays online, **including posts that you have removed in
the repository**, and the log contains `pull failed`. If a kill, a crash or a full disk
interrupted an update, the site can show a mix of old and new content. Correct the cause.
With `poll`, and with `webhook` and `sync.poll_interval`, BlogFlow then tries again by
itself. With `webhook` and no `sync.poll_interval`, push again, redeliver, or restart
BlogFlow. With `watch` or `sidecar`, restart it.

With `poll` and `webhook`, BlogFlow ends a pull when the Git server has sent no data for
2 minutes, and after at most 10 minutes in total. Until the pull ends, the log can show nothing,
a new push waits too, and a removed post stays online.

With `poll` and `webhook`, removed posts also stay online while BlogFlow cannot read the new
content, for example because two posts have the same slug. The log then contains
`rescan failed` or `panicked`. Correct the cause that the log names, and push if it is in the
repository. With `webhook` and no `sync.poll_interval`, redeliver if you did not push:
BlogFlow does not try again by itself.

To check that a removed post is offline, open its address on every replica: it must answer
`404`, and so must the images that you removed with it. The public address is not enough with
several replicas, because one can be up to date while another still shows the post. Do not
rely on the log alone: a `content updated` line names the commit that its pod shows in `revision`,
but another replica can still show the post. With
`sync.poll_interval`, BlogFlow can also publish the removal before the delivery arrives, and
then logs `already up to date` for the delivery. If you use a CDN, purge its whole cache when
every replica answers `404`.

If you cannot wait, stop every replica of BlogFlow and purge the CDN's cache. This takes the
whole site offline. Do not rely on a restart: if the pull at the start fails, or an earlier
update stopped before it deleted the file, the post can still be online after the restart.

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
engine logs one warning per process — "found .blogflow-* paths this engine did
not create (for example committed by the content repo, or left by a crash); they
are never served and are left in place" — and carries on syncing. A warning that
names a `.blogflow-*` directory the content repo does **not** contain is
leftover engine state from a crash inside a removal: it is never served, and the
procedure below reclaims it at a convenient time.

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
| Sync logs `swap record names a holding dir that is not there` | Only tampering, or a power loss on a filesystem without ordered metadata, reaches this state; the engine cannot produce it | None: no live name was deleted, the record and the staging dir are dropped, and the sync continues. Check for tampering or a power loss |
| Sync logs `could not restore the previous checkout parked by an interrupted re-clone` | The engine could not move the parked entries back over the live ones; it keeps the parked checkout and attempts no clone | Sync stops for this content directory until it is worked on by hand: use the procedure above |
| A warning names a `.blogflow-*` directory that is not in the content repo | Leftover engine state from a crash inside a removal | Never served. The procedure above reclaims it when convenient; nothing is wrong with the running site |
| `.blogflow-*` directories keep coming back | Re-clone fails repeatedly (remote down, auth, `ENOSPC`) | Fix the underlying sync failure; check the `gitops.reclone` span and the log lines named above |
| The repo itself contains `.blogflow-*` paths | The one-per-process warning names the paths: "found .blogflow-* paths this engine did not create (for example committed by the content repo, or left by a crash); they are never served and are left in place". They are hidden and left alone, and the sync continues | Remove them upstream if they are unexpected. Nothing is served from them |
| Sync errors mention `check sync.branch` | The branch in `sync.branch` does not exist on the remote. An existing site keeps its current content and gets no updates | Correct `sync.branch` and restart BlogFlow; no volume work needed |
| Sync errors contain `gitops: reset` | BlogFlow fetched the content but could not update the content directory. The site can show a mix of old and new content. Exception: in a log line with `action=cleanup_incomplete`, the update worked, but BlogFlow could not remove the entries that the error names. The site can still show them, including a page that you removed | For the exception, remove the named entries, or give BlogFlow's user write access to them and to the directory that they are in. Move a mount point out of the content directory. BlogFlow tries again at the next pull (with `watch` or `sidecar`, at the next start). Otherwise: correct the cause that the error names first, directly after `gitops: reset` and the directory, then restart BlogFlow. `no space left on device`: free space on the disk or enlarge the volume, then restart BlogFlow to retry at once; otherwise the log names the next attempt. `permission denied`: give BlogFlow's user (65532 in the container image) read and write access to the path in the error and to the directory that it is in. If that path is `lost+found`, use a subdirectory of the volume as the content directory. If it is a file that is not in the repository, BlogFlow then deletes it: copy it first if you need it. `device or resource busy` or `read-only file system`: if the path in the error is a mount point or on a mount inside the content directory, move that mount out of it, and do not empty the volume. If the content volume itself is read-only, make it writable. `invalid path` or `directory not found`: a file or directory name is not allowed, such as `.GIT` or `aux.md`. If it is in the repository, rename it there and push. If it is only in the content directory, delete it there and restart BlogFlow. Do not empty the volume: if the name is in the repository, a new clone fails too. For any other cause, or if the error comes back, use the procedure above |
| Auth failures after changing `sync.repo` | Credentials stored only in `.git/config` are not forwarded to the new URL (the "sync.repo no longer matches" warning says so) | Configure `BLOGFLOW_GIT_TOKEN` for an `https://` URL, or an [SSH key](#ssh-key-requirements) for an SSH address; deleting the content directory is the last resort |
| Webhook pod shows no new content after a push | Either the pull failed (the delivery was still acked), or another replica received the delivery | Check the `webhook sync:` log lines and `blogflow_sync_pull_total`. With several replicas, see [Webhook with `poll_interval`](#webhook-with-poll_interval) |
| BlogFlow exits at startup with an ERROR that names `--content` | A content repository is set (`sync.repo`, `BLOGFLOW_SYNC_REPO` or `--content-repo`) and `--content` is not; BlogFlow does not clone into a directory that the site does not serve | Add `--content`; do not go back to 0.6.0 or older, which start in this setup and clone into an unserved `./content`. See [Content repository rules](#content-repository-rules) |
| Updates stopped, or the site shows only the built-in pages after a start, and a log line contains `did not finish within its time limit` | The Git server did not answer, or the download took too long. BlogFlow stops waiting after 2 minutes at startup, after 10 minutes in a later pull, and after 2 minutes of a server sending no data (the row below). Until then, new pushes wait too | Check the Git server and the network. With `poll`, and with `webhook` if `sync.poll_interval` is set, BlogFlow then tries again by itself. With `webhook` without it, push again or redeliver. With `watch` or `sidecar`, restart BlogFlow: it pulls only when it starts. If the download takes longer than 2 minutes, use `poll` or `webhook` and do not restart BlogFlow, because a later pull has more time. If it takes longer than 10 minutes, use [git-sync](#pattern-2-kubernetes--git-sync-sidecar) with a higher `--sync-timeout` in both its containers (default: 2 minutes) |
| A log line contains `the Git server sent no data for` | The Git server sent no byte for 2 minutes: it is down, overloaded, or it buffers the whole pack before sending — a server that computes a pack silently is silent during the compute and trips this limit, so a repository served that way needs [git-sync](#pattern-2-kubernetes--git-sync-sidecar). The limit is a constant, and the error text names it | BlogFlow ends the pull, keeps the existing checkout, and tries again by itself with `poll`, and with `webhook` if `sync.poll_interval` is set. With `webhook` without it, push again or redeliver. With `watch` or `sidecar`, restart BlogFlow. Check the Git server and the network |
| Sync fails with `the fetch received more data than the limit` | The remote sent more data than BlogFlow's cap allows — 256 MiB for the packfile, or 256 MiB for the whole connection over SSH — so the fetch stopped; the limit is a constant, and the error text names it | A repository whose fetched pack is larger than the cap cannot be synced by this engine: hold less in the content repository, or serve it another way. An existing checkout keeps serving and the next sync tries again; a first clone that fails leaves the site on the built-in pages (ERROR `there is no checkout to serve`) and is retried with back-off. See [Memory limit](#memory-limit) |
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

To switch to another branch, change `sync.branch` and, with the webhook strategy, also
`sync.webhook.branch_filter`. Then restart BlogFlow. The content volume can stay as it is.
Exception: if one branch name continues the other after a `/`, such as `foo` and `foo/bar`,
use the procedure above.

v0.6.0 and older keep serving the old branch after such a change: use the procedure above
there. If a newer version still shows the old branch or the old repository after the restart,
first correct any sync error in the log. If that does not help, use the procedure above.

### Removing a post

To take a post offline, delete its file from the content repository and push.
Remove its images and other static files in the same way. A delivery answered
`200` means the push was **accepted**, not that the content is live
([Webhook status codes](#webhook-status-codes)). What can delay a removal — a
failed pull, a file that cannot be read, a slow Git server — and the check that
a removed post is offline on every replica are described under
[BlogFlow overwrites the content directory](#blogflow-overwrites-the-content-directory);
this section is the procedure.

1. **Wait for the publish line.** The pod that ran the pull logs
   `webhook sync: content updated` with `revision=` naming the commit that
   removed the post, or a later one (the field needs a version after 0.6.0).
   Save the line if you may have to show when the post went offline.

   ```bash
   # Kubernetes
   kubectl logs -n blogflow -l app.kubernetes.io/name=blogflow -c blogflow \
     --tail=-1 --prefix | grep 'content updated'

   # Docker Compose
   docker compose logs blogflow | grep 'content updated'
   ```

   - If the delivery logs `webhook sync: already up to date — nothing to reload`
     instead, the commit is already online: an earlier delivery, or with
     `sync.poll_interval` a pull on the interval, published it first. The
     removal is live; still check step 2.
   - If the line is `webhook sync: pull failed — still serving the current
     content`, the removal is not online yet. With `sync.poll_interval`,
     BlogFlow tries again by itself; without it, nothing does — push again,
     redeliver, or restart BlogFlow. A download that keeps failing is backed off
     instead of retried on every sync ([Sync pull health](#sync-pull-health)).
   - With several replicas and no `sync.poll_interval`, only the pod that
     received the delivery pulls; the others serve the old content until a
     restart or a later delivery ([What does NOT work](#what-does-not-work)).
2. **Open the old addresses on every replica.** `/posts/<slug>` must answer
   `404`, and so must the static files that you removed. One replica can be up
   to date while another still shows the post, so with several replicas the
   Service's address is not enough. To check a single pod:

   ```bash
   # Kubernetes
   kubectl port-forward -n blogflow pod/<pod> 8080:8080
   curl -sI http://127.0.0.1:8080/posts/<slug>
   ```

   With Docker Compose, send the request to the container's port directly, and
   also through the proxy. The answer must be `404` and not a redirect: BlogFlow
   answers `404` directly, also with `server.tls_terminated: true` — it adds the
   `Strict-Transport-Security` header and never redirects; a redirect would come
   from your ingress or proxy.
3. **Purge the whole CDN cache.** Browsers and proxies may also keep the feed
   and the sitemap for one hour. Feed readers and search engines can keep their
   copies for longer.

**Offline is not erased.** After a successful sync, the working tree of each
content volume no longer holds the removed file, but the git objects in its
`.git` still do, and so does any snapshot or backup taken while it existed. The
history of your repository also still contains the post. To erase it: rewrite
the history upstream, then give every replica a fresh clone of the rewritten
history. With an `emptyDir`, delete the pod: the volume is discarded with it.
With a claim (PVC), use the procedure under
[Recovering from an interrupted re-clone](#recovering-from-an-interrupted-re-clone).
With Docker Compose, `docker compose down`, then `docker volume rm` the named
volume that `docker volume ls` lists for your project, then `docker compose up
-d`: BlogFlow clones fresh. Handle forks, clones and backups separately.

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
> logs, traces or `.git/config`. Write `?` and `#` in a password as `%3F` and
> `%23`. Do not put a token in the query string (`?access_token=…`): versions
> after 0.6.0 do not start with such a URL. Replace a token that you used this
> way ([rules](#repository-url-rules)). When BlogFlow logs a repository URL, it
> removes the username and password of an `https://` or `ssh://` URL, and every
> query and fragment. In `user@host:path`, it shows the user name only if it is
> `git`. In git errors, it replaces queries and fragments of full URLs.
> `?[REDACTED]` there does not mean that your URL holds a token: Git's first
> request over HTTPS has a query of its own. Other text from the Git server's
> answer can appear in an error unchanged. A repository URL that BlogFlow cannot
> prove safe (an scp-style remote carrying a password, or an unusual local path
> containing `@`) is shown as `[unparseable URL redacted]`. That redaction is
> display-only — it never
> changes what is fetched — so over-redacting an odd path costs readability,
> not correctness. A repository URL that fails the credential check is shown as
> `[refused URL redacted]`, which keeps nothing of the value: the host is not
> kept. When `BLOGFLOW_GIT_TOKEN` or an SSH key is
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
>   `BLOGFLOW_GIT_TOKEN`.

**Option B: SSH deploy key**

This needs a BlogFlow version after v0.5.0. It also needs two files, the
deploy key and a `known_hosts` file. [SSH key requirements](#ssh-key-requirements) says what
they must contain, and why the volume needs `defaultMode` and `fsGroup`.
Register the deploy key as read-only at your Git provider.

```bash
kubectl create secret generic blogflow-git-ssh \
  --from-file=ssh-key=/path/to/deploy_key \
  --from-file=known_hosts=/path/to/known_hosts \
  -n blogflow
```

Set `sync.repo` to the SSH address, for example `git@github.com:your-org/your-content.git`.
In the Deployment, remove `BLOGFLOW_GIT_TOKEN` if it is there. Add these lines, and keep all
the others:

```yaml
spec:
  template:
    spec:
      securityContext:
        fsGroup: 65532          # already set in examples/k8s/webhook
      containers:
        - name: blogflow
          env:
            - name: BLOGFLOW_GIT_SSH_KEY
              value: /etc/blogflow/ssh/ssh-key
            - name: SSH_KNOWN_HOSTS
              value: /etc/blogflow/ssh/known_hosts
          volumeMounts:
            - name: git-ssh
              mountPath: /etc/blogflow/ssh
              readOnly: true
      volumes:
        - name: git-ssh
          secret:
            secretName: blogflow-git-ssh
            defaultMode: 0400
```

If a NetworkPolicy limits egress, allow TCP 22 too: see [Security notes](#security-notes-2).

Apply the changed ConfigMap and Deployment in the same way as you deployed them. If that also
applies `secret.yaml`, the file must contain your real webhook secret: see [Secrets](#secrets).
The changed Deployment starts a new pod. Check its log, because the pod can become ready although
BlogFlow cannot pull. The log must contain `repository cloned successfully` or `repository
already up to date`. If it contains an error, look for it in the table under [SSH key
requirements](#ssh-key-requirements). If the error contains `did not finish within its time
limit`, the Git server has probably not answered: check that egress to TCP 22 is allowed. If the
pod restarts before either line appears, run `kubectl describe pod`. If it shows `OOMKilled`, see
[Memory limit](#memory-limit). Otherwise read the log from before the restart
(`kubectl logs --previous`). If it ends without an error, the startup probe has probably ended
BlogFlow. Check that `startupProbe` in your Deployment allows at least 4 minutes
(`failureThreshold: 120` with `periodSeconds: 2`): older manifests allow only 1 minute. BlogFlow
waits at most 2 minutes for the Git server and then logs an error, so with 4 minutes you see that
error if the server does not answer. If the pod still restarts without an error, BlogFlow needs
more time to unpack and write the content: raise `failureThreshold` further.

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
    do not use it up. A 429 here means that push was not applied. It goes online at the next
    accepted delivery, once the pull or rescan it starts succeeds, at a restart, at a manual
    redelivery (which can itself get a `429`) within GitHub's 3-day window, or, when BlogFlow
    pulls and `sync.poll_interval` is set, at a later pull on the interval that succeeds;
    GitHub does not automatically redeliver failed deliveries. Alert on
    `verified_budget_exceeded` and raise `rate_limit` if it fires.

    For requests that pass the signature check and are then refused, for their event, their
    payload or this budget, BlogFlow logs at most one WARN line per minute for each address and
    reason. The metric below counts all of them.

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
  puller is wired (`sync.repo` is not set, or the git puller could not be built,
  for example the credentials could not be loaded), because otherwise the
  rescan runs on the worker and reports there.
  Alert on `failure_budget_exceeded` to see sustained forgery attempts that
  are no longer logged. Once a source is over its budget, its rejections
  (including `forbidden_ip`) are counted as `failure_budget_exceeded`
  instead, so `forbidden_ip` stops rising while that source floods.
- **Deliveries are not replay-protected.** [Captured deliveries](#captured-deliveries)
  says what someone who captured one can and cannot do.
- **After a push that removes a post,** do not rely on the `200` or on a log line. Open the
  post's address on every replica: it must answer `404`
  ([what can delay it](#blogflow-overwrites-the-content-directory)). If the delivery got any
  other answer than `200`, or the pull or rescan failed, correct the cause. Without
  `sync.poll_interval`, then push again. With it, BlogFlow tries again by itself, and the
  post stays online until that succeeds. The content volume of each replica and the
  repository's history can still hold the post. The full procedure is under
  [Removing a post](#removing-a-post-1).
- Request body size is capped at 1 MB by default.
- Behind a reverse proxy, list the proxy in `server.trusted_proxy_cidrs` so per-IP
  budgets and `allowed_ips` see the real client address. The proxy must also remove some
  headers that visitors send: follow the steps in
  [Client IP resolution](#client-ip-resolution).
- Never put the webhook secret in `site.yaml`. Restart BlogFlow after you change the
  secret or another webhook setting. See [Webhook secret](#webhook-secret).
- Consider restricting webhook ingress to [GitHub's webhook IP
  ranges](https://api.github.com/meta) via NetworkPolicy or ingress annotations.
- Apply a NetworkPolicy that allows ingress to TCP 8080 only from the ingress
  controller and, if you set `server.ops_port`, to that port only from your scraper.
  Allow egress to DNS (UDP/TCP 53) and HTTPS (TCP 443), and to TCP 22 if the repository
  URL uses SSH. See the
  [Container Security Guide](engineering/container-security.md#network-policy) for a
  manifest, and read the steps above it before you apply it.

### High Availability (Multi-Replica Deployments)

#### Decision matrix

| Replicas | Recommended strategy | Update latency | Content staleness | Complexity |
|----------|---------------------|----------------|-------------------|------------|
| 1 | **Webhook** | Instant | None | Low — single container, no sidecar |
| 2+ | **Sidecar** ✅ | ≤ `--period` (default 60 s) | None — all pods converge | Low — git-sync is battle-tested |
| 2+ (sidecar not possible) | [Webhook with `poll_interval`](#webhook-with-poll_interval) | Instant on the receiving pod; within `poll_interval` plus the pulls before and after it on the others | Until each pod has pulled; longer while a pull or reload fails | Medium — an inbound endpoint, and a content volume for each pod |

#### What does NOT work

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

#### Webhook with `poll_interval`

This needs a version after 0.6.0. With `sync.strategy: webhook`, you can also set
`sync.poll_interval`. BlogFlow then pulls after a delivery, and also by itself when this time
has passed since the end of the last run.

- **With one replica,** BlogFlow tries a failed pull or reload again without a new delivery.
- **With several replicas,** those that did not receive the delivery follow the repository
  too. If you can use the [sidecar](#pattern-2-kubernetes--git-sync-sidecar), it is still the
  recommended strategy.

```yaml
sync:
  strategy: webhook
  repo: https://github.com/myorg/blog-content.git
  branch: main
  poll_interval: 5m   # at least 30s
```

Before you set it:

- **Give each pod its own content volume,** because each pod writes to it: see "Storage"
  [below](#kubernetes-considerations-for-multi-replica-deployments). With an `emptyDir`, there
  is nothing else to set. If you have one replica in a Deployment and its content volume is a
  claim (PVC), also set `strategy.type: Recreate`. Otherwise the old pod can pull into the
  claim while the new one starts. With `Recreate`, the site is down at every rollout until the
  new pod is ready, and it stays down if the new pod does not start.
- **Deliveries no longer decide when something is published.** BlogFlow publishes the newest
  commit of `sync.branch` by itself, as it already does at every start. This includes a commit
  whose delivery was refused, skipped or never sent, for example because you turned the webhook
  off. If you send the delivery only after a check, for example after a test run, do not set
  `poll_interval`. To hold a commit back, keep it out of `sync.branch`.
- **Each pod fetches on its own.** With `30s`, the interval alone causes up to 2,880 fetches a day
  for each pod. Check the limits of your Git host.

**After a push, the replicas can show different content** for up to `poll_interval` plus the
time of the pulls before and after it. While pulls or reloads fail on a replica, the old content
stays there without a time limit, including posts that you removed. If you redeliver, only one
pod receives it. [Check every replica](#blogflow-overwrites-the-content-directory), not the
address of the Service.

**Upgrade:** 0.6.0 and older ignore `poll_interval` with `webhook`. If it is already set,
BlogFlow starts to pull by itself after the upgrade. If you do not want that, remove it from
`site.yaml` and remove `BLOGFLOW_SYNC_POLL_INTERVAL` before you upgrade.

**Going back:** 0.6.0 pulls only when it starts and on the pod that receives a delivery, and
v0.5.0 only when it starts. If your readiness probe uses `/readyz?strict=true`, first read
[Choosing a Readiness Strategy](#choosing-a-readiness-strategy).

**Without `poll_interval`,** use one replica, or send the delivery to every pod yourself: a CI
step or CronJob can call the webhook endpoint of each pod (pod IPs, or a headless Service).

---

#### Kubernetes considerations for multi-replica deployments

- **Egress** — Each pod needs egress to the git remote. Ensure your
  NetworkPolicy allows HTTPS (TCP 443) outbound, or TCP 22 for an SSH address.
- **Auth** — Pass git credentials from a Kubernetes Secret: a token in `BLOGFLOW_GIT_TOKEN`, as in
  the [Key Webhook Excerpt](#key-webhook-excerpt), or an SSH key as a mounted file, as in
  [Authentication setup](#authentication-setup-1), Option B.
- **Storage** — For webhook multi-replica, use a StatefulSet so each replica
  gets its own PVC, or switch to `emptyDir` volumes (content is re-cloned on
  restart). The sidecar pattern already uses `emptyDir` by default.
- **Readiness probes** — Use the `/readyz` endpoint so traffic is not routed
  to pods that haven't completed their initial content load. The probe returns
  `200 OK` when ready and `503 Service Unavailable` during startup.
  [Choosing a Readiness Strategy](#choosing-a-readiness-strategy) says when to use
  `/readyz?strict=true`.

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

This example needs a version after v0.5.0: v0.5.0 does not pull when a webhook arrives.

### docker-compose.yml

```yaml
services:
  # BlogFlow runs as user 65532 and must be able to write to this volume. Docker
  # creates a new volume that belongs to root. This container changes the owner and
  # exits. It runs as root, so it has no network, no secrets and one capability.
  content-owner:
    image: busybox:1.37@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028
    command: ["chown", "65532:65532", "/data/content"]
    user: "0:0"
    network_mode: none
    read_only: true
    cap_drop:
      - ALL
    cap_add:
      - CHOWN
    security_opt:
      - no-new-privileges:true
    volumes:
      - blogflow-content:/data/content

  blogflow:
    image: ghcr.io/your-org/blogflow:latest   # pin by digest in production
    command: ["--content", "/data/content", "--config", "/data/config"]
    depends_on:
      content-owner:
        condition: service_completed_successfully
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
      # 90 % of the memory limit below (see "Memory limit")
      - GOMEMLIMIT=460MiB
    restart: unless-stopped
    read_only: true
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
    tmpfs:
      - /tmp:rw,noexec,nosuid,size=64m
    deploy:
      resources:
        limits:
          memory: 512M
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
  # allowed_ips and per-IP webhook budgets see the real client. BlogFlow
  # believes what this proxy sends, so keep the header_up lines in the
  # Caddyfile. Do not trust a whole Docker range: see Client IP resolution.
  trusted_proxy_cidrs:
    - 172.30.0.10/32

sync:
  strategy: "webhook"
  # Your content repository. Never put a token in this URL: use BLOGFLOW_GIT_TOKEN.
  repo: "https://github.com/your-org/blog-content.git"
  branch: "main"
  webhook:
    path: "/api/webhook"
    branch_filter: "main"          # the same branch as sync.branch
    allowed_events:
      - push
    rate_limit: 10
```

### Environment file

Create a `.env` file alongside `docker-compose.yml` (never commit this):

```bash
BLOGFLOW_WEBHOOK_SECRET=your-webhook-secret-min-32-chars
BLOGFLOW_GIT_TOKEN=ghp_YourTokenHere
```

Replace both placeholders. BlogFlow accepts the one for the webhook secret, because it is
long enough, but everyone can read it here. Create your own with `openssl rand -hex 32`.
If your content repository is public, leave the value of `BLOGFLOW_GIT_TOKEN` empty:
GitHub can refuse a wrong token even for a public repository.

To keep the webhook secret out of the environment, mount a file under `volumes:`. Under
`environment:`, replace the `BLOGFLOW_WEBHOOK_SECRET` line with
`BLOGFLOW_WEBHOOK_SECRET_FILE=<path in the container>`, and remove the secret from `.env`:
see [Webhook secret](#webhook-secret).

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
    reverse_proxy blogflow:8080 {
        # BlogFlow trusts this proxy, so remove the headers that a visitor
        # could use to choose the request ID and trace in your logs.
        header_up -X-Request-Id
        header_up -traceparent
        header_up -tracestate
        header_up -baggage
    }
}
```

### GitHub Webhook Setup

Follow the same steps as [Pattern 3](#github-webhook-setup):

1. Content repo → Settings → Webhooks → Add webhook.
2. Payload URL: `https://blog.example.com/api/webhook`
3. Content type: `application/json`
4. Secret: the value of `BLOGFLOW_WEBHOOK_SECRET`, or of the file that
   `BLOGFLOW_WEBHOOK_SECRET_FILE` names
5. Events: push only.

### Check the first start

Run `docker compose up -d`. If it reports that `content-owner` failed, BlogFlow does not
start: run `docker compose logs content-owner`, correct the cause, and run
`docker compose up -d` again.

Then run `docker compose logs blogflow`. The container counts as healthy even if the site
shows only the built-in pages, so check these lines:

- **`content bootstrap: repository cloned successfully`**, or `repository already up to date`
  after a restart: BlogFlow has your repository. The line `content scanned` must then show
  more than `posts=0`. If it does not, check that your posts are in `posts/` in the
  repository, and look for `skipping file`.
- **A `content bootstrap` line with `level=ERROR`:** the `error` in that line names the cause.
  After `clone failed`, the site serves the files in the content directory, or the built-in
  pages if there are none; the same holds after a restart on a volume that holds files but no
  checkout. After `pull failed`, it shows the content that is already on the volume.
- **No `content bootstrap` line:** BlogFlow did not start, and the last line says why, or it
  found no `sync.repo`. Check that `./config/site.yaml` exists and sets it.

After you correct `site.yaml`, run `docker compose restart blogflow`. After you correct
`.env` or `docker-compose.yml`, run `docker compose up -d`. Then check the log again.

### Volume strategy

| Volume | Type | Access | Purpose |
|---|---|---|---|
| `blogflow-content` | Named Docker volume | Read-write | go-git clone/pull target; persists across restarts |
| `./config` | Bind mount | Read-only | `site.yaml` |
| `/tmp` (tmpfs) | tmpfs | Read-write | Temp files in RAM, 64 MB |

The named volume `blogflow-content` persists the cloned content repo across
container restarts. go-git detects the existing clone and pulls incrementally.

### Removing a post

The procedure is the same as
[Pattern 3](#removing-a-post-1), for one host: there is a single replica, so
step 2 checks one address — send the request through the proxy and directly to
the container's port. Erasing the named volume is the last step of that
section: `docker compose down`, remove the `blogflow-content` volume that
`docker volume ls` lists for your project, and `docker compose up -d`.

### Authentication setup

Set credentials via environment variables in `.env`:

| Variable | Purpose |
|---|---|
| `BLOGFLOW_GIT_TOKEN` | PAT or GitHub App token for private content repos |
| `BLOGFLOW_GIT_TOKEN_FILE` | Path to a file holding that token, for mounted secrets |
| `BLOGFLOW_GIT_SSH_KEY` | Path to SSH deploy key (mount into container) |
| `BLOGFLOW_WEBHOOK_SECRET` | HMAC-SHA256 shared secret (min 32 chars) |
| `BLOGFLOW_WEBHOOK_SECRET_FILE` | Path to a file holding that secret, for mounted secrets. Set it in `docker-compose.yml`, not in `.env` |

To pull over SSH, set `sync.repo` to the SSH address and mount two files, the deploy key and
a `known_hosts` file. [SSH key requirements](#ssh-key-requirements) says what they must contain.

```yaml
volumes:
  - /path/to/deploy_key:/etc/blogflow/ssh/deploy_key:ro
  - /path/to/known_hosts:/etc/blogflow/ssh/known_hosts:ro
environment:
  - BLOGFLOW_GIT_SSH_KEY=/etc/blogflow/ssh/deploy_key
  - SSH_KNOWN_HOSTS=/etc/blogflow/ssh/known_hosts
```

BlogFlow runs as user 65532 and must be able to read both files. On a Linux host, run
`sudo chown 65532 deploy_key` and `sudo chmod 400 deploy_key`.

### Security notes

- The BlogFlow container runs with `read_only: true`, `cap_drop: ALL`, and
  `no-new-privileges`. The `content-owner` container runs as root, but only to change the
  owner of the volume. It has no network and no secrets, and `CHOWN` is its only capability.
- Secrets are injected via environment variables, never baked into the image.
- Use a reverse proxy for TLS termination — BlogFlow listens on plain HTTP
  (port 8080).
- Restrict webhook access at the reverse proxy level (e.g., IP allowlist for
  GitHub's webhook ranges).
- Pin the image by SHA256 digest in production (see
  [Container Security Guide](engineering/container-security.md#image-pinning)).

---

## Client IP resolution

BlogFlow uses the client IP address in the access log (`client_ip`), for the webhook
`allowed_ips` list and for the per-IP webhook budgets. Behind a proxy, every connection
comes from the proxy. BlogFlow uses the visitor's address only if you list the proxy in
`server.trusted_proxy_cidrs`:

```yaml
server:
  trusted_proxy_cidrs:
    - 172.30.0.10/32      # your proxy's own address
```

**If you have no proxy**, leave the list empty. **If you still run v0.5.0 or older**, read
"Upgrading from v0.5.0 or older" below first.

| The connection comes from | `client_ip` | `X-Request-Id`, `traceparent`, `tracestate`, `baggage` |
|---|---|---|
| An address in the list | Taken from `X-Forwarded-For` | Used, so the proxy must control them |
| Any other address | The address of the connection | Ignored. BlogFlow makes its own request ID and starts a new trace |

The path and the method in the access log come from the visitor, whether or not your proxy is
in the list. On trace spans, the path, the method, the `Host` name and port, and the user agent
come from the visitor too, unless your proxy replaces them.

**Setting it up**

Keep this order: as soon as the proxy is listed, BlogFlow believes what it sends.

1. **Find the proxy's address.** Open your site through the proxy and look at `remote` in
   the access log. The part before the port is the address to list. If you see several
   proxy addresses, for example IPv4 and IPv6, list each one. Do not list an address that
   other clients share. Docker's gateway address is one: with a published port, every
   visitor can arrive from it. The address of a Kubernetes node can be another.
   With Docker, run the proxy in the same Docker network with a fixed address instead, as in
   [Pattern 4](#reverse-proxy).
2. **Make the proxy control these headers.** For every request it must:
   - add the address that connected to it to the end of `X-Forwarded-For`, or replace the
     header with that address. `X-Real-IP` alone is not enough: BlogFlow prefers
     `X-Forwarded-For`, so a visitor could send one and choose the client IP.
   - remove `X-Request-Id`, `traceparent`, `tracestate` and `baggage` that the visitor
     sent, or replace them with its own values. A second header next to the visitor's is
     not enough. A proxy that records traces must start a new trace for each request from
     a visitor, and not continue the visitor's.

   **nginx:** put these lines next to your other `proxy_set_header` lines. A block with
   its own `proxy_set_header` lines does not inherit those of the block around it.

   ```nginx
   proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
   proxy_set_header X-Request-Id    "";
   proxy_set_header traceparent     "";
   proxy_set_header tracestate      "";
   proxy_set_header baggage         "";
   ```

   To find the same request in both logs, use
   `proxy_set_header X-Request-Id $request_id;` instead, and add `$request_id` to your
   nginx `log_format`.

   These examples remove the trace headers, so BlogFlow does not join the proxy's traces. If
   your proxy records traces and you want its spans and BlogFlow's in one trace, do not remove
   the trace headers that the proxy itself adds. Set it to replace the visitor's `traceparent`
   and `tracestate` with its own instead, and check the result with step 4.

   **Caddy:** use the four `header_up` lines of the Caddyfile in
   [Pattern 4](#reverse-proxy). Caddy sets `X-Forwarded-For` itself.

   **Traefik:** add this middleware to the router of your blog. An empty value removes the
   header. Traefik adds to `X-Forwarded-For` itself, unless
   `forwardedHeaders.notAppendXForwardedFor` is on.

   ```yaml
   http:
     middlewares:
       blogflow-headers:
         headers:
           customRequestHeaders:
             X-Request-Id: ""
             traceparent: ""
             tracestate: ""
             baggage: ""
   ```

   **Any other proxy, ingress or load balancer:** look up how it handles these headers,
   and then rely on the test in step 4.
3. **List the proxy and restart BlogFlow.** Then look for this line in the log:

   ```
   level=INFO msg="trusted proxies" trusted_proxy_cidrs=172.30.0.10/32
   ```

   If it says `trusted_proxy_cidrs=none`, BlogFlow has no list. Look for
   `msg="config file loaded" path=site.yaml` in the log of the same start. If that line is
   there, BlogFlow read a `site.yaml` in which the list is missing, empty or commented out:
   check that you changed the file in the directory that `--config` names. If the line is
   not there, BlogFlow did not read a `site.yaml`: see "Deployments that cannot use the list"
   below.
4. **Test it,** and test again after you change the proxy or turn on tracing. Send a request
   with false values through the proxy, from outside your network. A 404 is expected:

   ```bash
   curl -sS -o /dev/null -w '%{http_code}\n' \
     -H 'X-Forwarded-For: 192.0.2.1' \
     -H 'X-Request-Id: my-test-id' \
     -H 'traceparent: 00-11111111111111111111111111111111-2222222222222222-01' \
     https://blog.example.com/proxy-test
   ```

   Find the newest line with `path=/proxy-test` in BlogFlow's access log. If there is no new
   line, a cache or the proxy answered: use another path. The test has passed if every row
   that applies is correct:

   | Field | Correct | Wrong |
   |---|---|---|
   | `client_ip` | The public address that you sent the request from. With a CDN in front of your proxy, the CDN's address instead, unless the CDN is in the list too | `192.0.2.1`: the proxy passes on the visitor's `X-Forwarded-For`. The same address as in `remote`: the proxy is not listed, or does not send `X-Forwarded-For` |
   | `request_id` | Any other value | `my-test-id`: the proxy passes on the visitor's `X-Request-Id` |
   | `trace_id` (only with tracing on) | Any other value | `11111111111111111111111111111111`: the proxy passes on the visitor's `traceparent`, or continues the visitor's trace |

   If you see one of your false values in any row, remove the proxy from the list, restart
   BlogFlow, correct step 2, and start again at step 3. If `client_ip` is the same address as
   in `remote`, correct step 2 or 3 and test again. The log does not show `tracestate` and
   `baggage`, so check those two in the proxy's configuration.

   If BlogFlow's own port can be reached from outside, send the same request there too: if a
   false value appears, the list contains an address that other clients share (see step 1).

   With a CDN in front, also send the same request straight to your proxy, around the CDN, if
   you can reach it (add `--resolve blog.example.com:443:<proxy-address>` to the command):
   there, `client_ip` must be your own address, and the other rows must be correct too.

**List single addresses, not ranges**

BlogFlow trusts every machine in a range. Any of them that can connect to BlogFlow can choose
`client_ip`, `request_id` and the trace, and can get past `allowed_ips`. If your proxy's
address changes, as pod addresses do, list the smallest range that works and let only the proxy
reach BlogFlow, for example with a
[NetworkPolicy](engineering/container-security.md#network-policy). If visitors connect directly
to this proxy, also make it replace `X-Forwarded-For` with the address that connected to it, and
not add to the header (in nginx: `proxy_set_header X-Forwarded-For $remote_addr;`). Otherwise a
machine in the range that opens your site through the proxy can still choose its `client_ip`,
because BlogFlow skips every listed address. Do not do this if a CDN is in front of the proxy:
`client_ip` would then always be the CDN's address. Never list `0.0.0.0/0` or `::/0`: they
trust every IPv4 or every IPv6 client. BlogFlow logs `trusted proxies` as a WARN if an entry is
wider than `/8` (IPv4) or `/7` (IPv6).

**If a proxy is not listed**

BlogFlow logs `inbound correlation headers removed` with `peer_ip`, at most once per start: the
first time that it removes one of the four headers from a request that came from a private
address. That can be your proxy, but also a Docker gateway or a Kubernetes node that passes on
requests from everyone. If it is your proxy, follow the steps above. If the line is missing,
that proves nothing: many proxies send none of these headers, and a proxy or CDN that connects
from a public address never causes it. Use the test in step 4.

Behind a proxy that is not listed, the webhook's `allowed_ips` list is compared with the
proxy's address. If the list does not contain that address, it refuses every delivery with `403`,
or with `429` after many in one minute. If it does, it admits everyone who comes through the
proxy. A delivery still needs a valid signature.
BlogFlow logs `webhook allowed_ips without a trusted proxy` at startup if you use
`allowed_ips` with an empty `server.trusted_proxy_cidrs`.

**Changing the list**

BlogFlow reads the list only at startup, so restart it after every change. If this
restarts v0.5.0 or older, first read "Upgrading from v0.5.0 or older" in
[Metrics exposure rules](#metrics-exposure-rules), which says what to check and save before
a restart. A config reload does not apply a change. It logs a WARN,
`server.trusted_proxy_cidrs change ignored until restart`, with the running and the
configured list. **If you remove a proxy because it was compromised, BlogFlow keeps
trusting it until you restart. Block its connections first. Then save the access log,
because a restart can delete it, and restart every replica at once.**
Do not rely on the `client_ip`, `request_id` and `trace_id` of requests that came through
it.

**Deployments that cannot use the list**

The list has no environment variable, so it works only where BlogFlow reads `site.yaml`.
`deploy/azure` and the deployments listed in [Server timeout rules](#server-timeout-rules)
do not. Behind a proxy, `client_ip` is then the proxy's address, `allowed_ips` is compared
with that address, and all webhook senders share one budget.

**How BlogFlow finds the client IP**

If the connection comes from a listed address:

1. All `X-Forwarded-For` header lines are joined in order and read from right to left.
2. Spaces, a port at the end, IPv6 brackets and IPv6 zones are removed from each entry.
   Empty entries are skipped.
3. The first address that is **not** in the list is the client IP. With a CDN in front of
   your proxy, that is the CDN's address, unless the CDN's addresses are in the list too and your
   proxy keeps the `X-Forwarded-For` that the CDN sent. Caddy and Traefik keep it only if you set
   `trusted_proxies` or `forwardedHeaders.trustedIPs`.
4. An entry that is not an IP address, such as `unknown`, ends the search. BlogFlow then
   uses the last listed address that it read, or the address of the connection if there is
   none.
5. If every address is in the list, the left-most one is used.
6. `X-Real-IP` is used only if there is no `X-Forwarded-For` header, or only an empty one,
   and only if it is a valid IP address.

**Upgrading from v0.5.0 or older**

v0.5.0 accepts `X-Request-Id` and the trace headers from everyone. Before you stop, restart
or upgrade BlogFlow, first read "Upgrading from v0.5.0 or older" in
[Metrics exposure rules](#metrics-exposure-rules), which says what to check and save before
a restart. Then find your row:

| Today | After the upgrade | What to do |
|---|---|---|
| No proxy, ingress, load balancer or CDN in front | Visitors can no longer choose the `request_id` in your log | Nothing |
| A proxy that is not in the list | The site keeps working and `client_ip` stays the proxy's address. `request_id` no longer matches the ID that your proxy sends. With tracing on, BlogFlow's spans no longer join your proxy's traces, and BlogFlow no longer follows its sampling | If you compare the two logs or join the traces, do steps 1 and 2 now, step 3 together with the upgrade, and step 4 after it. Do not list the proxy before that, because v0.5.0 reads `X-Forwarded-For` less strictly |
| A proxy in the list | Visitors can still choose `request_id` and join your traces, until the proxy removes or replaces the four headers | Do step 2 now: it also helps v0.5.0. Do step 4 after the upgrade |

**Sampling:** if your proxy samples traces, but is not listed or does not send its own trace
headers to BlogFlow, BlogFlow records every request, so you can store and pay for more traces.
To limit that, set `OTEL_TRACES_SAMPLER=parentbased_traceidratio` and, for 1%,
`OTEL_TRACES_SAMPLER_ARG=0.01`.

The Helm chart and the `examples/k8s` manifests install BlogFlow 0.1.0 unless you change the
image, and that version does not have this change.

**Rolling back to v0.5.0 or older:** first follow the steps in
[Repository URL rules](#repository-url-rules).

### Visitor data in logs and traces

For each request that it logs, BlogFlow writes a `request` line with the time, method, path,
status, duration and `request_id`, the address that the connection came from (`remote`), and
the client IP as resolved above (`client_ip`). The path is logged without the query string. It
can still hold personal data, such as a name or an e-mail address that is part of a link. An
encoded question mark (`%3F`) belongs to the path, so the text after it is logged too. Some
other lines also hold an address, for example as `ip`, `peer_ip` or inside `error`.

If [tracing](#tracing) is on, BlogFlow also sends spans to your OTLP endpoint, which another
company may run. A request span holds, among other things, the path, the method, the `Host`
name and port, and the browser's user agent. BlogFlow removes the query string and the
visitor's IP address before it sends the span. If a config reload or a template render fails, the
log holds the full error, and the span says only which step failed. The `trace_id` on the `request` line
links the line to its trace. If `OTEL_METRICS_EXPORTER` is set too, the `http.server.*` metrics
carry the `trace_id` and `span_id` of some requests.

**Search words in caches.** BlogFlow sends the search page with `Cache-Control: private,
no-store`, which tells browsers, proxies and CDNs not to store the page with the visitor's
search words. The address, with the words in it, stays in the browser's history, and your
proxy or CDN may log it.

**Who keeps it, and for how long.** BlogFlow does not store its log, its spans or these metrics.
The services that collect them do, for as long as you set there. The repository's
`docker-compose.yml` and the Pattern 4 example limit the log by size (three files of 10 MB), not
by age, so on a quiet site lines can stay for months. The other Compose examples set no limit:
by default, Docker then keeps the whole log until the container is removed. `deploy/azure` keeps
the log for 30 days by default (`logRetentionDays`). Keep logs, traces, these metrics and their
backups only as long as you need them. IP addresses are normally personal data, and the
`trace_id` can link a trace or a metric to one. So name the log, the traces, these metrics if
you export them, and any company that stores them for you, in your privacy notice.

**Finding and deleting one visitor's records.** Ask the visitor for the IP address and the
approximate time, and search the log for that address. Look up the `trace_id` of each line that
you find in your trace backend, and search the logs of your proxy and CDN too. Several people can
share an address, and addresses change, so check that the records belong to this visitor before
you hand them over. Delete the lines and traces where they are stored. Docker and Kubernetes have
no command that deletes single lines from a container log: there, lines disappear when the log
rotates or the container is removed. Some trace backends cannot delete a single trace either, and
then it stays until its retention time ends.

**When this is not possible.** If BlogFlow is behind a proxy that is not in the list, or behind
a network that replaces the visitor's address, `remote` and `client_ip` do not hold that
address. Behind a proxy, this is always so for a deployment that cannot use the list. Search the
proxy's own log for the address instead, and match BlogFlow's lines by time and path. If several
visitors opened the same page at about the same time, you cannot tell whose line it is. Do not
hand such a line over, and tell the visitor what you could not identify.

**Log lines from v0.5.0 and older.** These versions also write the query string into `path`,
and do so again after a rollback. v0.5.0 leaves it out only if the path is exactly `/search`:
for `/search/` or `//search`, the search words are in the log. An upgrade does not change lines
that are already stored. Delete those that you no longer need, also in backups.

**Traces from v0.5.0.** v0.5.0 also sends the visitor's address (`client.address`,
`network.peer.address`) to the trace backend, and does so again after a rollback. Search those
traces for the address itself, because v0.5.0 writes no `trace_id` on the `request` line. Do
not rely on `client.address` alone: a visitor can choose its value. If a config reload or a template
render fails, v0.6.0 and older also send the error text, which can quote an address from your `site.yaml`
or a value from your content.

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

* **Webhook strategy without `sync.poll_interval`** — use plain `/readyz` (this is what
  `examples/k8s/webhook/deployment.yaml` does). A single webhook pod fills only
  when it receives a delivery; if `/readyz?strict=true` takes it out of the
  Service while it is empty, the delivery that would fill it never arrives and
  the pod stays unready until you restart it. Plain `/readyz` reports `ready (no content)`,
  which is the honest state.
* **Poll or sidecar strategy, or webhook with `sync.poll_interval`** — use
  `/readyz?strict=true`. The pod pulls on its own, so it becomes ready without a delivery.
  With `poll` and `webhook`, a pod whose pull at the start failed tries again after one
  `poll_interval`. Until it has content, it does not replace the old pod in a rolling update;
  if it is the only pod, the site does not answer. A repository without a published post never
  makes the pod ready.

With `webhook`, 0.6.0 and older ignore `sync.poll_interval`. Change the probe to strict
together with the upgrade or after it, not before. If you go back to 0.6.0, change it to plain
`/readyz` in the same step; otherwise an empty pod stays unready until you restart it. If you go
back to v0.5.0, leave it strict: there a delivery does not fill an empty pod either, and with
plain `/readyz` that pod would replace one that shows your posts.

```yaml
startupProbe:
  httpGet:
    path: /healthz
    port: 8080
  failureThreshold: 120    # 120 x 2 s = 4 minutes
  periodSeconds: 2
readinessProbe:
  httpGet:
    path: /readyz            # /readyz?strict=true for poll, sidecar, and webhook with poll_interval
    port: 8080
  periodSeconds: 5
livenessProbe:
  httpGet:
    path: /healthz
    port: 8080
  periodSeconds: 10
```

The startup probe gives BlogFlow 4 minutes: up to 2 minutes to download the repository,
and the rest to unpack it and read all posts. If your site needs longer, raise `failureThreshold` or the CPU
limit; otherwise Kubernetes restarts the pod again and again.

If the pull fails and there is no earlier copy, BlogFlow starts with only its built-in
pages. With plain `/readyz`, the new pod then counts as ready and replaces the old one,
even if the old one shows your posts. After each rollout with plain `/readyz`, look
for a `content bootstrap` line with `level=ERROR` in the log. If you find one, fix the cause
and restart the pod.

#### Kubernetes — Multi-Replica (HA)

Use `/readyz?strict=true` with the **sidecar** or **poll** strategy, or with **webhook** and `sync.poll_interval`: each pod syncs on its own and receives traffic only once it has content. Do not use it with webhook without `sync.poll_interval`: only the pod that receives a delivery pulls, so an unready pod cannot fill itself:

```yaml
startupProbe:
  httpGet:
    path: /healthz
    port: 8080
  failureThreshold: 120    # 4 minutes, as above
  periodSeconds: 2
readinessProbe:
  httpGet:
    path: /readyz?strict=true
    port: 8080
  periodSeconds: 5
```

If the first pull fails and the volume is empty, the new pod stays unready and the other pods keep serving.

### Ops Port

Set `server.ops_port` to serve `/metrics` on a separate port. That port also serves the health and readiness endpoints (`/healthz`, `/readyz`, `/readyz/content`), which stay on the main port too unless `server.private_health` is on. `/metrics` is on the main port only with `server.metrics_public: true`. With neither setting, BlogFlow does not serve `/metrics`.

The ops port has no authentication and listens on every network interface, unless [`server.ops_host`](#metrics-exposure-rules) names one address. Let only your scraper and your probes reach it, and do not publish it through a LoadBalancer, NodePort or Ingress. See [Metrics exposure rules](#metrics-exposure-rules).

> `server.metrics_port` (`BLOGFLOW_SERVER_METRICS_PORT`) is a **deprecated alias** for `ops_port`, retained for backward compatibility — it still works but logs a deprecation warning at startup. Prefer `ops_port` / `BLOGFLOW_SERVER_OPS_PORT`. Setting both to different values is a validation error.
>
> **Migration & timeline:** `metrics_port` is deprecated and **scheduled for removal in v1.0.0**. Before upgrading to v1.0.0, rename `metrics_port` → `ops_port` (env `BLOGFLOW_SERVER_METRICS_PORT` → `BLOGFLOW_SERVER_OPS_PORT`; Helm `service.metricsPort` → `service.opsPort`). Because config parsing is strict (`KnownFields(true)`), a `site.yaml` that still contains `metrics_port` after the alias is removed will fail to load.

| Port | `/healthz` | `/readyz` | `/readyz/content` | `/metrics` |
|------|-----------|-----------|-------------------|------------|
| Main (8080) | ✅ | ✅ | ✅ | ❌ 404, unless `metrics_public: true` |
| Ops (9090) | ✅ | ✅ | ✅ | ✅ |

### Private Health — isolate probes from public traffic

Set `server.private_health: true` (requires `server.ops_port`) to **remove** `/healthz`, `/readyz` and `/readyz/content` from the main port and serve them **only** on the ops port. On the main port these paths return a cheap `404` *before* any tracing or access logging runs, so floods to them cost almost nothing.

This protects against denial-of-service floods and readiness-state probing on the public listener while keeping lifecycle management intact: Kubernetes and Azure Container Apps execute probes against the container port **directly** — that traffic never traverses public ingress — so simply point your probes at the ops port.

With `sync.strategy: webhook`, do not use one of these three paths as `sync.webhook.path`, not even with extra slashes or percent-encoding. BlogFlow does not start with such a path, because the main port answers these paths with `404`.

`sync.webhook.path` comes only from `site.yaml`. The path must be `/` or `/` followed by segments of letters, digits, `-`, `_`, `.` and `~`, optionally ending in one `{name}` or `{name...}` wildcard whose name starts with a letter or `_`, and may end in one trailing `/`: `/api/webhook`, `/.well-known/security.txt` and `/{x...}` are accepted shapes. With `sync.strategy: webhook`, BlogFlow does not start with any other shape: the validator refuses it when the configuration loads, before the router is built, and a reload that carries such a path is refused and keeps the running settings. That covers a percent-encoded value such as `/hook%2F`, a query such as `/hook?a=1`, an undecodable escape such as `/hook%zz`, `{$}` such as `/healthz/{$}`, a wildcard that is not the last segment such as `/a/{x}/b`, a wildcard name that does not start with a letter or `_` such as `/{1x}`, a segment with braces such as `/hook{x}`, an unclean path (an empty segment, or `.` or `..`), and a segment with a character outside letters, digits, `-`, `_`, `.` and `~` such as `/hook+a`. On v0.5.0 and the current main, a percent-encoded value, a wildcard that is not the last segment, or a segment with a character outside that set such as `/hook+a` or `/wéb`, started and received deliveries; a query, an undecodable escape or `{$}` started but never received one; and an unclean path, a segment with braces such as `/hook{x}`, or a malformed wildcard name such as `/{1x}`, panicked the router's pattern parser at startup. An accepted value needs no decode and no clean except a trailing `/`, which no blocked path ends in: the validator, the public-path guard and the router all see the same string.

| Port | `/healthz` | `/readyz` | `/readyz/content` | `/metrics` |
|------|-----------|-----------|-------------------|------------|
| Main (8080) | ❌ 404 | ❌ 404 | ❌ 404 | ❌ 404, unless `metrics_public: true` |
| Metrics/ops (8081) | ✅ | ✅ | ✅ | ✅ |

```yaml
# Probes target the ops port, not the main port
readinessProbe:
  httpGet:
    path: /readyz?strict=true
    port: 8081
livenessProbe:
  httpGet:
    path: /healthz
    port: 8081
```

> With `private_health` enabled **via environment variables** (`BLOGFLOW_SERVER_PRIVATE_HEALTH` + `BLOGFLOW_SERVER_OPS_PORT`, or the deprecated `BLOGFLOW_SERVER_METRICS_PORT`), the built-in `healthcheck` subcommand automatically targets the ops port, so the Docker `HEALTHCHECK` keeps working with no override. The healthcheck process does **not** read `site.yaml`, so if you configure `private_health`/`ops_port` through the config file instead, pass the ops port explicitly: `["/app", "healthcheck", "--port", "8081"]`. The check connects to `localhost`, or to the address in `BLOGFLOW_SERVER_OPS_HOST` if that variable names one address, so not for `0.0.0.0` or `::`. If you set `ops_host` only in `site.yaml`, to an address other than `127.0.0.1`, set the variable too.
>
> **Residual note:** moving the endpoints off the public port (and cheap-404ing floods) removes per-request tracing/logging cost, but volumetric floods still open TCP connections and count toward the platform's HTTP autoscaler. For full volumetric protection, front the app with a WAF/rate limiter (e.g. Azure Front Door) or a custom scale rule.

---

## Observability

BlogFlow exposes metrics via Prometheus (built-in) and supports OpenTelemetry
tracing and metrics export (opt-in). Both systems work independently — enable
one, both, or neither.

### Prometheus (built-in)

BlogFlow always collects Prometheus metrics, but it serves `/metrics` only where you
choose. Recommended, on a separate port:

```yaml
server:
  port: 8080
  ops_port: 9090          # /metrics is served here
```

Or on the main port, if your ingress or WAF blocks `/metrics` from the internet:

```yaml
server:
  metrics_public: true    # everyone who can reach the site can read /metrics
```

With neither, `/metrics` returns 404 and is not served. With both, it is served on both
ports. The ops port has no authentication, so let only your scraper reach it. See
[Metrics exposure rules](#metrics-exposure-rules), also for Helm.

| Feature | Details |
|---------|---------|
| Endpoint | `/metrics` on a dedicated `ops_port`, or on the main port when `metrics_public: true` |
| RED metrics | Request rate, error rate, and duration (p50/p95/p99) per path |
| Content analytics | Views per content item: `blogflow_content_views_total{type, slug}` |
| Overlay FS metrics | Layer hit rate, cache hit ratio, resolve duration, negative-cache size |
| Webhook outcomes | `blogflow_webhook_requests_total{outcome}` — every webhook request by result (see [Pattern 3](#pattern-3-kubernetes--webhook--go-git-pull) security notes) |
| Sync pulls | `blogflow_sync_pull_total{trigger,outcome}` and `blogflow_sync_pull_duration_seconds{trigger,outcome}` — the pulls after the start, by what started them (`webhook`: a delivery, `poll`: only `sync.poll_interval`) and by result: `changed`, `unchanged`, `pull_failed`, `reload_failed`. The pull at the start is not counted |
| Sync freshness | `blogflow_sync_last_success_timestamp_seconds{strategy}` — the last content sync that succeeded, by `strategy`: `webhook`, `poll`, `sidecar`, `watch`, in Unix time (seconds). The series does not exist until a sync succeeds (see [Sync pull health](#sync-pull-health)) |
| Sidecar reloads | `blogflow_sync_reload_total{strategy,outcome}` — with the `sidecar` strategy, each attempt to publish new content, by result: `ok`, `relink_failed`, `reload_failed` (see [Sidecar reload health](#sidecar-reload-health)) |
| Reload errors | `blogflow_sync_reload_errors_total{kind}` — reloads that failed: of `site.yaml` (`config`) and of the templates (`theme`), with any strategy. The content still publishes with the previous settings or templates (see [Sync pull health](#sync-pull-health)) |
| Content scan skips | `blogflow_content_scan_skipped_files{reason}` — files the most recent successful scan left off the site, by `reason`: `size`, `read`, `parse`, `render`, `slug` |
| Go runtime | Goroutines, memory, GC pause duration, open file descriptors |
| Grafana dashboard | [Pre-built JSON](../examples/grafana/) — import and go |

> `metrics_port` remains a deprecated alias for `ops_port`.

#### Sync pull health

BlogFlow answers a delivery before its pull runs, so
`blogflow_webhook_requests_total{outcome="ok"}` only says that the delivery was accepted.
`blogflow_sync_pull_total` counts the pulls: with `trigger="webhook"` if at least one delivery
waited for the pull, and with `trigger="poll"` if only `sync.poll_interval` started it. The pull
at the start is not counted: if it fails, the log has a `content bootstrap` line with
`level=ERROR`.

With `webhook` and no `sync.poll_interval`, nothing tries again by itself, so alert on every
failure:

```promql
# Any failed sync in the last 30 minutes (warning severity)
sum(increase(blogflow_sync_pull_total{outcome=~"pull_failed|reload_failed"}[30m])) > 0
```

With `poll`, or with `webhook` and `sync.poll_interval`, BlogFlow tries again by itself, and
that alert would stay on for 30 minutes after one short failure. Use this one, which names the
replica:

```promql
# Syncs fail and none succeeded in the last 30 minutes (warning severity)
sum by (job, instance) (increase(blogflow_sync_pull_total{outcome=~"pull_failed|reload_failed"}[30m])) > 0
unless
sum by (job, instance) (increase(blogflow_sync_pull_total{outcome=~"changed|unchanged"}[30m])) > 0
```

If `poll_interval` is longer than 15 minutes, make both windows at least 15 minutes longer than
the interval, because a pull can take 10 minutes before it fails — the slow-download worst case;
a pull that receives no data ends after 2 minutes.

A firing alert normally means that **content is stale while the site is still serving**, so this
is a warning, not a page. A pull is counted when it ends. One that hit its 10-minute limit, or
one that received no data for 2 minutes, is a failure and is counted. One that a shutdown cancelled is not: it is logged as
`action=pull_cancelled`. If the log has an ERROR line with `action=cleanup_incomplete`, the pull
updated all files of the commit and is not counted as `pull_failed`, but the site can still show
the entries that the line names. A run BlogFlow deferred — skipped inside a back-off window after
repeated download failures — counts as `pull_failed` like any other failed run but skips the
clone or re-clone download: a first clone is skipped outright, and on the re-clone path the pull attempt still runs (so that tick may still fetch) and only the re-clone is skipped; its line carries `action=download_deferred` and names the next attempt. The alert keeps firing
through the window and stops only on a real success.

`changed` means that BlogFlow published, not that there was a new commit. The first success
after a failure counts as `changed`, and so does every pull while an entry cannot be removed
(`action=cleanup_incomplete`).

The first alert goes quiet 30 minutes after the last failure, even if the site has not caught
up. For the current state, read the last `webhook sync:` or `poll sync:` line with an `outcome`.

`blogflow_sync_last_success_timestamp_seconds{strategy}` answers the same question as a number: it
holds the Unix time of the last content sync that succeeded, in the process that answers the
scrape. The series does not exist until a sync succeeds in that process: an age query such as
`time() - blogflow_sync_last_success_timestamp_seconds{strategy="poll"}` returns no data, not a
very old time, so an alert on the age cannot fire on a process that has not synced yet. A restart
resets it, so an absent series means no successful sync recorded since this process started, not
that the site has never synced. With `sync.repo` set, a pull that succeeds at the start sets the
gauge for the configured strategy, although the pull at the start is not counted in
`blogflow_sync_pull_total`; a pod whose pull at the start failed shows no value until a later sync
succeeds. With `sidecar` and with `watch` when `sync.repo` is unset, the series is absent until
the first reload succeeds.

With `poll`, and with `webhook` and `sync.poll_interval`, every successful sync sets the gauge,
also one with `outcome="unchanged"`: a sync whose content rescan fails does not set it
(`outcome="reload_failed"`), so its age grows only while no sync succeeds. A growing age is a
stalled or failing pull or rescan loop. This alert fires once the last successful sync is too old
(with `sync.poll_interval`, use `strategy="webhook"` in place of `strategy="poll"`, because the
label names the strategy, not what started the pull):

```promql
# No successful sync in the last 25 minutes (warning severity)
time() - blogflow_sync_last_success_timestamp_seconds{strategy="poll"} > 1500
```

Make the threshold more than two `poll_interval`s plus 10 minutes (add the time one successful
pull can take, or round up): the interval is waited after each run, so a wait, a pull that hits
its 10-minute limit, and the next wait make the age reach that before the next success (the
example assumes a 5-minute interval, with margin for a successful pull). With `webhook` and no
`sync.poll_interval`, and with `sidecar`, a site that nobody pushes to ages it: do not alert on its
age there. The same applies to a webhook that does not pull (a puller is not wired): it starts no
worker, so a quiet site ages it whether or not `sync.poll_interval` is set. With `watch`, it moves
at each successful reload that a change in the content directory started, and it does not say how
old the content is.

`blogflow_sync_reload_errors_total{kind}` counts reloads that failed, with any strategy: of
`site.yaml` (`kind="config"`) and of the templates (`kind="theme"`). Both exist from the start, at
0. The counter is independent of the sync outcome: the content still publishes with the previous
settings or templates, and the sync counts as a success. The reloader runs on each attempt to
publish: a publish, or a retry after a failed rescan (`poll`, and `webhook` when it pulls on
`sync.poll_interval`, retry at each interval; `sidecar` about every 30 seconds), so the counter
moves each time such an attempt meets a broken `site.yaml` or a broken template. A quiet
repository with nothing to reload does not raise it, even while the site keeps serving the broken
setting.
The log line `config reload failed` or `theme reload failed` has the error.

```promql
# A configuration or template reload failed (warning severity)
increase(blogflow_sync_reload_errors_total[30m]) > 0
```

#### Sidecar reload health

With the `sidecar` strategy, `blogflow_sync_reload_total{strategy="sidecar"}` counts each
attempt to publish new content, after a push or after another change in the content
directory:

| `outcome` | Meaning | What to do |
|---|---|---|
| `ok` | BlogFlow published the posts and pages that it read | Nothing. To check that a certain commit is online, look for its `revision` ([Check an update](#check-an-update)). Errors in `site.yaml` and in templates do not change this outcome. If the site title is wrong, look for `config reload failed` in the log and for a rise of `blogflow_sync_reload_errors_total{kind="config"}` (counted with any strategy; see [Sync pull health](#sync-pull-health)). If pages look wrong or return an error 500, look for `theme reload failed`, `page template failed to parse` or `template render failed` ([Template errors](theme-development.md#template-errors)), and for a rise of `blogflow_sync_reload_errors_total{kind="theme"}` |
| `relink_failed` | BlogFlow did not follow a git-sync link in `--content`, `--theme` or `--config`. The posts and pages from before stay online, also those that the new commit removed. Files under `/static/` can be missing, or can already come from a new checkout when the failure came after the theme or config layer was relinked | Find the log line and its cause under [Check an update](#check-an-update) |
| `reload_failed` | BlogFlow followed the link but could not read the new posts or pages. The posts from before stay online, also those that the new commit removed | Find the log line and its cause under [Check an update](#check-an-update) |

BlogFlow keeps trying and counts a lasting failure about every 30 seconds. This alert fires
while the failure lasts, and stops within about five minutes after it is fixed:

```promql
# The site has not followed the repository for about two minutes (warning severity)
increase(blogflow_sync_reload_total{outcome=~"relink_failed|reload_failed"}[5m]) > 3
```

The readiness endpoints do not report this failure, because the pod still has posts to serve.

The metric does not show that git-sync cannot reach the repository, because then there is
nothing new to publish. With `--max-failures=-1`, git-sync keeps running and logs
`error syncing repo, will retry`. To alert on it, start git-sync with `--http-bind` and
`--http-metrics`, and watch `git_sync_count_total{status="error"}`.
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
| `read` | an I/O error, or a link that BlogFlow cannot follow |
| `parse` | front matter that is not valid YAML, is over 64 KiB, has [too many keys, a YAML alias or a `%TAG` directive](content-authoring.md#front-matter-schema), is missing its closing `---`, gives a field a value of the wrong kind, or names a `slug`, `template` or `image` that is refused; or a post with no `date` |
| `render` | the Markdown could not be rendered |
| `slug` | the front matter `slug` is a single dot, or there is no `slug` and the filename cannot be used as a URL |

A duplicate slug is **not** a skip: it aborts the scan, so a starting process
exits and a running one keeps its previous content.

If a file or directory that the scan has already found disappears before BlogFlow reads it, the
effect is the same, and the error contains `disappeared during the scan`. A linked file is skipped
instead (`read`). There is usually no file to correct. With the `sidecar` strategy, BlogFlow tries
again within about 30 seconds, and with `poll`, or with `webhook` if `sync.poll_interval` is set,
after the next successful pull. With `webhook` without it, or with `watch`, it tries again after
the next delivery or file change; a restart also reads the content again. Until a scan succeeds,
a running site keeps its previous
content, including posts that you have just removed.

A linked directory below the posts or pages directory is **not** a skip: it is
not counted in `blogflow_content_scan_skipped_files`, the five reasons above
are unchanged, and the alert above does not fire for it — the alert is for
files. BlogFlow logs it as `skipping linked directory`, and every `content
scan completed` line carries `linked_dirs_skipped`, zeros included:

```
level=WARN msg="skipping linked directory" path=posts/linked
level=INFO msg="content scan completed" … linked_dirs_skipped=1
```

To list them:

```bash
# Kubernetes (add -n <namespace>; the examples/k8s manifests use -n blogflow)
kubectl logs deployment/blogflow -c blogflow | grep -e 'skipping linked directory' -e 'content scan completed'

# Docker Compose
docker compose logs blogflow | grep -e 'skipping linked directory' -e 'content scan completed'
```

Read the last scan in the output. `linked_dirs_skipped=0` on its `content scan
completed` line means no linked directory was skipped. **No output does not
mean that**: the process may be an older version (its `content scan completed`
lines carry no `linked_dirs_skipped`), or its log may have rotated. Restart it
to scan again. The line repeats on every scan while the link points at a
directory. A directory whose name starts with `..` is left out without a log
line — Kubernetes creates such names for ConfigMap and Secret mounts — and a
link whose name ends in `.md` is handled as a file instead: a link that leads
to a directory is a `skipping file`. The fix is a copy of the directory, which
works in v0.5.0 and 0.6.0 too: see [Content directory
structure](content-authoring.md#3-content-directory-structure).

Valid drafts and files with no front matter block are not counted. A draft is
counted if its front matter is refused, and any `.md` file in the posts or pages
directory is counted if it is over the file cap or cannot be read. The skip
reasons, the per-file caps and the cause-and-fix table are in
[Size Limits and Skipped Files](content-authoring.md#size-limits-and-skipped-files).

#### Memory limit

BlogFlow keeps all posts in memory. During a reload, it holds the old and the new
version at the same time. If the memory limit is too low, Kubernetes or Docker kills it.

**Is the default enough?** The Helm chart, `examples/k8s` and `docker-compose.yml` set a
limit of 512 MiB. Run this in your content repository:

```bash
git ls-files -z '*.md' | xargs -0 cat | wc -c   # Markdown files, in bytes
git ls-files -z | xargs -0 cat | wc -c          # all files, in bytes
```

If the first number is below 10,000,000 (about 1,000 posts of 1,000 words), the second is
below 100,000,000, and at least two thirds of the text is ordinary paragraphs, keep the
default. Otherwise, add up:

| For | Memory |
|-----|--------|
| BlogFlow itself | 128Mi |
| Markdown files | 8 times their size, or 16 times if up to a third of the text is code blocks |
| All files in the repository, only if BlogFlow pulls it (`sync.repo` or `--content-repo` is set) | 2 times their size. If `sync.clone_depth` is higher than 1 (the default), it can be more |

Example: 30 MB of Markdown with many code blocks, in a repository of 200 MB, needs
128 + 480 + 400 = 1008, so set the limit to `1Gi`.

**The data cap on a fetch.** The data a fetch receives is capped: over HTTP and HTTPS,
per response — at most 256 MiB for the packfile, 8 MiB for the reference advertisement and
64 KiB for an error answer; over SSH, one 256 MiB budget for the whole connection, covering
the handshake, the advertisement and the pack together. Over HTTP and HTTPS a fetch makes
two requests (the advertisement, then the pack), so what one pull receives is those small
caps plus up to 256 MiB. A fetch whose packfile is larger than that cap fails with an error that names the limit:
the existing checkout keeps serving, and the next sync tries again. The packfile is
compressed, so a repository whose files total more than the cap may still sync; with
`sync.clone_depth` higher than 1 the first clone's pack also carries the earlier snapshots. The caps are constants; there is no setting
to raise or lower them.

**Set the limit**

- Helm chart: set `resources.limits.memory`. The chart sets `GOMEMLIMIT` to 90 % of it,
  unless you set `GOMEMLIMIT` in `env`.
- Your own manifest or Compose file: set the limit, and set `GOMEMLIMIT` to 90 % of it.
  `GOMEMLIMIT` tells BlogFlow when to free memory more often. Write `MiB`, not `Mi`:
  BlogFlow does not start with `460Mi`. For a limit of `1Gi`, use `921MiB`; for `2Gi`, use
  `1843MiB`. In a Compose file, write the limit as `512M`, `1G` or `2G`: Docker does not
  accept `Mi` or `Gi`.

For a large site, also raise `requests.memory` to what the pod uses after a reload. When a
node runs out of memory, Kubernetes first evicts pods that use more than they request.

**If the limit is too low**, the container stops with exit code 137, and
`kubectl describe pod` shows `OOMKilled`. If this happens at every start, the site stays
down, because BlogFlow reads all posts before it answers requests. Raise the limit.

**What the sum does not cover**

- Content that is mostly code, tables, links, lists, headings, quotes, emphasis or very short
  lines instead of ordinary paragraphs. One such file of several megabytes can need from 50 to
  more than 200 times its size. Start with a high limit, and check the memory use after a
  reload.
- Visitors who open very large pages at the same time.

We tested up to 41 MiB of text, 28 MiB with code blocks, and a repository with 128 MiB of
media, but not the largest sizes together. Do not use
`blogflow_search_index_memory_bytes` to choose the limit: the search index needs more
than it shows.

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

After each content reload that succeeds, BlogFlow drops the series of content the index
no longer holds, so a removed or renamed post, page or tag does not keep its slug in
`/metrics` until a restart. The `list` and `posts_list` series (empty slug) stay; the
`home` series holds the slug of the homepage page and is dropped when that page is
removed or the homepage moves to another page. A slug that comes back starts its counter
at zero: `rate()` and `increase()` treat the restart as a counter reset, so no negative
rate appears, and samples already stored in your Prometheus are not removed by this —
only the ongoing `/metrics` exposure stops. To erase what was already scraped, delete
the series through your Prometheus's delete-series API (or its remote storage) or wait
for retention to expire; see [Visitor data in logs and traces](#visitor-data-in-logs-and-traces).
A request already in flight when the reload runs can still add a dropped series back,
until the next successful content reload or a restart. Each replica drops the series at
its own reload, which need not be simultaneous; a pod whose content reload fails keeps
the series until its next successful reload or restart. The bundled Grafana dashboard
does not query this metric.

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

- HTTP requests (method, path, `Host` name, status, duration, user agent)
- Content views — span attributes: `content.type`, `content.slug`, `content.title`, `content.tags`
- Git operations (each sync, and the clone, pull or reclone it runs)
- Template rendering (template name)
- Config reloads (whether the reload succeeded)
- Search (counts only: terms, results, index documents and tokens, and whether the index was cut short)

BlogFlow removes query strings and visitors' IP addresses from spans before it sends them.
[Visitor data in logs and traces](#visitor-data-in-logs-and-traces) says what remains and how
to delete it.

**Propagation:** BlogFlow joins an incoming trace (`traceparent`, `tracestate`) and reads
`baggage` only if the request comes from a proxy in `server.trusted_proxy_cidrs`. For
every other request it starts a new trace and makes its own sampling decision. To see your
proxy's spans and BlogFlow's spans in one trace, list the proxy and let it send its own trace
headers. See [Client IP resolution](#client-ip-resolution).

#### Metrics bridge

Set `OTEL_METRICS_EXPORTER=otlp` to push the same metrics to your OTel backend
via OTLP. This works whether or not you serve `/metrics`. If you also scrape
`/metrics`, that continues to work (see
[Metrics exposure rules](#metrics-exposure-rules)):

```bash
OTEL_METRICS_EXPORTER=otlp
OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318
```

The bridge reads from the default Prometheus gatherer and exports every 30
seconds.

#### Log correlation

When tracing is on, the access log line of each request (`msg=request`) has `trace_id` and
`span_id`. Use them to open the request's trace in your backend. If you sample traces, many of
these IDs have no stored trace.

The other lines written for that request — the search, sitemap and feed lines, `panic recovered`, and the
webhook's lines — carry the request's `trace_id`, and the `span_id` of the span they are logged under: the
`request` line's span, except for `search index unavailable`, which logs under the `search.Query` child span (the
same `trace_id`, a different `span_id`). Two lines carry neither: `inbound correlation headers removed` and
`failed to generate request ID`, which are written before tracing starts. Startup, content-scan, config-reload and
sync lines carry neither, also when a webhook delivery starts a scan inline (no puller configured). A `sitemap
truncated` or feed line written while the cache is built carries the `trace_id` of the request that built it. With
tracing off, no line has these fields.

For what this links together about a visitor, see [Visitor data in logs and traces](#visitor-data-in-logs-and-traces).

```
level=INFO msg=request method=GET path=/ status=200 … request_id=e75a8fa6-… trace_id=fac52039… span_id=a19092fe…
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

> **Note:** With `sync.strategy=sidecar`, the chart starts git-sync, but BlogFlow does not
> serve your repository yet: the chart does not pass `--content` or the strategy to BlogFlow
> ([#383](https://github.com/khaines/blogflow/issues/383)). The site shows only BlogFlow's
> built-in pages. To serve a repository with git-sync, write your own Deployment as described in
> [Pattern 2](#pattern-2-kubernetes--git-sync-sidecar).
>
> **Note:** With `sync.strategy=webhook`, the chart does not pass `--content`, `--config` or
> the strategy to BlogFlow either
> ([#383](https://github.com/khaines/blogflow/issues/383)), so the webhook address answers
> `404`. To use a webhook, write your own Deployment as described in
> [Pattern 3](#pattern-3-kubernetes--webhook--go-git-pull).

### Configuration

All options are documented in
[`deploy/helm/blogflow/values.yaml`](../deploy/helm/blogflow/values.yaml).
Key configuration areas:

| Section | What it controls |
|---|---|
| `sync.strategy` | `watch`, `sidecar`, or `webhook` |
| `sync.sidecar.*` | git-sync image, repo URL, branch, poll period, resources |
| `sync.webhook.*` | Webhook path, secret, branch filter, rate limit |
| `siteConfig` | Full `site.yaml` content (title, base URL, feed, etc.) |
| `persistence.*` | Volumes for content and theme, from claims that you create (off by default) |
| `ingress` | Ingress class, TLS, hosts (disabled by default) |
| `resources` | CPU/memory requests and limits |

**Persistent volumes.** The chart does not create a PersistentVolumeClaim. To use a claim,
create it yourself. Then, under `persistence.content` or `persistence.theme`, set `enabled` to
`true` and `existingClaim` to the name of the claim. With `sync.strategy: sidecar`, the chart
ignores `persistence.content`. BlogFlow in this chart does not read either volume yet
([#383](https://github.com/khaines/blogflow/issues/383)), so a claim does not change your site
today. The comments under `persistence` in
[`values.yaml`](../deploy/helm/blogflow/values.yaml) say how to set it up, and what happens in
an upgrade, with several replicas and after `helm uninstall`. For the size of a content claim,
see [Size the content volume for two checkouts](#volume-strategy-2).

### Upgrading

```bash
helm upgrade blogflow deploy/helm/blogflow/ --set sync.sidecar.repo=https://github.com/your-org/new-content.git
```

---

## Content repository rules

BlogFlow refuses to start when a content repository is set (`sync.repo`,
`BLOGFLOW_SYNC_REPO` or `--content-repo`) and `--content` is not. Without `--content`
the served overlay has no content layer: the clone would land in the container's working
directory, be reported as successful, and the site would keep showing the built-in pages.
The refusal is one ERROR line and exit status 1, before BlogFlow clones:

```
level=ERROR msg="content bootstrap refused; exiting" error="BlogFlow will not start — a content repository is set (sync.repo, BLOGFLOW_SYNC_REPO or --content-repo) but --content is not; the clone would land in a directory that the site does not serve. Set --content (for example --content=/data/content, or --content=/data/content/current with git-sync), or remove the repository setting" strategy=poll
```

Pass `--content` the directory whose contents the site shows: the content volume for
[Pattern 3](#pattern-3-kubernetes--webhook--go-git-pull) and
[Pattern 4](#pattern-4-docker-production-webhook) (`--content=/data/content`), and
git-sync's link for [Pattern 2](#pattern-2-kubernetes--git-sync-sidecar)
(`--content=/data/content/current`, see [Key Sidecar Excerpt](#key-sidecar-excerpt)).
Add `--content` rather than rolling back: 0.6.0 and older start in this setup, clone into
an unserved `./content`, and show the built-in pages.

**Upgrading from 0.6.0 or older**

Those versions start without `--content`: they clone into `./content` in the container's
working directory, log `content bootstrap: repository cloned successfully`, and show
BlogFlow's built-in pages. With `webhook` or `poll`, 0.6.0 then logs an ERROR that says
`--content is not set`; v0.5.0 logs nothing, so nothing shows the problem. Check
`sync.repo`, `BLOGFLOW_SYNC_REPO` and `--content-repo`, and add `--content` together with
the version.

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

An environment variable overrides `site.yaml`. An empty one counts as not set, so the
value from `site.yaml` or the default applies. See [Environment Variable
Reference](#environment-variable-reference).

BlogFlow reads `site.yaml` only when it is started with `--config`. The Helm chart
([#383](https://github.com/khaines/blogflow/issues/383)) and `examples/k8s/sidecar`
([#387](https://github.com/khaines/blogflow/issues/387)) do not pass it yet. In both, only
the environment variables count. For the chart, set them under `env` in your values.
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
earlier: the error then starts with `parsing site.yaml` and gives the line number
in a file up to 64 KiB.
In a Kubernetes ConfigMap, line 1 is the first line below `site.yaml: |`.
Write the value with a unit, such as `5s`.

- **Kubernetes:** with the default rolling update, the new pod crash-loops, the
  previous pod keeps serving, and the rollout stalls. A plain `helm upgrade` still
  reports success, so check `kubectl rollout status`. Correct the value and apply
  it. If you changed only a ConfigMap from `examples/k8s`, also restart the pods:
  `kubectl rollout restart deployment/blogflow -n blogflow`.
- **Docker Compose:** the site is down, and the container restarts until the value
  is fixed. After a change to `site.yaml`, run `docker compose restart blogflow`.
  After a change to an environment variable, run `docker compose up -d`.
- **Azure Container Apps:** the new revision does not become healthy. Check which revision
  receives the traffic with the command in
  [`SETUP.md`](../deploy/azure/SETUP.md#7-first-deploy). The `Deploy` workflow in this
  repository fails. Correct the variable where you set it. If that is `container-app.bicep`, run
  a full Bicep deployment: with the `Deploy` workflow, push the change to `main`, or select
  `full_deploy` in a manual run. An image-only update keeps the old value.
  What `deploy/azure` does with the traffic is under "If BlogFlow refuses a value after the
  upgrade" in [Repository URL rules](#repository-url-rules).

**Changing a timeout**

Restart BlogFlow after the change and check the `server timeouts effective` line,
which it logs once at each successful start. If this restarts v0.5.0 or older, first
read "Upgrading from v0.5.0 or older" in [Metrics exposure rules](#metrics-exposure-rules),
which says what to check and save before a restart. Don't leave the restart for later: a
refused value can go unnoticed until the next restart, and then BlogFlow does not
start.

A content sync also reloads the config, but it does not change the running timeouts:

- A changed timeout logs a WARN, `server.<name>_timeout change ignored until restart`,
  with the running and the configured value.
- A timeout below `1s` logs `config reload failed`. Nothing from the new config is
  applied, but content still updates. Fix it before the next restart.

**Upgrading from v0.5.0 or older**

Those versions accept values between `0` and `1s`. Raise them before the upgrade or
together with it: v0.5.0 accepts the higher values too. If this restarts v0.5.0 or older,
first read "Upgrading from v0.5.0 or older" in
[Metrics exposure rules](#metrics-exposure-rules), which says what to check and save
before a restart.

If you also move to the current `examples/k8s/webhook` manifest, check your existing
ConfigMap first. The v0.5.0 manifest did not pass `--config`, so BlogFlow never read
that file, and now it does. Raise low timeouts, and remove `theme.path: /data/theme`,
which the v0.5.0 example contained: it has no effect, and BlogFlow 0.6.0 and older do
not start with it.

**Rolling back to v0.5.0 or older**

The timeouts need no change, because those versions accept every value that this one
accepts. The rollback itself is not always safe. `helm rollback`,
`kubectl rollout undo` or an old Azure Container Apps revision can bring back an old
repository URL, and v0.5.0 can then send the current git credential to it, even over
`http://`. Follow the rollback steps in
[Repository URL rules](#repository-url-rules) first.

### Request header limit

On both ports, BlogFlow accepts up to 64 KiB for the request line and all headers together.
A few KiB more can still pass. You cannot change this limit. The request body does not
count.

A larger request, or one with more than 500 header lines, gets `431 Request Header Fields
Too Large`. BlogFlow writes no log line, metric or span for it, so look for the status 431
in the access log of your proxy (Caddy and Traefik write one only if you turn it on) or in
the browser's developer tools.

The usual cause is cookies: a browser also sends the cookies that other applications set for
the whole domain. BlogFlow does not read cookies, so your proxy can remove the `Cookie`
header from the requests that it forwards to BlogFlow. Do this only on the route to
BlogFlow: other applications behind the same proxy need their cookies. A visitor can also
delete the cookies for your domain in the browser.

---

## Static asset rules

BlogFlow serves files from `static/` under `/static/`. It looks in the theme, the
content directory, the config directory and the embedded defaults, in that order,
and the first match wins. It never serves a directory, a hidden file or a backup file. A
file is hidden if its name, or the name of a directory above it, starts with `.`.

| Request | Response |
|---|---|
| `/static/css/main.css` | The file |
| `/static/`, `/static/css`, `/static/css/` | 404. Directories are not listed |
| `/static/docs/index.html` | Redirects to `/static/docs/`, which returns 404. Give the file another name |
| `/static/.env`, `/static/.well-known/security.txt` | 404 |
| `/static/backup.sql`, `/static/site.bak~` | 404 |
| `/.well-known/security.txt` | The file `static/security.txt`, under the same rules |
| A symbolic link to a hidden file, into `.git`, or to a file outside the theme, content or config directory that holds the link | 404 |
| A file that BlogFlow has no permission to read, or any public name in a directory that it has no permission to read or to enter | 403. Fix the permissions. If the path goes through a link into such a directory, the response is 404. A backup file answers 404 also then |

Every refused request gets the same 404 as a missing file. A link to any other file in
the same directory tree is followed, so that file is public. A link to a directory
publishes every file below it that is not hidden and not a backup file, so `static/r -> ..`
also publishes drafts, and `site.yaml` if it is there. BlogFlow follows these links on
purpose, so that a link such as `static/media -> ../media` works. Files mounted from a
Kubernetes ConfigMap or Secret work as usual, although Kubernetes links them through hidden
directories.

A backup file is a file whose name ends in `~`, `.sql`, `.bak`, `.dump`, `.old`, `.orig`,
`.swp` or `.swo`, also with `.gz` after it, in any letter case. This list is a safety net
for a file that you add by accident, not access control. It refuses no other name:
`site.zip` and `backup.sql.1` are served, and so is a link with another name to a backup
file. Do not put private files in `static/`. To publish a file with such a name, rename it,
for example `schema.sql` to `schema.sql.txt`.

Write links as relative paths that stay inside the directory, such as
`static/logo.svg -> ../images/logo.svg`. In a repository, use only relative links. On a
volume or bind mount that you fill yourself, an absolute link also works, but only if its
target starts exactly with the path that you pass with `--theme`, `--content` or
`--config`, such as `/data/content/`, or with the real path of that directory. BlogFlow
refuses every other absolute link, a link into `.git`, and a link that leaves its
directory, even if its target does not exist or is back inside, such as
`static/logo.svg -> ../../content/images/logo.svg`. Under `static/`, a refused link and
every address below it return 404, even if a directory that comes later in the order
above has the file. BlogFlow does not start if such a link is anywhere under `templates/`
(for exceptions, see [Template errors](theme-development.md#template-errors)), or if
`site.yaml` or the `templates`, posts or pages directory is one. A post or page file that is
such a link is left out of the site, and BlogFlow logs `skipping file` with its path.

Templates, posts, pages and `site.yaml` may be links to a hidden file in the same directory
tree. BlogFlow then uses that file and can publish its text. So keep no private file, not
even a hidden one, in a theme, content or config directory.

The user that runs BlogFlow, UID 65532 in the container image, needs permission to read
and to enter (`r` and `x`) these directories and every directory in them that it uses.
If one of these permissions is missing for the theme, content or config directory itself,
or for a directory under `posts/`, `pages/` or `templates/`, BlogFlow does not start.

If you add a file under `static/` that should replace one from later in the order above,
such as a built-in file, BlogFlow can keep serving the old one until the next content reload
or restart. A change made in place in a theme or config directory outside the content
directory starts no content reload, so restart BlogFlow after it. With the `sidecar`
strategy, a switch of a followed link in `--theme` or `--config` clears the cache and
starts a reload (see [What BlogFlow follows](#what-blogflow-follows)).

BlogFlow sends no `Cache-Control` for files under `/static/`, so each browser decides
when to ask whether its copy is still current. Every file BlogFlow serves under
`/static/`, built-in and your own, carries an `ETag` computed from the file's content; a
file of your own on disk also carries a `Last-Modified`. A browser asks with the `ETag`,
so a file you replace — with `cp -p`, `rsync -a`, an unpacked archive, a rollback to an
older image, or an older copy of yours taking the place of a removed one — is sent again
in full, even when the replacement carries an older modification time. A request for a
file under `/static/` that carries only `If-Modified-Since`, with no `If-None-Match`, is
answered with the file itself (200), which carries the `ETag`, so the client asks by
`ETag` thereafter; the `/.well-known/security.txt` route serves `static/security.txt`
under the same rules, `ETag` included. BlogFlow computes the `ETag` of a file of your own
on its first request after a change or after a restart, and again whenever the file's
modification time or size changes; on the machine measured that is about 0.07 ms for a
17 KB stylesheet and about 4 ms per MB, each replica computing its own. The one shape
BlogFlow cannot see is a replacement with the same modification time and the same size:
it keeps the old `ETag`, and a browser that holds the earlier copy keeps showing it. The
`touch`-at-the-source step this paragraph used to recommend is no longer needed.

`site.homepage: "static:<path>"` may name an `index.html`. If the file is a link to a
hidden file, BlogFlow shows the post list and logs `static homepage refused`. With
`--content=/data/content`, this includes a path that goes through git-sync's link, such as
`static:current/docs/index.html`, because git-sync keeps its checkouts in a hidden
directory. Use one of these instead:

- `static:docs/index.html` shows the same file if you pass git-sync's link with
  `--content`. The path then starts inside your repository, and the page updates with each
  push. This needs a version after 0.5.0 and all the settings in
  [Key Sidecar Excerpt](#key-sidecar-excerpt).

- `page:<slug>` shows a Markdown page from your pages directory.
- `static:home.html` shows an HTML file that you save as `home.html` in the directory that
  you pass with `--config`, for example as a second key in the ConfigMap that holds
  `site.yaml`. If `--config` goes through git-sync's link, with the `sidecar` strategy,
  BlogFlow follows a switch of that link under the same rules as `--content`
  ([What BlogFlow follows](#what-blogflow-follows)) and serves the new `home.html` after
  the reload. A file you change in place, such as a ConfigMap key, needs the next content
  reload or a restart.

After you change `site.homepage` in `site.yaml`, or this file, BlogFlow can show the old
homepage until the next content reload or restart. `BLOGFLOW_SITE_HOMEPAGE` overrides
`site.yaml`, and a new value takes effect only when BlogFlow starts with it.

If git-sync fetches your content, pass its link with `--content`, such as
`--content=/data/content/current`, together with the other settings in
[Key Sidecar Excerpt](#key-sidecar-excerpt). Do this only with a version after 0.5.0,
together with the upgrade or later. BlogFlow then serves `static/` from your
repository and follows each push. With `--content=/data/content`, BlogFlow does not serve
the `static/` directory of the repository.

At startup and after each content reload, BlogFlow checks `static/` and logs the
hidden files, backup files and refused links that it finds, naming the first 20:

```
level=WARN msg="static file refused" path=static/.env
level=INFO msg="static scan completed" refused=1 unreadable=0 linked_dirs_skipped=0 complete=true
```

These lines are a notice. They do not replace the `find` commands below. Only `refused=0`
together with `complete=true` means that BlogFlow found nothing to refuse when the check
ran. `complete=false` means that there can be more files that it did not report: it
stopped at 10,000 entries, could not read a file or directory, or skipped a directory
that is a link (`linked_dirs_skipped`), as it does on every check. Check those
directories and files yourself, with the `find` commands under both "Upgrading from"
headings below.

The totals count every file found, also those not named. A hidden directory is reported
once, without the files in it. The check does not report a file only because it is named
`index.html`, although it cannot be opened under `/static/`. It also does not report
`.gitkeep` files, `.git`, names that start with `.blogflow-` or, in a directory that has
a `..data` link, `..data` itself and names like `..2026_01_31_10_00_00.123`, which
Kubernetes creates for a mount. With the `watch` strategy, only a change to a `.md`,
`.html`, `.css` or `.yaml` file, or a new directory that holds one, starts a reload, so a
new `static/.env` alone is not reported until the next reload or restart.

**Publishing a security.txt file**

Save it as `static/security.txt`. BlogFlow serves it at `/.well-known/security.txt`, as
plain text, under the rules above, and does not check what it holds
([RFC 9116](https://www.rfc-editor.org/rfc/rfc9116)). BlogFlow 0.6.0 and older serve it
only at `/static/security.txt`: with those, have your proxy, ingress or CDN answer
`/.well-known/security.txt` with that address, or redirect to it. Such a rule keeps working
after an upgrade.

**Upgrading from 0.6.0 or older**

Those versions serve backup files. Do this check before every upgrade from one of them,
also from v0.5.0. Go to the directory that contains `static/`, in your content and theme
repositories and in the source of a bind mount or ConfigMap, and run:

```bash
find -L static/ ! -type d | grep -Ei '(~|\.(sql|bak|dump|old|orig|swp|swo))(\.gz)?$'
```

No output means that there is no such file now. One that you removed earlier was public
while it was there: if it held private data, follow steps 2 to 4 under "Upgrading from
v0.5.0 or older" below for it too. Treat each file in the list as already public. The
exception is a hidden file: 0.6.0 did not serve it, but v0.5.0 and older did. Every file in
the list returns 404 after the upgrade:

- If it holds private data, handle it before the upgrade, as in steps 2 to 4 under
  "Upgrading from v0.5.0 or older" below. When no old version is running any more, purge
  the whole CDN cache.
- If your pages need it, rename it, for example to `schema.sql.txt`, and update the links.
  Older versions serve the new name too.
- Delete the others if you can: after a rollback, those versions serve them again.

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
   apart from any backup files (above), but still do the other checks in this step and read
   steps 2 to 4. For each link, check
   the final target and every directory on the way to it. For a hidden directory, or a
   link to a directory, check every file below it too, also hidden files and `.git`.

   If `site.homepage` starts with `static:`, check whether that file, or a directory in
   its path, is a link.

   Then list all links in the same directory, also outside `static/`, and compare each one
   with the rules for links above:

   ```bash
   find . -name .git -prune -o -type l -ls
   ```

   These commands show only what is there today. To list every link in the history of the
   repository, with its target, run this in a full clone:

   ```bash
   git log --all -m --raw --no-renames --no-abbrev --format= |
     grep '^:[0-7]* 120000 ' | sort -u |
     while read -r a b c blob d link; do
       printf '%s -> %s\n' "$link" "$(git cat-file -p "$blob")"
     done | sort -u
   ```

   No output means no links. Commits that a force push removed are not covered.

   A relative target starts at the directory that holds the link. If BlogFlow clones the
   repository itself (`sync.repo`), a target that starts with `/` starts at the top of the
   repository. v0.5.0 published what `static` or a link in it led to: a file, or every
   file below a directory, also hidden files, `.git` and files only on the volume.
   For example, `static/r -> ..` published everything beside `static/`. Follow each link
   to its end, also through links outside `static/` and links in a linked directory. Treat
   two more kinds of target as public: one outside the directory that you pass to BlogFlow,
   because the link could change while it was being opened, and one that a linked template,
   `.md` file or `static:` homepage led to, because its text could appear on a page.

   To list every hidden file that was ever under a directory named `static`, also one that is
   gone now, run this in the same full clone:

   ```bash
   git -c core.quotePath=false log --all -m --name-only --no-renames --format= |
     grep -E '(^"?|/)static/(.*/)?\.' | sort -u
   ```

   No output means no such file in the commits of this clone. If you gave BlogFlow a directory
   that has another name in the repository as its `static/`, search for that name too. A hidden
   file that a link led to can be outside `static/`: check the targets from the list of links.

   Look at every version of each file that can hold something private, not only the last one.
   The path starts at the top of the repository:

   ```bash
   git log --all --full-history -m -p -- ':/static/.env'
   ```

   A hidden file was public if it was in the `static/` directory that v0.5.0 or older served
   while it ran, for example because it was on the branch that BlogFlow pulled. If it was only
   ever on branches that none of your BlogFlow sites used, test sites included, BlogFlow did not
   publish it, unless a link led to `.git`, which can hold other branches too. But everyone who
   can read the repository can read the file. So in a public repository, do steps 3 and 4 for it
   in any case.

   For a link, what counts is what the target held while the link existed. For both, it does not
   matter that the link or the file is gone now. If you are not sure, treat it as public. Do
   steps 2 to 4 for everything private that was public, and for `.git` if a link led to it.
2. Handle each result. More than one row can apply:

   | Found | What to do |
   |---|---|
   | A hidden file, a backup file, or any file that a link leads to, also below a linked directory, that contains a password, token or key, personal data or other private data | It was public. Remove the file or link now. Replace each password, token or key (step 3). For personal data, also start step 4 now: there can be a legal deadline |
   | A link into `.git`, or to a directory that contains `.git`, such as `static/r -> ..` | Remove it. If the repository URL ever contained a username, password or token, replace that credential (step 3). If the link was to the whole `.git` directory, or to a directory that contains it, and the repository is private, its history can have been public too, with removed files and the names and email addresses of authors. Check it as in steps 3 and 4 |
   | A link that the rules for links above do not allow, in `static/` or elsewhere, that your site needs | Replace it with a relative link that stays inside the directory, or with a copy of the file or directory. Both also work in v0.5.0, except a linked directory under `templates/`, `posts/` or `pages/`: use a copy instead. Otherwise it stops working after the upgrade, or BlogFlow does not start, as described above |
   | `static` itself, or something in it, is a link to a hidden file or directory, or leads through one, and your pages need it | Replace the link with a copy that has a public name, without any private files. Otherwise those files return 404 after the upgrade |
   | Another hidden file that a page, app or service uses by its URL, such as `.well-known/security.txt` | If it contains nothing private, save it under a public name and update the URL. If the URL must stay the same, have your proxy or CDN answer it from the new name. Save `.well-known/security.txt` as `static/security.txt`: after the upgrade, BlogFlow serves it at `/.well-known/security.txt`. If your proxy or CDN maps that address to `/static/.well-known/security.txt`, remove that rule together with the upgrade |
   | `index.html` | Rename it, for example to `guide.html`, and update links to it and to its directory |
   | `site.homepage` goes through git-sync's link, such as `static:current/docs/index.html` | Change it before the upgrade to `page:<slug>` or `static:home.html`, as described above; both also work in v0.5.0. Or pass git-sync's link with `--content` and use the path inside your repository, but only together with the upgrade. Otherwise the homepage becomes the post list |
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
     file, for any link to it, and for every address below a link to a directory, such as
     `/static/r/`, from BlogFlow and from your proxy or CDN. Otherwise the container logs
     can be lost. The entries can show who opened the file, but BlogFlow does not log
     requests that a CDN answered from its cache. They contain IP addresses, so save only
     the entries that you need, limit who can read them, and delete them when you no
     longer need them.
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

Those versions publish hidden files, backup files, link targets and directory listings
again, and do not log `static file refused`. Before you roll back:

1. Remove hidden files and backup files that contain private data, and every link that
   leads to private data, into `.git`, to a directory that contains either, or out of its
   own directory. Do this in the content and theme repositories, or in the source of a
   bind mount or ConfigMap. Clean the repository, not only the volume: with an `emptyDir`
   volume, the old version makes a fresh clone.

   To find them, run all the `find` commands above again and follow each link to its end.
   Check the links outside `static/` too: v0.5.0 can show the target of a linked template,
   `.md` file or `static:` homepage on a page. Rely on this check, not on the log: the log
   names only the first 20 refused files under `static/`, and does not check every
   directory.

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

## Content-Security-Policy rules

BlogFlow sends a `Content-Security-Policy` header, which tells the browser what a page may
load. You can change three lists:

| Setting | Environment variable | Default | What it allows |
|---|---|---|---|
| `server.csp.img_src` | `BLOGFLOW_SERVER_CSP_IMG_SRC` | `'self',https:,data:` | Images |
| `server.csp.font_src` | `BLOGFLOW_SERVER_CSP_FONT_SRC` | `'self',https:` | Fonts |
| `server.csp.style_src` | `BLOGFLOW_SERVER_CSP_STYLE_SRC` | `'self'` | CSS files. Add the hash of a `<style>` block, or `'unsafe-inline'` to allow all inline styles |

Pages that show a Mermaid diagram from your Markdown, and a `static:` homepage, always
allow inline styles.
[Theme development](theme-development.md#content-security-policy) shows the whole policy.

**If you still run v0.5.0 or older**, go to "Upgrading from v0.5.0 or older" below before
you change a setting or restart BlogFlow.

**What third-party images, fonts and embeds send to others**

When a page uses an image, font, stylesheet, script or embed from another host, the
visitor's browser contacts that host directly. The host receives the visitor's IP address,
browser details and normally your site's address, and it may set or read cookies. Name
these hosts in your privacy notice, and check whether you need the visitor's consent
first. The default theme uses no other hosts, but your posts or a custom theme can.

By default, images and fonts can come from any `https` host. To allow only your own site,
set these variables and restart BlogFlow:

```yaml
env:
  - name: BLOGFLOW_SERVER_CSP_IMG_SRC
    value: "'self',data:"
  - name: BLOGFLOW_SERVER_CSP_FONT_SRC
    value: "'self'"
```

In a shell, write `export BLOGFLOW_SERVER_CSP_IMG_SRC="'self',data:"`. Add each host that
you still need, such as `https://images.example.com`. If you added hosts to `style_src`,
remove them too. In a custom theme, also delete `<link rel="preconnect">` and
`<link rel="dns-prefetch">` tags, because the policy does not stop them.

A `static:` homepage can still load scripts, stylesheets, embeds and media from any `https`
host, and its scripts can send data to any `https` host. To stop that, remove them from the
HTML file. If you need consent for an embed, load it only after the visitor agrees.

The single quotes in `'self'` are part of the value, so keep both kinds of quotes.
[Allowing other hosts](theme-development.md#allowing-other-hosts) has all the rules for
the values.

Prefer the variables: v0.5.0 and older ignore them, but do not start with `server.csp` in
`site.yaml`. `deploy/azure` and the deployments listed in
[Server timeout rules](#server-timeout-rules) do not read `site.yaml` and need them. The
Helm chart and the `examples/k8s` manifests install BlogFlow 0.1.0 unless you change the
image, and that version ignores the variables without an error.

BlogFlow does not start if a list breaks those rules. The error names the setting or the
variable. [Server timeout rules](#server-timeout-rules)
says what happens then on each platform.

**Changing a list**

Restart BlogFlow after the change, and check the values in this log line:

```
level=INFO msg="content security policy" img_src="'self' data:" font_src='self' style_src='self' upgrade_insecure_requests=true
```

The line also has a `hint` while `img_src` or `font_src` allows any host. A content sync
does not apply a change. It logs a WARN, `Content-Security-Policy change ignored until restart`.

**Upgrading from v0.5.0 or older**

Before you stop, restart or upgrade BlogFlow, first read "Upgrading from v0.5.0 or older"
in [Metrics exposure rules](#metrics-exposure-rules), which says what to check and save
before a restart. Then check your site while the old version is still running:

1. In a clone of your theme repository, and of your content repository, run:

   ```bash
   echo "files searched: $(find . -type f \( -name '*.html' -o -name '*.js' -o -name '*.svg' \) | wc -l)"
   grep -rlEi --include='*.html' --include='*.js' --include='*.svg' \
     '<style|(^|[^[:alnum:]_-])style[[:space:]]*=|(createElement|setAttribute)\(.style' .
   ```

   The first line shows how many files were searched. If it is 0, or lower than you expect,
   nothing is proven: go to the right directory and run it again. The lines after it name
   the files that may use inline styles. If there are none, the search found none in those
   files, but still do steps 2 and 3. Ignore `mermaid.min.js` and the file of a `static:`
   homepage. An SVG file matters only if people open it directly, or if a `static:` homepage
   shows it in a frame.
2. Go through the table below.
3. Start the new version on a test machine with a copy of your theme, content and
   `site.yaml` and the same arguments, but without the git credential. Also set
   `BLOGFLOW_SERVER_TLS_TERMINATED=false` and `BLOGFLOW_SITE_BASE_URL` to the `http://`
   address that you open, or the page can load without its CSS. Open the homepage, a post and a page with a
   table, and look for `Content Security Policy` in the browser console. If your current
   site shows the same message, the upgrade does not cause it. To test pop-ups, open the
   site at `http://localhost`: at other `http://` addresses, browsers ignore the header
   that can break them, so the test proves nothing.

These things work on v0.5.0 and **break with the upgrade**:

| You have | After the upgrade | What to do |
|---|---|---|
| A theme with inline styles (`<style>` or `style="..."`) | The browser ignores them | Move them to a file in `static/css/`, which also works on v0.5.0. Or set `BLOGFLOW_SERVER_CSP_STYLE_SRC` to `'self','unsafe-inline'` together with the version |
| A theme template that writes a Mermaid diagram itself, such as `<pre><code class="language-mermaid">`. The search in step 1 does not look for these: search your templates for `mermaid`, and ignore lines that only load `mermaid-init.js` | The diagram shows black shapes | Move the diagram into a post or page, which also works on v0.5.0. Or set `BLOGFLOW_SERVER_CSP_STYLE_SRC` as in the first row |
| A theme that has its own `main.css`, or whose pages do not load `/static/css/main.css`, and tables with centered or right-aligned columns | The columns are left-aligned | Add the [table alignment rules](theme-development.md#table-alignment) to the theme's CSS. You can do this first |
| A `static:` homepage | It had no policy, and now has one. Scripts and styles written in the page still work, and so does most content from `https://` addresses. Other things can stop working, for example files from `http://` addresses on other sites, `data:` fonts, scripts that use `eval`, `<object>` and `<embed>`, and some sign-in and payment pop-ups | Read [Static homepages](theme-development.md#static-homepages), which says what the page can use. Then test it as in step 3. Also send its forms and use its pop-ups, because a lost pop-up connection shows no error |
| An HTML or SVG file under `/static/` that people open directly, or that a `static:` homepage shows in a frame | Its inline styles are ignored. An SVG shown with `<img>` is not affected | Same as the first row |
| Another site, or a second host name of your own, that loads images, scripts or stylesheets from BlogFlow | The browser blocks them | On your own pages, use addresses that start with `/static/`. Otherwise set `BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY` ([values](theme-development.md#using-your-files-on-another-site)), which v0.5.0 ignores. 0.6.0 ignores it too: there, have your proxy or CDN remove `Cross-Origin-Resource-Policy` from those files |
| A theme page that opens another site's login or payment window and waits for its answer | The answer does not arrive | Have your proxy remove `Cross-Origin-Opener-Policy` from that page, and from every page of your blog that the window shows |
| `site.base_url` starts with `https://`, or `server.tls_terminated` is `true`, and someone opens the site over plain `http://`, for example at an IP address or a node port | The page can load without its CSS, scripts and images. In Safari this also affects `http://localhost` | Use the `https://` address. For a preview, set both variables as in step 3 |

These things are **already blocked on v0.5.0** on pages with a theme, and the upgrade does
not change that: inline scripts, `onclick=` and similar attributes, scripts and stylesheets
from other hosts, `<iframe>`, `<video>` and `<audio>`. Versions before v0.4.0 also block
inline styles, so the first table row does not apply to them.

If your theme copied `base.html`, delete its
`<meta http-equiv="Content-Security-Policy" ...>` tag, before or after the upgrade. The
browser applies the tag and the header together, so a source that you add to a list can
stay blocked. The same is true for a policy that your proxy adds.

After the upgrade, check the log line above. When no old version is running, purge the
**whole** CDN cache. Otherwise an old `main.css` can leave table columns left-aligned.

**Going back to 0.6.0**

Make these changes together with the version change. 0.6.0 reports only one of the two
problems at a time.

- Remove `server.cross_origin_resource_policy` from `site.yaml`, whatever its value. 0.6.0
  does not start with it, and the error, `unknown key under server`, gives the line but not
  the name. The variable can stay, because 0.6.0 ignores it. Other sites and host names are
  then blocked again. If you need them, have your proxy or CDN remove
  `Cross-Origin-Resource-Policy` from the files under `/static/`.
- Remove every hash from `style_src`, in `site.yaml` and in `BLOGFLOW_SERVER_CSP_STYLE_SRC`.
  0.6.0 does not start with one. If your site needs the blocks, write `'unsafe-inline'` in
  place of the hash. When you return, put the hash back in place of `'unsafe-inline'`, because
  the new version does not start with both.

`kubectl rollout undo` does not restore ConfigMaps. These are only the settings of this
section: for other settings, read the CHANGELOG entries after 0.6.0.

**Rolling back to v0.5.0 or older**

v0.5.0 does not know `server.csp` and sends its own policy. The variables have no effect,
and there is no error. After the rollback:

- Pages can load images and fonts from any `https` host again, also if you narrowed the
  lists.
- On pages with a theme, other sources that you added are blocked. v0.5.0 allows
  stylesheets only from your own site, fonts from your own site and `https` hosts, and
  images from your own site, `https` hosts and `data:`.
- A `static:` homepage has no Content-Security-Policy.
- Inline styles are allowed on every theme page.
- `Cross-Origin-Opener-Policy`, `Cross-Origin-Resource-Policy` and
  `upgrade-insecure-requests` are gone.

**Before you roll back**, follow the rollback steps in
[Repository URL rules](#repository-url-rules), in their order. They say how to keep other
hosts blocked, what to do about sources that you added, and when to remove `server.csp` and
`server.cross_origin_resource_policy` from `site.yaml`, because v0.5.0 does not start with
them.

After the rollback, purge the whole CDN cache. Otherwise table columns in cached pages can
be left-aligned.

---

## Metrics exposure rules

`/metrics` shows how often each post, page and tag was viewed, request counts and
response times by route (including the webhook path), search totals, sync, webhook and
content scan results, and overlay file system and Go runtime statistics. The series of
content you remove is dropped at the next successful content reload — see [Content
analytics](#content-analytics). The numbers are totals: BlogFlow puts no visitor IP
addresses, user agents, search terms or credentials in them. Keep them private anyway,
because someone who reads them repeatedly can see what is read on your site, and when.

**If you still run v0.5.0 or older**, go to "Upgrading from v0.5.0 or older" below before
you change a setting or restart BlogFlow.

`/metrics` has no authentication: whoever can reach the port can read it. Two settings
decide where BlogFlow serves it:

| `server.ops_port` | `server.metrics_public` | Where `/metrics` is served | `metrics exposure` log line |
|---|---|---|---|
| Not set (default) | `false` (default) | Nowhere. The main port returns 404 | `served=none` |
| `9090` (recommended) | `false` | On the ops port | `served=ops` |
| Not set | `true` | On the main port, for everyone who can reach the site | WARN, `served=public` |
| `9090` | `true` | On both ports | WARN, `served=public+ops` |

The environment variables are `BLOGFLOW_SERVER_OPS_PORT` and
`BLOGFLOW_SERVER_METRICS_PUBLIC`. They override `site.yaml`. An empty one counts as not
set, so with `metrics_public: true` in `site.yaml`, `/metrics` stays public. To keep
`/metrics` off the main port, set `BLOGFLOW_SERVER_METRICS_PUBLIC` to `false`, not to an
empty value. See [Environment Variable Reference](#environment-variable-reference). Prefer
the variable for `metrics_public`, because v0.5.0 and older ignore it but do not start
with the `site.yaml` key. Some deployments do not read `site.yaml` and need the variables;
[Server timeout rules](#server-timeout-rules) lists them.

**Protecting the ops port**

BlogFlow opens the ops port on every network interface, unless you set `server.ops_host`, as
described after this list.

- **Kubernetes:** let only your scraper and your probes reach the port, with a
  [NetworkPolicy](engineering/container-security.md#network-policy). Do not publish it
  through a LoadBalancer, NodePort or Ingress.
- **Docker:** publish the port only on the host's loopback address, for example
  `127.0.0.1:9090:9090`.
- **Without a container, or with Docker host networking (`--network host`):** block the
  port in the host's firewall for everything except your scraper. With host networking,
  Docker ignores the published address.

**Opening the ops port on one address.** Without a container, or with `--network host`,
you can set `server.ops_host` (`BLOGFLOW_SERVER_OPS_HOST`) to the one address of
BlogFlow's machine that your scraper connects to: `127.0.0.1` if the scraper runs on the
same machine, otherwise the address of BlogFlow's machine in your private network. With
any address other than a loopback address, keep the firewall rule from the list above,
because everyone who can reach that address can read the port. The value is an IP address,
not a hostname. `0.0.0.0` means every IPv4 address, and `::` means every address, IPv4
too.

The address must exist when BlogFlow starts. Otherwise BlogFlow exits, the log has an
error with `ops server: listen` and the address, and your site is down too. If the address
can appear later, for example from a VPN or DHCP, start BlogFlow after it, or have your
service manager restart BlogFlow every few seconds without a limit.

In a container with its own network, and in Kubernetes, do not set a loopback address such
as `127.0.0.1`. A published port, a Kubernetes HTTP probe on the ops port and a scraper
outside the container or pod use the container's or pod's own address, and then get no
answer.

BlogFlow 0.6.0 and older do not start with `ops_host` in `site.yaml`, and they ignore the
variable: their ops port is open on every interface. Before you go back to such a version,
block the port in the host's firewall, for IPv4 and IPv6, for everything except your
scraper. Then remove the key from `site.yaml` if it is there.

**Helm chart**

Set `service.opsPort: 9090`, and set `image.tag` to a version after 0.5.0. The chart then
makes BlogFlow listen on that port and adds a port named `metrics` to the Service. If you
also set `BLOGFLOW_SERVER_OPS_PORT` under `env`, use the same number.

The chart does not render with `service.opsPort` and a `LoadBalancer` or `NodePort`
Service, because that would publish the port. Use a `ClusterIP` Service with an ingress.
Or leave `service.opsPort` at `0`, set `BLOGFLOW_SERVER_OPS_PORT` under `env`, and scrape
the pod directly or through your own `ClusterIP` Service.

`siteConfig.server.metrics_public` has no effect yet
([#383](https://github.com/khaines/blogflow/issues/383)). Set
`BLOGFLOW_SERVER_METRICS_PUBLIC` under `env` instead.

The chart and the `examples/k8s` manifests install BlogFlow 0.1.0 unless you change the
image. That version always serves `/metrics` on the main port and has no ops port, so the
settings in this section do not change that.

**Changing a setting**

BlogFlow reads `metrics_public`, `private_health`, `ops_port` and `ops_host` only at startup.
Restart it after a change, and check the `metrics exposure` line in the log. For `ops_host`,
check the address in the line `ops server listening`. A content sync also reloads the config,
but it does not change which port serves what. A changed `metrics_public`, `private_health`,
`ops_port` or `ops_host` logs a WARN,
`server.<name> change ignored until restart`, with the running and the configured value. The
other restart-scoped settings log the same shape under their own names:
`content.posts_dir`, `content.pages_dir`, `content.summary_length` and `feed.enabled`.

**If your scraper gets no data**

- `served=none`: no port is set. Set the ops port as described above.
- `served=ops`: the scraper must use the ops port, not the main port. Check that a
  NetworkPolicy or firewall lets it through. If you set `ops_host`, the log line
  `ops server listening` shows the address, and the scraper must be able to reach it. In a
  container with its own network, and in Kubernetes, remove a loopback address such as
  `127.0.0.1`: nothing outside the container or pod can reach it.

**Upgrading from v0.5.0 or older**

v0.5.0 serves `/metrics` to everyone who can reach the site, unless an ops port is set.
v0.1.0 and v0.2.0 always do. The new version does not. Your site keeps working, but a
scraper on the main port gets a 404, and alerts on BlogFlow metrics can go silent.

Before you stop, restart or upgrade BlogFlow, do steps 1 to 4 under "Upgrading from v0.5.0
or older" in [Static asset rules](#static-asset-rules), and find your row in
[Repository URL rules](#repository-url-rules). Also check that the repository can be
reached and that the credential works, because v0.5.0 may delete the checkout when it
starts and cannot fetch the repository. And do the first check under "What v0.5.0 and
older made public" below, because a restart clears the numbers in `/metrics`. Then use
every row here that fits:

| Today | What to do |
|---|---|
| Nothing scrapes `/metrics` | No setting to change: it is off after the upgrade. With Helm or `examples/k8s`, check that you set the image to the new version: the default, 0.1.0, always serves `/metrics` on the main port. Do the three checks under "What v0.5.0 and older made public" below, the first one before the upgrade |
| You scrape a separate port, and it works | Check that only your scraper and your probes can reach it, as described under "Protecting the ops port" above. Otherwise nothing |
| You scrape the main port | Follow the steps below |
| Helm, with `service.opsPort` or `service.metricsPort` set, and a `ClusterIP` Service | Follow the steps below. Until now the port did nothing unless you also set it under `env`. With the new chart, `/metrics` moves to it |
| Helm, with one of them set, and a `LoadBalancer` or `NodePort` Service | Change this first, as described under "Helm chart" above. Until you do, the new chart does not render. Argo CD and Flux then keep the old version running, with `/metrics` public |
| Helm, and the port in `service.opsPort` or `service.metricsPort` is 8080, is the same as `service.port`, or differs from the port that `env` sets | Change it before the upgrade or together with it. If `env` sets a port, use that number. Otherwise choose another free port. Until you do, the new chart does not render. Argo CD and Flux then keep the old version running, with `/metrics` public unless `env` sets an ops port |
| `sync.webhook.path` is `/metrics`, also with extra slashes | Change it together with the upgrade, for example to `/api/webhook`, and change the URL in your Git provider's webhook settings too. The new version does not start with this path. In Kubernetes, the old version then keeps running. With Docker Compose or without a container, the site is down. If you roll back, keep the new path: v0.5.0 accepts it too. If old settings bring `/metrics` back, change the URL at your Git provider back as well. Otherwise pushes get a 404, and new content does not appear |
| `sync.webhook.path` is `/healthz`, `/readyz` or `/readyz/content`, also with a slash at the end, and `server.private_health` is on | Change it together with the upgrade, for example to `/api/webhook`, and change the URL in your Git provider's webhook settings too. Versions after 0.6.0 do not start with this path. In Kubernetes, the old version then keeps running. With Docker Compose or without a container, the site is down. If you roll back, keep the new path: older versions accept it too |
| `sync.webhook.path` is any shape outside the allowed form: a percent-encoded value such as `/hook%2F`, a query such as `/hook?a=1`, an undecodable escape such as `/hook%zz`, `{$}` such as `/healthz/{$}`, a wildcard that is not the last segment, a wildcard name that does not start with a letter or `_` such as `/{1x}`, or a segment with a character outside letters, digits, `-`, `_`, `.` and `~` such as `/hook+a` or `/wéb` | Change it together with the upgrade, for example to `/api/webhook`, and change the URL in your Git provider's webhook settings too. Versions after 0.6.0 do not start with these paths. On v0.5.0 and the current main, a percent-encoded value, a wildcard that is not the last segment, or a segment with a character outside the allowed set (such as `/hook+a` or `/wéb`) started and received deliveries; a query, an undecodable escape or `{$}` started but never received one; and an unclean path, a segment with braces (such as `/hook{x}`) or a malformed wildcard name (such as `/{1x}`) panicked the router's pattern parser at startup. In Kubernetes, the old version then keeps running. With Docker Compose or without a container, the site is down. If you roll back, keep the new path: v0.5.0 accepts it too |
| You must keep scraping the main port | Set `BLOGFLOW_SERVER_METRICS_PUBLIC=true`, and block `/metrics` for the internet at your proxy or ingress. Do not put `metrics_public` in `site.yaml` before the upgrade: v0.5.0 does not start with it |

1. Choose a port that is free where BlogFlow runs. The examples use 9090, which is also
   the default port of Prometheus. If the port is in use, BlogFlow exits with
   `bind: address already in use`.
2. Let only your scraper and your probes reach that port.
3. Set the port together with the upgrade. You can also set it first, because v0.5.0
   accepts it: that takes `/metrics` off the main port at once, and going back to those
   settings later keeps it off. It needs one more restart of v0.5.0, which may delete the
   checkout if it cannot fetch the repository, so check the repository and the credential
   first. On a version before v0.5.0, set the port only together with the upgrade: those
   versions ignore the variable and do not start with `ops_port` in `site.yaml`.
   - **Helm:** set `service.opsPort: 9090`, and set `image.tag` to the new version. If you
     set the port before the upgrade, with the old chart, also set
     `BLOGFLOW_SERVER_OPS_PORT` to `"9090"` under `env`. With a `LoadBalancer` or
     `NodePort` Service, set only the variable, and leave `service.opsPort` at `0`.
   - **`examples/k8s`:** add `BLOGFLOW_SERVER_OPS_PORT` with the value `"9090"` to `env` of
     the `blogflow` container, and set its image to the new version. Scrape the pod
     itself, because the example Service has only port 8080.
   - **Docker Compose:** set `BLOGFLOW_SERVER_OPS_PORT=9090` and publish
     `127.0.0.1:9090:9090`. The current `docker-compose.yml` does both.
   - **Bare metal:** set `BLOGFLOW_SERVER_OPS_PORT=9090`, and block the port in the
     firewall.
   - **`deploy/azure`:** nothing. It already uses port 8081.
4. Point your scraper at the new port.
5. After the upgrade, look for `msg="metrics exposure" served=ops` in the log, and check
   that `up` is `1` for BlogFlow in Prometheus.

**What v0.5.0 and older made public**

If `/metrics` was on the main port, everyone who could reach your site could read its
numbers, counted since the last start. If an ops port was set, everyone who could reach
that port could read them. Versions before v0.4.0 had no view counts. None of these
versions recorded visitor IP addresses, user agents, search terms or credentials in
`/metrics`, so for `/metrics` alone there is normally no secret to replace and no visitor
data to report. Check three things:

- These versions copy the request method into the `method` label, and the client chooses
  that text. Before you stop, restart or upgrade BlogFlow, look for `method` values in
  `/metrics` that are not HTTP methods, and look in Prometheus too if you use it. Most come
  from scanners and are harmless. If one contains personal data, it was public: delete
  those series from Prometheus, and find out now whether you must report it.
- If you chose a hard-to-guess `sync.webhook.path`, treat it as known. Webhook requests
  still need a valid signature.
- If your CDN or proxy caches every path, purge `/metrics` when no old version is running.
  Otherwise it can keep serving an old copy.

This covers `/metrics` only. [Repository URL rules](#repository-url-rules) and
[Static asset rules](#static-asset-rules) have their own checks, and those can require you
to replace secrets or report a data breach.

**Rolling back to v0.5.0 or older**

v0.5.0 serves `/metrics` to everyone who can reach the site, unless an ops port is set in
the settings that it starts with.

1. Follow the rollback steps in [Static asset rules](#static-asset-rules) and
   [Repository URL rules](#repository-url-rules), but do not remove the old checkout or
   start the old version yet. v0.5.0 publishes hidden files, link targets and directory
   listings again, and it can send the current git credential to an old repository URL.
   Those steps also say not to go back to old settings.
2. If you set `server.ops_host` or its variable, first block the ops port in the host's
   firewall, for IPv4 and IPv6, for everything except your scraper, because v0.5.0 opens it on
   every interface. In every case, remove `metrics_public` and `ops_host` from `site.yaml`,
   whatever their value. Otherwise v0.5.0 exits with `field metrics_public not found` or
   `field ops_host not found`. `kubectl rollout undo` does not do this for you, because it does
   not restore ConfigMaps. The environment variables can stay: v0.5.0 ignores them.
3. Check how you go back:

   | How | `/metrics` on v0.5.0 |
   |---|---|
   | You change only the version and keep the current settings. With Helm, this means the current chart too | Only on the ops port, if you set one. Otherwise public |
   | `helm rollback`, `kubectl rollout undo`, an old Azure Container Apps revision, or an old chart, manifest, Compose or unit file | Do not go back this way. Public, unless the old settings already made BlogFlow listen on an ops port |

   If it would be public, set an ops port in the current settings and change only the
   version. An ops port that you set now does not help if you go back to old settings,
   because they replace it. If you cannot do that, block `/metrics` at your proxy or
   ingress before you start the old version.
4. Finish the steps in [Repository URL rules](#repository-url-rules): remove the old
   checkout if they tell you to, then start the old version. Then check from outside your
   network. This must print `404`, or the code that your proxy returns for a blocked path:

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' https://<your-site>/metrics
   ```

   If it prints `200`, block `/metrics` at your proxy or ingress now. Then set
   `BLOGFLOW_SERVER_OPS_PORT` and restart BlogFlow.

If you set both `metrics_public` and an ops port, scrape the ops port after the rollback:
v0.5.0 serves `/metrics` only there. Versions older than v0.5.0 do not start with
`ops_port` in `site.yaml` and ignore its environment variable. v0.2.1 to v0.4.x use
`metrics_port` instead. v0.1.0 and v0.2.0 always serve `/metrics` publicly.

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

To pull over SSH (`ssh://` or `user@host:path`), give BlogFlow two files:

| File | Variable with its path | What it must be |
|---|---|---|
| Private key | `BLOGFLOW_GIT_SSH_KEY` | The deploy key, with permissions `0600` or `0400`. If the file belongs to a different user than the one that runs BlogFlow, versions after v0.5.0 also accept `0640` and `0440`. BlogFlow logs in as the user name in the repository URL, and as `git` when the URL has none ([rules](#repository-url-rules)) |
| Known hosts | `SSH_KNOWN_HOSTS` | The public host keys of your Git server, in the `known_hosts` format |

The container image has no `known_hosts` file, so the second file is always needed there.
Copy the host keys from your Git provider's documentation, for example
[GitHub's SSH keys](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints).
Copy the lines of every key type: with only one, the connection can fail although the key is correct.
Do not rely on `ssh-keyscan` alone: it prints the key of whatever server answers.

With `0640` or `0440`, every member of the file's group can read the key, so use a group that has
no other members.

**On Kubernetes,** both files can come from a Secret volume, with a BlogFlow version after
v0.5.0. Mount the Secret only in the BlogFlow container. Set `defaultMode: 0400` on the volume
and `fsGroup: 65532` in the pod's `securityContext`. The key then belongs to root, and
BlogFlow's group can read it. Without `defaultMode`, every user can read the key, and BlogFlow
refuses it. Without `fsGroup`, user 65532 cannot read it. Do not run BlogFlow as root: it then
refuses a key that the group can read. [Pattern 3](#authentication-setup-1) shows all the
settings.

BlogFlow reads the private key only when it starts. To replace it, add the new key at your Git
provider, change the file or the Secret, and restart BlogFlow. Delete the old key at the
provider after BlogFlow has pulled with the new one.

If a file is missing or wrong, BlogFlow starts but cannot pull. A site that already has a
checkout keeps its old content. A new site shows only the built-in pages. Look for these
errors in the log:

| Error contains | What to do |
|---|---|
| `unable to find any valid known_hosts file` | Set `SSH_KNOWN_HOSTS` to the path of the file inside the container, and check that the file is mounted |
| `knownhosts: key mismatch` | The server sent a key that is not in your file. Compare your file with all the keys that your provider publishes, and correct the lines that are missing or different. If your file already has all of them, somebody may be intercepting the connection: do not add the key that the server sent |
| `knownhosts: key is unknown` | Your file has no line for this host and port. Add the lines that your provider publishes. For a port other than 22, the name in the line is `[host]:port` |
| `permission denied` | Make both files readable for the user that runs BlogFlow. In the container image, that is user 65532. On Kubernetes, check `fsGroup`, as described above |
| `SSH key not accessible` | Set `BLOGFLOW_GIT_SSH_KEY` to the path of the key inside the container, and check that the file is mounted |
| `unsafe permissions` | Set the permissions of the key file to `0400`. For a Kubernetes Secret volume, set `defaultMode: 0400`. If the message then shows `440`, BlogFlow is v0.5.0 or older, or it runs as root: see the Kubernetes paragraph above |
| `unable to authenticate` | The Git server did not accept the key. Add its public half as a deploy key to the repository in `sync.repo`, then restart BlogFlow |
| `loading SSH key`, without `permission denied` | The file is not a private key that BlogFlow can use. `BLOGFLOW_GIT_SSH_KEY` must be the path of the private key, not of the `.pub` file, and the key must not have a passphrase |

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
| Another scheme, a URL that cannot be read, a value with `?` or `#`, an `http://` or `https://` URL with `%3F` or `%23` in its path, or a value that is blank or has whitespace around it | Refused | Refused |

"A git token is configured" means `BLOGFLOW_GIT_TOKEN` or
`BLOGFLOW_GIT_TOKEN_FILE` is set, even if `BLOGFLOW_GIT_SSH_KEY` is set too. A
git token works only with `https://`. For `ssh://` or `user@host:path`, follow
[SSH key requirements](#ssh-key-requirements).

`user@host:path` is refused if the user name contains `:` or the path contains
`@`, because a token typed without `https://` looks like that. Use an `https://`
or `ssh://` URL instead, and write `@` in the path as `%40`.

Versions after 0.6.0 do not start with a repository URL or path that contains
`?` or `#`, or with an `http://` or `https://` URL that has `%3F` or `%23` in
its path. If you upgrade with such a URL, correct it together with the version.
What to do:

| Where it is | What to do |
|---|---|
| At the end, such as `?tab=readme`, `#readme` or a single `?` | Remove it and everything after it |
| In front of a token, such as `?access_token=…` | Remove it and everything after it. Set a token with `BLOGFLOW_GIT_TOKEN` and use an `https://` URL |
| In a password | Write `?` as `%3F` and `#` as `%23` |
| In the name of a repository on a server | Rename the repository, or fetch it [over SSH](#ssh-key-requirements) with its full path on the server and `%3F` or `%23`, such as `ssh://git@host/srv/git/notes%231.git`. It cannot be fetched over HTTPS |
| In a local path | Rename the directory, or use a `file://` URL with `%3F` or `%23`. Both need the development opt-in |

v0.6.0 and older can write a token in a query or fragment to the log and to
trace spans, and send it to the server as part of the address. v0.5.0 and older
can also write a password there if its `?` or `#` was not encoded. If a token,
or a password with an unencoded `?` or `#`, was ever in the URL this way,
replace it when no older version is running any more, even if your site worked:
the old one can still be in stored logs, traces and backups, and in
`.git/config` on the content volume. BlogFlow cannot recognize a token in the
host name or the path of the URL, and logs it.

With `BLOGFLOW_GIT_SSH_KEY`, BlogFlow logs in as the user name in the repository
URL, and as `git` when the URL has none. In a `user@host:path` URL, that is the
part before the `@`. In an `ssh://` URL, it is the name before the `@`, without
a password after a `:`, and with percent escapes decoded:
`ssh://deploy:pw@host/repo.git` logs in as `deploy`, and
`ssh://deploy%40corp@host/repo.git` as `deploy@corp`. In `user@host:path`, BlogFlow logs the user name only if it is `git`, and shows any other as `[REDACTED]`: `deploy@github.com:org/repo.git` is shown as `[REDACTED]@github.com:org/repo.git`. A `user@host:path` URL that has a password, or a character that form does not allow, such as `%` or `+` in the user name, is shown as `[unparseable URL redacted]`. In an `ssh://` URL, BlogFlow removes the user name from the URL it logs. If you typed a token as the
user name, write `git` instead and replace the token: BlogFlow now sends that
name to the server, and v0.6.0 and older write it to the log and to trace
spans for a `user@host:path` URL. If you keep the content volume, the old name
stays in its `.git/config`. BlogFlow then fetches from the corrected URL, but
logs `sync.repo no longer matches the URL this checkout was cloned from` at
every start. To end this, correct the `url` line in that file, or start with an
empty content volume.

**Before you upgrade, check a repository URL that has a user name other than
`git`**, such as `deploy@github.com:org/repo.git` or
`ssh://deploy@host/org/repo.git`. This version sends that name to the server;
v0.6.0 and older ignored it and logged in as `git`. A site that has a name its
server does not accept stops pulling after the upgrade: change the user name to
`git` or remove it, together with the version. A server that needs another user
name, such as AWS CodeCommit, works only with this version, and stops pulling
again after a rollback.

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
argument. Then find your row. If more than one fits, use the lowest one. If the
row with `?` and `#` fits too, also do what it says, but do not set or replace a
token until only the new version runs:

| Repository URL, now or at any time in the past | What to do |
|---|---|
| Not set, or always `https://`, `ssh://` or `user@host:path` | Nothing. Upgrade as usual |
| With `?` or `#`, with `%3F` or `%23` in an `http://` or `https://` path, or `user@host:path` with a token as the user name | If the URL still has this, correct it together with the version, as described above. If a token, or a password with an unencoded `?` or `#`, was in the URL this way, replace it when no older version is running any more |
| `file://`, a local path, or a value with whitespace around it | Correct it together with the version |
| `git://`, or `http://` if no git token, username or password has been used then or since | Change it to `https://`, `ssh://` or `user@host:path` together with the version. For `ssh://` or `user@host:path`, add both files from [SSH key requirements](#ssh-key-requirements) in the same change. Do not add a git token until the upgrade is finished |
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
   `user@host:path`, add both files from [SSH key requirements](#ssh-key-requirements) in this
   step too.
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
- **Azure Container Apps, set up as in `deploy/azure`:** the new revision does not become
  healthy, and the older one stays active. If your `container-app.bicep` has a `traffic` rule
  with `latestRevision: true`, a full deployment has applied it, and nobody has moved the
  traffic by hand since then,
  [Microsoft documents](https://learn.microsoft.com/en-us/azure/container-apps/revisions#zero-downtime-deployment)
  that traffic does not switch to the latest revision until it is ready. Older copies of the
  template do not have this rule. In every case, open the site, and check which revision
  receives the traffic with the command in
  [`SETUP.md`](../deploy/azure/SETUP.md#7-first-deploy). The `Deploy` workflow waits up to
  about 5 minutes for the new revision, then fails and deactivates nothing.

If you need the development opt-in, set `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO` rather
than the `site.yaml` key. You can set it before the upgrade, because v0.5.0
ignores it. If this restarts v0.5.0 or older, first read "Upgrading from v0.5.0 or
older" in [Metrics exposure rules](#metrics-exposure-rules), which says what to check and
save before a restart. With the key in a ConfigMap, an older pod that restarts during the
rollout will not start.

**Rolling back to v0.5.0 or older**

These versions do not have the security fixes made since then. Go back only for as long
as you must.

Before every rollback, do all ten, in this order. If Argo CD or Flux manages the
deployment, change settings in Git, because it can undo a change made by hand:

- **Remove hidden files.** Do step 1 under "Rolling back to v0.5.0 or older" in
  [Static asset rules](#static-asset-rules), if you have not done it yet, and then
  continue here: those versions publish hidden files again.

- **Replace files that the old version blocks.** Do this only if you added sources to
  `server.csp` or its variables. On pages with a theme, those versions block stylesheets
  from other hosts, fonts that are not from your own site or an `https` host, and images
  that are not from your own site, an `https` host or `data:`. No added header can allow
  them. Copy the files that you need to `static/` in your theme or content repository and
  link to them there. This works in the new version too.

- **Keep other hosts blocked.** Do this only if you narrowed `img_src` or `font_src` under
  `server.csp`, or their variables. Those versions ignore the lists, so other hosts can see
  your visitors' IP addresses again. Have your proxy or CDN add a second header with your
  lists to every page now, for example
  `Content-Security-Policy: img-src 'self' data:; font-src 'self'`. Put spaces between the
  sources, not commas. Add it, and do not replace the header that BlogFlow sends: the
  browser applies both. If you cannot add a header, put
  `<meta http-equiv="Content-Security-Policy" content="img-src 'self' data:; font-src 'self'">`
  first in the `<head>` of your theme's `base.html` and of a `static:` homepage. If you use
  the default theme, remove the images of other hosts from your posts instead. When you
  return to the new version, first set your lists again and check them in the startup log.
  Then remove the header or the tag, because it also blocks sources that you add later.

- **Change links that the old version does not know.** No template that the old version
  reads may use `postURL`, `pageURL` or `tagURL`. With one of them, it does not start, or it
  answers `500` on some pages, which the health checks do not notice. Run
  `grep -rnE 'postURL|pageURL|tagURL' --include='*.html' .` in every directory that you give
  to BlogFlow with `--theme`, `--content` or `--config`, or in its repository. If it finds
  nothing, go to the next point of this list.

  1. Copy all of these directories to a test machine. In the copies, replace the functions
     until the `grep` finds nothing:

     | Function | Write instead |
     |---|---|
     | `{{ postURL .Slug }}` | `/posts/{{ .Slug }}` |
     | `{{ postURL .Post.Slug .Site.BaseURL }}` | `{{ .Site.BaseURL }}/posts/{{ .Post.Slug }}` |
     | `{{ pageURL .Page.Slug .Site.BaseURL }}` | `{{ .Site.BaseURL }}/pages/{{ .Page.Slug }}` |
     | `{{ tagURL . }}` | `/tags/{{ lower . }}` |

  2. Start the old version with only the copies (`--theme`, `--content`, `--config`) and no
     git credential. In that `site.yaml`, keep only `search` and `content`. Open a page for
     every changed template (`/posts/does-not-exist` for `404.html`). Each must look like
     your site and contain the links that you changed.
  3. Publish the tested templates, but do not restart BlogFlow: the old version reads them
     when it starts. Then get what it will read: a fresh clone of the branch, tag or commit
     that BlogFlow or git-sync uses, or the mounted directories of every host. `diff -r` must
     find no difference between its `templates/` directories and the tested ones. After the
     rollback, open the same pages on your site.

  With these links, slugs and tags that hold `?`, `#` or a code such as `%2F`, and tags that
  hold `/`, do not open, in either version. Put the functions back when you have returned to
  the new version and no old version is running.

- **Keep `/metrics` private.** v0.5.0 serves it to everyone who can reach the site, unless
  an ops port is set in the settings that it starts with. To keep the current settings
  and change only the version, set the ops port in them now. To go back to old settings,
  check that BlogFlow already listened on an ops port with them. In the v0.5.0 Helm
  chart, `service.opsPort` alone did not do that. If you can do neither, or go back to a
  version before v0.5.0, block `/metrics` at your proxy or ingress first. If you set
  `server.ops_host` or its variable, block the ops port in the host's firewall, for IPv4 and
  IPv6, for everything except your scraper before you go back: v0.5.0 opens the port on every
  interface. After the
  rollback, check that `https://<your-site>/metrics` does not return `200`.

- **Check the repository.** Check that it can be reached and that the credential works. Set the
  credential with `BLOGFLOW_GIT_TOKEN` or `BLOGFLOW_GIT_SSH_KEY`, not in the URL: v0.5.0 and
  older write what follows a `?` or `#`, and every user name in `user@host:path`, to the log and
  to trace spans. If a token or password was ever in one of these places, replace it before you
  go back, and then check again that the credential works. v0.5.0 may delete the checkout when a
  fetch fails, and the site then has only the embedded defaults until a clone succeeds. Only the
  `poll` strategy tries again by itself. Otherwise, restart BlogFlow when the repository can be
  reached.

  **If BlogFlow reads an SSH key that the file's group can read,** v0.5.0 and older refuse the
  key and do not pull. With an `emptyDir`, the site then shows only the built-in pages. The group
  can read a key from a Kubernetes Secret volume with `fsGroup`, and every key file with mode
  `0640` or `0440`. A key that only git-sync reads is not affected.

  Outside Kubernetes, first make BlogFlow's user the owner of the file and set its mode to `0400`.
  On Kubernetes, change to a token first: while the new version still runs, set an `https://`
  repository URL and `BLOGFLOW_GIT_TOKEN`, and remove `BLOGFLOW_GIT_SSH_KEY`, because it wins over
  the token. Restart BlogFlow. The log must contain `repository cloned successfully` or
  `repository already up to date`. Your repository URL has then changed, so do not skip "Remove the
  old checkout" in the numbered steps after this list.

  **If your repository URL has a user name other than `git`**, v0.6.0 and older
  ignore it and log in as `git`. A server that needs that name, such as AWS
  CodeCommit, then refuses the pull: do not roll back such a site, unless you
  accept that it stops updating and may fall back to the built-in pages, as
  described above. No setting makes the old version use that name.

- **Check your proxy.** Those versions accept `X-Request-Id`, `traceparent`, `tracestate` and
  `baggage` from everyone, so keep the proxy settings that remove or replace them, also when you
  return to the new version. With tracing on, v0.5.0 also sends visitors' IP addresses to your
  trace backend again. To prevent that, remove `OTEL_TRACES_EXPORTER` together with the version
  change, and set it again when you return.

  Do the rest of this step only if `server.trusted_proxy_cidrs` is not empty. v0.5.0 reads
  only the first `X-Forwarded-For` line of a request. If your proxy adds a second line
  instead of extending or replacing the visitor's, visitors can choose their own `client_ip`
  and get past `sync.webhook.allowed_ips`, although a delivery still needs a valid signature.
  Make the proxy send one line first. If you cannot, or are not sure, take the proxy out of
  the list together with the version change; `kubectl rollout undo` does not do this for you.
  Then all webhook requests come from the proxy's address and share one limit. If you use
  `allowed_ips`, change it to the proxy's address in the same change, not earlier. It then
  lets in everyone who comes through the proxy, so limit the webhook path to your Git
  provider's addresses at the proxy.

  If you took the proxy out of the list, put it back when you return to the new version,
  together with the version change, not before it. If you also changed `allowed_ips`, set it
  back to your Git provider's addresses in the same change: with only the list restored, every
  delivery gets a `403`, and with neither, everyone who comes through the proxy still passes
  `allowed_ips`.

- **Plan a restart after every push.** Do this in these two cases:

  **With `sync.strategy: webhook`:** v0.5.0 answers a delivery with `200` but does not pull, and
  it ignores `sync.poll_interval`, so a push appears only after a restart. Until then, a post
  that you removed stays public. Do only
  the third of the steps below, and do "Check the repository" above again before each restart.

  **If `--content` goes through git-sync's link,** such as `/data/content/current`: those
  versions read the link only when they start. After a push, the site is empty, or it still
  shows the old content with the posts that you removed, until you restart BlogFlow. Do all
  three steps:

  1. Remove `--stale-worktree-timeout` from git-sync's arguments, together with the version
     change. git-sync then deletes the old checkout at once, so a forgotten restart normally
     shows as an empty site and not as a removed post that stays online.
  2. Keep `--content`, `--link` and the init container. Without the init container, v0.5.0 can
     create a directory where git-sync needs its link, and git-sync then cannot publish.
  3. While the old version runs, restart BlogFlow after every push, for example with
     `kubectl rollout restart deployment/blogflow -n blogflow`. Then open a page that the push
     changed. If the push removed a post, check that its address returns 404.

  If you did step 1, add `--stale-worktree-timeout=10s` again when you return to the new
  version, together with the version change.

- **Fix empty variables.** The new version ignores a number, `true`/`false` or duration
  variable that is set but empty, and an empty `BLOGFLOW_SYNC_BRANCH` or
  `BLOGFLOW_SYNC_SPARSE_DIRS`, and names them in its log line `empty env vars ignored`.
  With most of them, v0.5.0 does not start, and logs `cannot parse env var`. With the two
  sync variables, v0.6.0 and older start and silently replace the `site.yaml` value: an
  empty branch variable publishes `main` whatever `sync.branch` says, and an empty sparse
  list checks out the whole repository, so directories left out on purpose, such as
  `static/`, `templates/` and `scripts/`, become part of the published tree. Give each one
  the value that you want, or remove it. If an ops port variable is empty, set a port
  instead of removing it: see "Keep `/metrics` private" above.

  If you go back to old settings, check those for empty variables too. Also check that
  they do not set `BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS` without an address. With the webhook
  strategy, v0.5.0 then accepts correctly signed deliveries from every address, and only
  logs a warning.

- **Remove the newer keys from `site.yaml`, last.** First read the rest of this section.
  Remove the keys together with the version change, or just before you start the old version,
  and do not restart the new version after it. Without the keys, the new version uses the
  defaults for them, and it does not start if your repository URL needs
  `sync.allow_insecure_repo`. Remove `sync.allow_insecure_repo`, `server.metrics_public`,
  `server.ops_host`, `server.cross_origin_resource_policy` and `server.csp`, with everything
  under it, if they are there, whatever their value. Those versions exit with
  `field <name> not found`, for example `field csp not found`. `kubectl rollout undo` does
  not do this for you, because it does not restore ConfigMaps. Their environment variables
  can stay, because those versions ignore them. Of the keys that have an effect, v0.5.0 knows
  all but the ones named here. Also remove every setting that the log line `settings without
  effect ignored` names, in `site.yaml` and in the environment: v0.5.0 does not start with
  some of their values, such as `theme.path: /data/theme`.
  Versions before v0.5.0 also exit on
  other settings and arguments that they do not know, such as `server.ops_port` and
  `search`, and name them in the error. Before you go back that far, start the old version
  on a test machine with a copy of your `site.yaml` and the same arguments, but without
  the git credential. Remove what it names until the log says `configuration loaded`. This
  also removes the protection that a setting gave, for example the address list in
  `sync.webhook.allowed_ips`. Make the same changes in the real settings together with
  the version. If your health probes use the ops port, point them to the main port in the
  same change.

Then think of every repository URL that this deployment or its content volume has
ever had, in `site.yaml`, `BLOGFLOW_SYNC_REPO`, `--content-repo`, or the `--repo`
argument of a git-sync sidecar. Ignore a username, password or token in the URL
when you compare.

- **There was never one, or it was always the same `https://`, `ssh://` or
  `user@host:path` URL:** follow the steps below, but skip step 2.
- **Anything else, however long ago it changed:** follow all the steps below.

In the second case, v0.5.0 can send the current credential to the old URL, even
over `http://`. The old URL can come back from the old settings or from the old
checkout. Emptying the volume does not protect you from the old settings, and
correct settings do not protect you from the old checkout.

1. **Keep the current settings, and change only the version.** Do not use `helm rollback`,
   `kubectl rollout undo`, an old Azure Container Apps revision, a reverted Git commit, or an
   old manifest, values, Compose, `.env` or unit file, even if the content volume is empty. They
   can bring back the old URL or a secret that you replaced, and undo what you changed above.
   Without a revision number, the first two go back one step only, and that step need not be the
   upgrade. They can then report success while the new version keeps running. If you want an old
   setting back, change it in the current settings, and check it against the ten steps above.

   Make sure that every place that sets the URL has the current one, and that it is `https://`,
   `ssh://` or `user@host:path`. Then stop what would put the new version back:
   - **Argo CD or Flux:** pause its sync until step 3.
   - **The `Deploy` workflow of this repository,** if your fork or copy uses it: disable
     it until you upgrade again, under **Actions** in the browser or with
     `gh workflow disable deploy.yml --repo <owner>/<repo>`. Its next run would deploy a
     build of `main`. Disabling does not stop a run that already exists: let a running one
     finish, and cancel those that are queued or wait for approval.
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
3. Change the version in the current settings, and start BlogFlow. If the ten steps above told
   you to change a setting together with the version, make both changes at once.
   - **Argo CD or Flux:** commit the old image tag and every setting that you changed for the
     rollback, then resume the sync. Keep the chart or manifests of the new version, because
     those from v0.5.0 can make `/metrics` public. Do not use the commands below.
   - **kubectl,** not for a Helm release: set the old image in your manifest too, or the next
     `kubectl apply` puts the new version back. If you also change a setting, change both in the
     manifest and apply it, instead of the first command. Add `-n <namespace>` to both
     commands; the second one is only needed if you scaled to 0, with your own replica count:

     ```bash
     kubectl set image deployment/blogflow blogflow=ghcr.io/khaines/blogflow:0.5.0
     kubectl scale deployment/blogflow --replicas=1
     ```

   - **Helm** (this also restores the replica count; add `-n <namespace>` if you use one, and with
     Helm 4 add `--force-conflicts` if it reports a conflict on `.spec.replicas`). Use the chart of
     the new version, not the one from v0.5.0, and keep `--reuse-values`. Otherwise you can lose the
     ops port, and `/metrics` is then public. If you keep a values file, change the tag there too. If
     you also change a setting, put it in that file or a new one, and add `-f <values-file>`. An `env`
     list there replaces the old one, so list every variable that you want to keep, also the ops port.
     To remove all variables, write `env: []`: without `env` in the file, the old list stays.

     ```bash
     helm upgrade blogflow deploy/helm/blogflow/ --reuse-values --set image.tag=0.5.0
     ```

   - **Azure Container Apps** (this changes only the image, in a new revision; if you also
     change a setting, add `--set-env-vars` or `--remove-env-vars`):

     ```bash
     az containerapp update --name <app-name> --resource-group <rg-name> \
       --container-name blogflow --image ghcr.io/khaines/blogflow:0.5.0
     ```

   - **Docker Compose:** set the old image, then run `docker compose up -d`.
   - **Bare metal:** stop BlogFlow if it is running, put the old binary back and start it.
4. Check that the old version runs and has your content:
   - **Kubernetes:** wait for `kubectl rollout status deployment/blogflow -n <namespace>` to
     finish. If it does not, the new version may still be serving. `kubectl describe pod` and
     the log of the pod that is not ready say why.
   - **Azure Container Apps:** list the revisions with the command in
     [`SETUP.md`](../deploy/azure/SETUP.md#7-first-deploy). When the revision from step 3
     (`latestRevisionName` in the output of its command) is healthy and receives all traffic,
     deactivate every other active one, with the command in step 2 of the upgrade steps above.
     Until then, they keep running, and you keep paying for them.
   - **Everywhere:** in the BlogFlow log, the line `blogflow starting` must show the old
     version. Unless you skipped step 2, there must also be a `clone complete` with the
     current repository URL. If a git-sync sidecar fetches the content, check the git-sync
     log instead of `clone complete`. Then open your site.

### Webhook secret

With `sync.strategy: webhook`, BlogFlow checks the HMAC-SHA256 signature of every delivery
with this secret. Use the same value in your Git provider's webhook settings or, if you use the
workflow from [Content Deploy Setup](content-deploy-setup.md), in its GitHub Actions secret.
The secret must be at least 32 bytes long, for example from `openssl rand -hex 32`. Never put
it in `site.yaml`. Set it in one of two ways:

| Variable | Value | BlogFlow version |
|---|---|---|
| `BLOGFLOW_WEBHOOK_SECRET_FILE` | The path of a file that contains only the secret | v0.2.0 and later |
| `BLOGFLOW_WEBHOOK_SECRET` | The secret itself | All |

Prefer the file. The variable can be read in the process environment, for example in
`/proc/<pid>/environ` or with `docker inspect`.

- **If both are set, the file wins.** If the file is missing, unreadable or too short, BlogFlow
  does not start, even if the variable is correct. Remove the variable, or the secret stays in
  the environment.
- Set `BLOGFLOW_WEBHOOK_SECRET_FILE` to the path, not to the secret: BlogFlow logs this value
  if it cannot read the file.
- Spaces and line breaks at the start and the end of the file are ignored. In the variable,
  they are part of the secret.
- Only BlogFlow should be able to read the file. The container image runs as user 65532. In
  Kubernetes, mount the Secret with `defaultMode: 0400`, and set `fsGroup: 65532` in the pod's
  `securityContext`.
- The Helm chart and `examples/k8s/webhook` set the variable, because their default image,
  0.1.0, ignores the file ([#422](https://github.com/khaines/blogflow/issues/422)). They mount
  the secret as a file too, but BlogFlow does not read that file.
- v0.1.0 does not start with only `BLOGFLOW_WEBHOOK_SECRET_FILE`. Before you go back to it,
  also set `BLOGFLOW_WEBHOOK_SECRET`, and follow the steps in
  [Repository URL rules](#repository-url-rules).

#### Change the secret or another webhook setting

BlogFlow applies the secret, `sync.strategy` and everything under `sync.webhook` only when it
starts. Restart it after every change. The old secret stays valid, and an address that you
removed from `allowed_ips` stays allowed, until every old BlogFlow process has stopped. If you
remove an address because of an attack, block it at your proxy or firewall first.

If this restarts v0.5.0 or older, first read "Upgrading from v0.5.0 or older" in [Metrics
exposure rules](#metrics-exposure-rules), which says what to check and save before a restart.

If a content sync reloads a changed config, BlogFlow logs a WARN, such as
`sync.webhook.allowed_ips change ignored until restart`. Do not wait for it: with the webhook
strategy, BlogFlow does not watch `site.yaml`. If the log
contains `config reload failed`, for example because the new secret file is too short, correct
the cause before you restart, or BlogFlow does not start.

#### Replace the webhook secret

From step 2 until the restart in step 4, BlogFlow refuses deliveries with `401`, or with `429`
after many in one minute. This is expected. If you run v0.5.0 or older, first read "Upgrading
from v0.5.0 or older" in [Metrics exposure rules](#metrics-exposure-rules), which says what to
check and save before a restart.

**If the old secret has leaked,** first read the paragraph about that after step 6: it says what
to save before the restart.

1. **Make a new secret** with `openssl rand -hex 32`.
2. **Change it at every sender:** in the webhook settings of your Git provider or, for the
   Deploy Content workflow, in the repository secret `BLOGFLOW_WEBHOOK_SECRET`. Then push to
   the branch that BlogFlow serves, for example with
   `git commit --allow-empty -m "Test the webhook secret" && git push`. The delivery, or the
   workflow run, must show `401`. If it shows `200`, that sender still uses the old secret.
3. **Give BlogFlow the new secret:** in the Kubernetes Secret, in the secret file, or in
   `.env`. If the Kubernetes Secret comes from a manifest, such as `secret.yaml` in
   `examples/k8s/webhook`, or from a secret store, change it there and apply it. Otherwise the
   next `apply` or sync brings the old secret back.
4. **Restart BlogFlow.** Until then, it does not use a changed file or Secret.
   - **Kubernetes:** `kubectl rollout restart deployment/blogflow -n blogflow`, then
     `kubectl rollout status deployment/blogflow -n blogflow`. It must end with
     `successfully rolled out`. If it does not, the old pod still accepts the old secret:
     look in the new pod's log, and see
     [Troubleshooting](content-deploy-setup.md#troubleshooting).
   - **Docker Compose:** `docker compose up -d --force-recreate blogflow`. Do not use
     `docker compose restart`: it does not read a changed `.env`.
   - **Without a container:** restart the service. The log must have a new `server ready` line.
5. **Push once more.** The delivery must show `200`. If it shows `401`, BlogFlow and the sender
   still have different secrets: check steps 2 to 4 again. For any other answer, check that
   BlogFlow is running, and see [Webhook status codes](#webhook-status-codes).
6. **Check the site.** v0.2.0 to v0.5.0 fetch only when they start: restart them once more
   first. If a later version pulls, wait for the log line that starts with `webhook sync:`, has
   `trigger=webhook` (0.6.0 does not write this field) and follows the delivery of step 5. If it
   says `pull failed` or `rescan failed`, correct the cause
   and push again. Then the newest post must open. If you removed a post since step 2, its
   address must answer `404`. Later versions that pull also do so when they start, so the restart
   in step 4 already brings in the refused pushes.

**If the old secret has leaked,** do the steps without a pause. Only the restart makes the old
secret invalid. Save BlogFlow's log just before you restart, because the restart can delete it:
it can show which addresses sent requests to the webhook path. The log also has the addresses of
your visitors, so delete the copy when you no longer need it. If you cannot change a sender at
once, do steps 1, 3 and 4 now, and then push once. The delivery must show `401`: this proves
that BlogFlow refuses the old secret. If it shows `200`, BlogFlow still uses the old secret:
check steps 3 and 4 again. Change the sender as soon as you can, without the test in step 2, and
continue with step 5. If the Git token was in the same place, for example in `.env`, replace it
too. Old manifests, `.env` files and Helm revisions still hold the old secret: do not go back to
them.

#### Captured deliveries

BlogFlow accepts a correctly signed delivery again if someone sends it again. The signature
covers only the body and does not expire. It does not cover `X-GitHub-Delivery`, so remembering
delivery IDs would stop nobody.

- **What a repeat does:** the same as a new delivery. BlogFlow publishes what your branch holds
  now or, if it does not pull, what is on disk. The sender cannot choose the content, or bring
  back a post that you removed there. If you turn off the webhook at your Git provider, repeats
  still work. With `sync.poll_interval`, BlogFlow also publishes new commits without any
  delivery.
- **What limits it:** if BlogFlow pulls, each BlogFlow process starts at most one fetch every
  10 seconds, from however many addresses the requests come. If it does not pull, each
  accepted delivery rescans the disk, one after the other, and only `rate_limit` for each
  client address limits them. Let only your sender's addresses reach the webhook path.
- **What it can block:** repeats use up the budget of the address they come from. If your Git
  provider reaches BlogFlow from the same address, for example behind a proxy that is not in
  `server.trusted_proxy_cidrs`, a real push can get `429`. A 429 here means that push was not
  applied. It goes online at the next accepted delivery, once the pull or rescan it starts
  succeeds, at a restart, at a manual redelivery (which can itself get a `429`) within GitHub's
  3-day window, or, when BlogFlow pulls and `sync.poll_interval` is set, at a later pull on the
  interval that succeeds; GitHub does not automatically redeliver failed deliveries. List the
  proxy, and after a `429` push again.
- **If you think that somebody captured a delivery,**
  [replace the secret](#replace-the-webhook-secret).

---

## Environment Variable Reference

The table below covers the most common deployment variables. For server tuning
and feed options, see the inline comments in the config examples above.

An environment variable overrides the same setting in `site.yaml`. If the setting is a
number, `true`/`false` or a duration, an empty variable counts as not set: the value from
`site.yaml` applies, or the default if there is none. That can be more open than you want:
to close something, write the value, for example `false` or `0`. The log line
`empty env vars ignored` names these variables. A value of only spaces is an error, and
BlogFlow does not start.

For lists and texts, an empty variable does have an effect. BlogFlow does not start with
an empty `BLOGFLOW_SERVER_CSP_*`, `BLOGFLOW_SERVER_OPS_HOST` or
`BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY` variable or, with `sync.strategy: webhook`, an empty
`BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS`. An empty `BLOGFLOW_SYNC_BRANCH` or
`BLOGFLOW_SYNC_SPARSE_DIRS` counts as not set instead: `sync.branch` or `sync.sparse_dirs`
from `site.yaml` applies — for `sync.sparse_dirs`, the whole repository when `site.yaml`
sets no list — and the log line `empty env vars ignored` names the variable. To check out
the whole repository on purpose, set `sync.sparse_dirs: []` in `site.yaml` or remove the
key. A `BLOGFLOW_SYNC_SPARSE_DIRS` that names no directory — only spaces or commas, or
dot forms such as `.` and `posts/..` — or that holds an absolute entry or one that leaves
the repository, such as `/` or `../etc`, is an error, and BlogFlow does not start.
Any other empty list or text replaces the value from `site.yaml`.
BlogFlow then does not start if the setting needs a value, such as `BLOGFLOW_SITE_BASE_URL`.
The webhook secret, the Git token, the SSH key path and the two `_FILE` variables are
different: if they are empty, they count as not set.

| Variable | Description | Default | Used by |
|---|---|---|---|
| `BLOGFLOW_SYNC_STRATEGY` | Sync strategy: `watch`, `webhook`, `sidecar` | `watch` | All patterns |
| `BLOGFLOW_SYNC_REPO` | Content repo URL: `https://`, `ssh://` or `user@host:path`. See [Repository URL rules](#repository-url-rules) | — | Patterns with a content repo |
| `BLOGFLOW_SYNC_ALLOW_INSECURE_REPO` | Allow plaintext (`http://`, `git://`) and local (`file://`, bare path) repo URLs — development only | `false` | Local development |
| `BLOGFLOW_WEBHOOK_SECRET` | HMAC-SHA256 webhook secret (≥ 32 bytes). See [Webhook secret](#webhook-secret) | *(this or the file is required for webhook)* | Webhook patterns (3, 4) |
| `BLOGFLOW_WEBHOOK_SECRET_FILE` | Path to a file holding the webhook secret, for mounted secrets (v0.2.0 and later). Used instead of `BLOGFLOW_WEBHOOK_SECRET` if both are set | — | Webhook patterns (3, 4) |
| `BLOGFLOW_GIT_TOKEN` | Git PAT or GitHub App token | — | Webhook patterns (3, 4) |
| `BLOGFLOW_GIT_TOKEN_FILE` | Path to a file holding the git token, for mounted secrets. Used instead of `BLOGFLOW_GIT_TOKEN` if both are set | — | Webhook patterns (3, 4) |
| `BLOGFLOW_GIT_SSH_KEY` | Path to SSH private key file. See [SSH key requirements](#ssh-key-requirements) | — | Webhook patterns (3, 4) and `sync.strategy: poll`, with an SSH repository URL |
| `SSH_KNOWN_HOSTS` | Path to a `known_hosts` file with the host keys of your Git server. Needed to pull over SSH. See [SSH key requirements](#ssh-key-requirements) | — | Webhook patterns (3, 4) and `sync.strategy: poll`, with an SSH repository URL |
| `BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS` | Addresses or CIDR ranges that may send webhook deliveries, separated by commas. Replaces `sync.webhook.allowed_ips`. With `sync.strategy: webhook`, BlogFlow does not start if the variable is set but lists no address. If the variable is not set and BlogFlow finds no list in `site.yaml` either, it accepts correctly signed deliveries from every address; [some deployments](#server-timeout-rules) do not read `site.yaml` | — | Webhook patterns (3, 4) |
| `BLOGFLOW_SERVER_PORT` | HTTP listen port | `8080` | All patterns |
| `BLOGFLOW_SERVER_OPS_PORT` | Separate port for `/metrics` and health checks. See [Metrics exposure rules](#metrics-exposure-rules) | *(not set)* | All patterns |
| `BLOGFLOW_SERVER_OPS_HOST` | IP address that the ops port listens on. Needs an ops port. See [Metrics exposure rules](#metrics-exposure-rules) | *(every interface)* | All patterns |
| `BLOGFLOW_SERVER_METRICS_PUBLIC` | Serve `/metrics` on the main port, to everyone who can reach the site | `false` | All patterns |
| `BLOGFLOW_SERVER_TLS_TERMINATED` | Enable the HSTS header and `upgrade-insecure-requests` (an `https://` `site.base_url` also turns on the second) | `false` | Production patterns |
| `BLOGFLOW_SERVER_HSTS_MAX_AGE` | HSTS max-age in seconds. To turn HSTS off, see below the table | `63072000` | Production patterns |
| `BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY` | Which pages can load the files under `/static/`: `same-origin`, `same-site` or `cross-origin`. See [Using your files on another site](theme-development.md#using-your-files-on-another-site) | `same-origin` | All patterns |
| `BLOGFLOW_SERVER_CSP_IMG_SRC` | Hosts that images may come from. See [Content-Security-Policy rules](#content-security-policy-rules) | `'self',https:,data:` | All patterns |
| `BLOGFLOW_SERVER_CSP_FONT_SRC` | Hosts that fonts may come from. See [Content-Security-Policy rules](#content-security-policy-rules) | `'self',https:` | All patterns |
| `BLOGFLOW_SERVER_CSP_STYLE_SRC` | Hosts that stylesheets may come from, and hashes of inline `<style>` blocks. See [Content-Security-Policy rules](#content-security-policy-rules) | `'self'` | All patterns |
| `BLOGFLOW_SERVER_READ_TIMEOUT` | HTTP read timeout (Go duration, at least 1s) | `5s` | All patterns |
| `BLOGFLOW_SERVER_WRITE_TIMEOUT` | HTTP write timeout (Go duration, at least 1s) | `10s` | All patterns |
| `BLOGFLOW_SERVER_IDLE_TIMEOUT` | HTTP idle timeout (Go duration, at least 1s) | `120s` | All patterns |
| `BLOGFLOW_SITE_BASE_URL` | Canonical site URL. For `deploy/azure`, see [Public Address of the Site](../deploy/azure/SETUP.md#11-public-address-of-the-site) | `http://localhost:8080` | All patterns |
| `BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT` | Per-IP webhook budgets per minute (rejected and verified, counted separately) | `10` | Webhook patterns (3, 4) |
| `BLOGFLOW_FEED_TYPE` | Feed format: `atom` or `rss` | `atom` | All patterns |
| `OTEL_TRACES_EXPORTER` | Enable OTel tracing (set to `otlp`) | *(disabled)* | All patterns |
| `OTEL_METRICS_EXPORTER` | Enable OTel metrics bridge (set to `otlp`) | *(disabled)* | All patterns |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTLP collector/backend URL | — | All patterns |
| `OTEL_SERVICE_NAME` | Service name in traces/metrics | `blogflow` | All patterns |

**Turning HSTS off.** `server.tls_terminated: false` stops BlogFlow from sending
`Strict-Transport-Security`, but a browser that has received it keeps using only HTTPS for
your host and its subdomains until the `max-age` has passed, by default two years. To make
browsers forget it, keep HTTPS working, keep `server.tls_terminated: true`, set
`server.hsts_max_age: 0` and restart BlogFlow. Each browser forgets it only on its next
visit over HTTPS, and one that does not come back keeps the rule until its `max-age` has
passed. `BLOGFLOW_SERVER_TLS_TERMINATED` and `BLOGFLOW_SERVER_HSTS_MAX_AGE` override
`site.yaml`: if one of them is set, give it the value named here.

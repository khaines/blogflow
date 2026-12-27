# Container Security Guide

> BlogFlow container hardening: distroless base, rootless execution, read-only
> filesystem, minimal capabilities, supply-chain integrity.

## Table of Contents

- [Base Image](#base-image)
- [Rootless Execution](#rootless-execution)
- [Read-Only Root Filesystem](#read-only-root-filesystem)
- [Volume Strategy](#volume-strategy)
- [Dropped Capabilities](#dropped-capabilities)
- [Image Pinning](#image-pinning)
- [Supply Chain Security](#supply-chain-security)
- [Kubernetes SecurityContext](#kubernetes-securitycontext)
- [Network Policy](#network-policy)
- [Secret Management](#secret-management)
- [Complete Kubernetes Deployment Spec](#complete-kubernetes-deployment-spec)
- [Docker Run with Security Flags](#docker-run-with-security-flags)

---

## Base Image

BlogFlow uses **`gcr.io/distroless/static-debian12:nonroot`** as its runtime
base. Distroless images contain only the application binary and its runtime
dependencies — nothing else.

What is **not** present in the image:

| Absent component | Security benefit |
|---|---|
| Shell (`sh`, `bash`) | No interactive shell access if the container is compromised |
| Package manager (`apt`, `apk`) | Attacker cannot install tools post-exploitation |
| OS utilities (`curl`, `wget`, `nc`) | No network recon or data exfiltration tooling |
| Temp file creators (`mktemp`) | Reduces writable-surface available to exploits |
| Compilers / interpreters | No on-host code compilation or scripting |

The final image is a statically-linked Go binary (`CGO_ENABLED=0`) on a
minimal scratch-like base, typically under **25 MB** total.

```dockerfile
# Runtime stage — distroless, rootless, no shell
# gcr.io/distroless/static-debian12:nonroot
FROM gcr.io/distroless/static-debian12@sha256:<digest> AS runtime
COPY --from=build /app /app
USER nonroot:nonroot
ENTRYPOINT ["/app"]
```

The [`Dockerfile`](../../Dockerfile) pins this image and the Go build image by digest. Look there for
the current digests.

### Why distroless over scratch?

`scratch` contains literally nothing — no CA certificates, no timezone data, no
`/etc/passwd`. Distroless provides these essentials while still eliminating
shells, package managers, and utilities. The `static` variant is purpose-built
for statically-linked Go binaries.

---

## Rootless Execution

The container runs as **UID 65532** (`nonroot`), never as root.

```dockerfile
USER nonroot:nonroot
```

This is enforced at three levels:

1. **Dockerfile**: `USER nonroot:nonroot` sets the default runtime user.
2. **Kubernetes SecurityContext**: `runAsUser: 65532` and `runAsNonRoot: true`
   prevent the kubelet from starting the container if it would run as root.
3. **Base image**: The `nonroot` tag of distroless bakes UID 65532 into the
   image metadata itself.

Even if an attacker escapes the application process, they land as an
unprivileged user with no ability to escalate (see [Dropped
Capabilities](#dropped-capabilities)).

---

## Read-Only Root Filesystem

Kubernetes can mount the container's root filesystem as read-only, preventing
any writes to the image layers at runtime.

```yaml
securityContext:
  readOnlyRootFilesystem: true
```

### What this blocks

- Writing to `/usr`, `/bin`, `/etc`, or any path inside the image
- Creating new files in the container's overlay filesystem
- Dropping malicious binaries onto disk post-exploitation

### What this requires

All writable paths must be explicitly mounted as volumes. BlogFlow needs only a
small set of writable directories (see [Volume Strategy](#volume-strategy)).

---

## Volume Strategy

With `readOnlyRootFilesystem: true`, every writable path must be an explicit
mount. BlogFlow uses the following volume layout:

| Mount path | Type | Purpose | Contents |
|---|---|---|---|
| `/data/content` | PersistentVolume or hostPath | Blog content | Markdown files, static assets |
| `/data/theme` | PersistentVolume or hostPath | Theme override | Custom templates, CSS, JS overriding embedded defaults |
| `/data/config` | ConfigMap or PersistentVolume | Runtime config | `site.yaml` and environment-specific overrides |
| `/tmp` | `emptyDir` (tmpfs) | Temp files | Go's `os.TempDir()`; backed by RAM, never hits disk |

### Volume configuration in Kubernetes

```yaml
volumes:
  - name: content
    persistentVolumeClaim:
      claimName: blogflow-content
  - name: theme
    persistentVolumeClaim:
      claimName: blogflow-theme
  - name: config
    configMap:
      name: blogflow-config
  - name: tmp
    emptyDir:
      medium: Memory
      sizeLimit: 64Mi
```

```yaml
volumeMounts:
  - name: content
    mountPath: /data/content
    readOnly: true
  - name: theme
    mountPath: /data/theme
    readOnly: true
  - name: config
    mountPath: /data/config
    readOnly: true
  - name: tmp
    mountPath: /tmp
```

**Key points:**

- `/data/content`, `/data/theme` and `/data/config` are mounted read-only. BlogFlow writes to
  `/data/content` only if you give it a repository to fetch, with `sync.repo`,
  `BLOGFLOW_SYNC_REPO` or `--content-repo`. Only then remove `readOnly` from the content mount.
- `/tmp` uses `emptyDir` with `medium: Memory` to back it with tmpfs (RAM),
  ensuring temp files never touch persistent storage.

---

## Dropped Capabilities

BlogFlow drops **all** Linux capabilities and disables privilege escalation:

```yaml
securityContext:
  capabilities:
    drop:
      - ALL
  allowPrivilegeEscalation: false
```

### What this means

- The process cannot bind to privileged ports (< 1024). BlogFlow listens on
  **port 8080**.
- No `CAP_NET_RAW` — cannot craft raw packets or perform ARP spoofing.
- No `CAP_SYS_ADMIN` — cannot mount filesystems, load kernel modules, or use
  many syscalls.
- No `CAP_DAC_OVERRIDE` — cannot bypass file permission checks.
- `allowPrivilegeEscalation: false` sets `no_new_privs` on the process,
  blocking privilege gains via setuid/setgid binaries. It does **not** prevent
  kernel exploits — keep nodes patched and use seccomp/AppArmor for kernel-level
  defense. (There are no setuid binaries in distroless anyway, but
  defense-in-depth matters.)

No capabilities are added back. BlogFlow's Go binary requires zero Linux
capabilities to serve HTTP on an unprivileged port.

---

## Image Pinning

### Development and CI

Use semver tags for readability in non-production contexts:

```
ghcr.io/your-org/blogflow:1.2.3
```

### Production

**Always pin by SHA256 digest.** Tags are mutable — a compromised registry or
CI pipeline could replace a tagged image with a malicious one. Digests are
content-addressed and immutable.

```
ghcr.io/your-org/blogflow@sha256:abc123def456...
```

### How to obtain the digest

The summary of a green Publish or Release run shows the digest next to each tag that it set. You can also
ask the registry:

```bash
# Docker: use the first "Digest:" line. The entries under "Manifests:" are for one platform each.
docker buildx imagetools inspect ghcr.io/khaines/blogflow:<version>

# crane: prints only the digest
crane digest ghcr.io/khaines/blogflow:<version>
```

Store the digest in your Kubernetes manifests, Helm values, or GitOps
repository. Update it only through your CI/CD pipeline after a successful build
and scan.

---

## Supply Chain Security

### Trivy scanning in CI

Publish (every merge to `main`) and Release (every `v*` tag) run the same three jobs, which are in
[`_image-publish.yml`](../../.github/workflows/_image-publish.yml):

1. **Build** one image for `linux/amd64` and `linux/arm64`, and push it without a tag.
2. **Scan** the image of each platform with Trivy, by its own digest.
3. **Set the tags** on the image index, which joins both platforms, and check where each tag points.

A `v*` tag on a commit that does not have this file runs the older workflow of that commit.

These rules hold:

- No tag is set or moved before the images of both platforms have passed the scan.
- A run sets all its tags on the one index that it built and whose platforms it scanned.
- Only the build job and the tag job can write packages. The scan job cannot.
- After a Publish run, Deploy starts only if the whole run succeeded.

So each tag that these jobs set is on an index whose platforms had all passed the scan. Vulnerabilities
that become known later are not covered. Tags from before these jobs existed were set without waiting
for the scan: the version tags up to 0.5.0, older `:sha-` tags, and `:latest` until the next release
that is not a prerelease.

- **What blocks:** a `CRITICAL` or `HIGH` vulnerability that has a fix, and a secret of that severity.
  The repository owner can accept a vulnerability for at most 90 days in `.trivyignore.yaml`. See
  [When the Image Scan Stops a Run](../../CONTRIBUTING.md#when-the-image-scan-stops-a-run).
- **Security tab:** Publish and Release report the findings of every severity there, for each platform,
  including those without a fix and those that were accepted. A failed report does not stop the run.
- **After a red scan:** the image stays in the registry without a tag, and anyone who knows its digest
  can pull it. Use digests from green runs only.
- **Pull requests:** CI applies the same rules for what blocks to the `linux/amd64` image that it builds,
  and pushes nothing. It also builds the `linux/arm64` image to check its binary, but does not scan it:
  `linux/arm64` is first scanned in Publish, before any tag is set.

### Provenance, signatures and SBOM

Images from Publish and Release carry a provenance attestation for each platform. It records how the
image was built, for example the base images and the build arguments:

```bash
docker buildx imagetools inspect --format '{{json .Provenance}}' ghcr.io/khaines/blogflow:<version>
```

The provenance is not signed, so it does not prove who built the image. BlogFlow publishes no signature
and no SBOM. Whether and how it will is not decided yet
([#444](https://github.com/khaines/blogflow/issues/444)). You can create an SBOM yourself:

```bash
# Generate SBOM with Trivy
trivy image --format cyclonedx --output sbom.json ghcr.io/your-org/blogflow:1.2.3

# Or with syft
syft ghcr.io/your-org/blogflow:1.2.3 -o cyclonedx-json > sbom.json
```

Each command describes one platform. Add `--platform linux/arm64` to choose it.

### Additional recommendations

- **Pin CI action versions** by SHA digest (e.g.,
  `actions/checkout@<sha>`) to prevent supply-chain attacks via
  compromised action tags.
- **Enable Dependabot** for Go module and GitHub Actions version updates.
- **Sign images** that you build yourself, and verify the signatures before deployment.

---

## Kubernetes SecurityContext

The full `securityContext` applied to BlogFlow containers:

```yaml
# Pod-level security context
securityContext:
  runAsUser: 65532
  runAsGroup: 65532
  fsGroup: 65532
  runAsNonRoot: true
  seccompProfile:
    type: RuntimeDefault

# Container-level security context
securityContext:
  readOnlyRootFilesystem: true
  allowPrivilegeEscalation: false
  capabilities:
    drop:
      - ALL
```

### Field-by-field breakdown

| Field | Value | Purpose |
|---|---|---|
| `runAsUser` | `65532` | Forces UID 65532 (nonroot) regardless of image metadata |
| `runAsGroup` | `65532` | Forces GID 65532 for all processes |
| `fsGroup` | `65532` | Ensures volume files are accessible to the nonroot group |
| `runAsNonRoot` | `true` | Kubelet rejects the pod if the resolved UID is 0 |
| `seccompProfile.type` | `RuntimeDefault` | Applies the container runtime's default seccomp profile, blocking dangerous syscalls |
| `readOnlyRootFilesystem` | `true` | Prevents writes to the image's filesystem layers |
| `allowPrivilegeEscalation` | `false` | Blocks setuid/setgid and ptrace-based escalation |
| `capabilities.drop` | `ALL` | Removes every Linux capability from the process |

---

## Network Policy

Restrict BlogFlow's network exposure to the minimum required with the policy below.

The policy covers only pods in its own namespace that have the label
`app.kubernetes.io/name: blogflow`. The Helm chart (unless you set `nameOverride`), the
`examples/k8s` manifests and the Deployment below set it. Earlier versions of this page
selected `app: blogflow`, which the chart and the examples never set, so the policy did
nothing there.

Before you apply it:

1. Run `kubectl get pods -n <namespace> -l app.kubernetes.io/name=blogflow`. It must list
   your BlogFlow pods. If they have only `app: blogflow`, add the new label to the pod
   template first. Otherwise this policy stops protecting them. Adding the label restarts
   BlogFlow. If it runs v0.5.0 or older, first read "Upgrading from v0.5.0 or older" in
   [Metrics exposure rules](../deployment-guide.md#metrics-exposure-rules), which says
   what to check and save before a restart.
2. Add an egress rule for every other connection you use. The policy blocks everything it
   does not list, including git over SSH (TCP 22) and an OpenTelemetry collector outside
   the pod (TCP 4317 or 4318).
3. Check that your network plugin enforces NetworkPolicy. If it does not, the policy has no
   effect.

After you apply it, check that the pods stay ready and that content still syncs. Kubernetes
probes come from the node. Most network plugins always allow them. If yours does not, also
allow the node addresses on the probe port.

The policy also covers the pod that `helm test` starts, and blocks its connection to
BlogFlow. Run `helm test` before you apply the policy. If it fails afterwards, that does
not mean that BlogFlow is unhealthy.

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: blogflow-netpol
  namespace: blogflow
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: blogflow
  policyTypes:
    - Ingress
    - Egress

  ingress:
    # The site. Only the ingress controller may reach it.
    - ports:
        - protocol: TCP
          port: 8080
      from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: ingress-nginx
          podSelector:
            matchLabels:
              app.kubernetes.io/name: ingress-nginx

    # Metrics scraping. Leave this rule out if you have no ops port. The ops
    # port has no authentication: admit only your scraper. Change the port
    # and both labels to match your setup.
    - ports:
        - protocol: TCP
          port: 9090
      from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring
          podSelector:
            matchLabels:
              app.kubernetes.io/name: prometheus

  egress:
    # DNS resolution
    - ports:
        - protocol: UDP
          port: 53
        - protocol: TCP
          port: 53
      to:
        - namespaceSelector: {}
          podSelector:
            matchLabels:
              k8s-app: kube-dns

    # HTTPS to any external endpoint (L4 only — consider Cilium/Calico FQDN policy for production)
    - ports:
        - protocol: TCP
          port: 443
```

### Policy breakdown

| Direction | What | Why |
|---|---|---|
| Ingress TCP 8080 | HTTP from ingress controller only | BlogFlow serves the site on 8080, the main port |
| Ingress TCP 9090 | Metrics from the scraper only | Needed only with an ops port, which has no authentication |
| Egress UDP/TCP 53 | DNS to kube-dns | Required for any outbound name resolution |
| Egress TCP 443 | HTTPS to git remotes | Needed only if the pod fetches content from git over HTTPS: with git-sync, or because you gave BlogFlow a repository, for example with `sync.repo`. Otherwise remove this rule, unless something else in the pod needs HTTPS |

All other traffic — inbound and outbound — is **denied by default** when both
`Ingress` and `Egress` are listed in `policyTypes`.

---

## Secret Management

### Principles

1. **Never store secrets in config files, images, or git repositories.**
2. **Never bake secrets into the container image at build time.**
3. **Use environment variables or Kubernetes Secrets at runtime.**

### Kubernetes Secrets

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: blogflow-secrets
  namespace: blogflow
type: Opaque
data:
  BLOGFLOW_WEBHOOK_SECRET: <base64-encoded-value>
  BLOGFLOW_GIT_TOKEN: <base64-encoded-value>
```

> ⚠️ **Kubernetes Secrets are base64-encoded, not encrypted.** Anyone with
> `get`/`list` access to Secrets in the namespace can decode them trivially.
> Enable [etcd encryption at rest](https://kubernetes.io/docs/tasks/administer-cluster/encrypt-data/)
> to protect Secret data on disk, and consider an external secrets manager
> (Vault, AWS Secrets Manager, etc.) for stronger guarantees.

Mount as environment variables in the pod spec:

```yaml
envFrom:
  - secretRef:
      name: blogflow-secrets
```

Or mount individual keys:

```yaml
env:
  - name: BLOGFLOW_WEBHOOK_SECRET
    valueFrom:
      secretKeyRef:
        name: blogflow-secrets
        key: BLOGFLOW_WEBHOOK_SECRET
```

**The webhook secret can stay out of the environment.** Point
`BLOGFLOW_WEBHOOK_SECRET_FILE` at the mounted file instead, with
`defaultMode: 0400` and `fsGroup` set to BlogFlow's group, because the image runs
as user 65532. The key is then not in `/proc/<pid>/environ`
([Webhook secret](../deployment-guide.md#webhook-secret)).

### Recommendations

- **Rotate secrets regularly** and redeploy pods to pick up new values.
- **Use an external secrets operator** (e.g., External Secrets Operator, Sealed
  Secrets, or Vault Agent) to sync secrets from a vault into Kubernetes.
- **Limit RBAC**: Only the BlogFlow service account should have `get` access to
  its secrets.
- **Audit access**: Enable Kubernetes audit logging for Secret read events.

---

## Complete Kubernetes Deployment Spec

A production-ready Deployment spec incorporating every security control
documented above.

This Deployment serves the files that are already on the `blogflow-content` volume, with your
posts in `posts/`. User 65532 must be able to read them. The pod becomes ready even without
posts, so check the line `content scanned` in its log: `posts=0` means that BlogFlow found
none. This Deployment does not fetch a Git repository. To fetch one, start from
[Pattern 2](../deployment-guide.md#pattern-2-kubernetes--git-sync-sidecar), where git-sync
fetches it, or from
[Pattern 3](../deployment-guide.md#pattern-3-kubernetes--webhook--go-git-pull), where
BlogFlow pulls it after a push and needs a writable content volume. Keep the other security
settings of this page in both. In Pattern 2, pin the git-sync image by digest too, and set
resource limits for its containers.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: blogflow
  namespace: blogflow
  labels:
    app: blogflow
spec:
  replicas: 1
  selector:
    matchLabels:
      app: blogflow
  template:
    metadata:
      labels:
        app: blogflow
        app.kubernetes.io/name: blogflow
    spec:
      automountServiceAccountToken: false

      securityContext:
        runAsUser: 65532
        runAsGroup: 65532
        fsGroup: 65532
        runAsNonRoot: true
        seccompProfile:
          type: RuntimeDefault

      containers:
        - name: blogflow
          image: ghcr.io/your-org/blogflow@sha256:abc123def456...
          args: ["--content=/data/content", "--theme=/data/theme", "--config=/data/config"]
          ports:
            - containerPort: 8080
              protocol: TCP

          securityContext:
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities:
              drop:
                - ALL

          env:
            # 90 % of the memory limit: see ../deployment-guide.md#memory-limit
            - name: GOMEMLIMIT
              value: "460MiB"

          resources:
            requests:
              cpu: 50m
              memory: 64Mi
            limits:
              cpu: 200m
              memory: 512Mi

          # 4 minutes to start: see ../deployment-guide.md#kubernetes--single-replica
          startupProbe:
            httpGet:
              path: /healthz
              port: 8080
            failureThreshold: 120
            periodSeconds: 2

          livenessProbe:
            httpGet:
              path: /healthz
              port: 8080
            initialDelaySeconds: 5
            periodSeconds: 10

          readinessProbe:
            httpGet:
              path: /readyz
              port: 8080
            initialDelaySeconds: 3
            periodSeconds: 5

          volumeMounts:
            - name: content
              mountPath: /data/content
              readOnly: true
            - name: theme
              mountPath: /data/theme
              readOnly: true
            - name: config
              mountPath: /data/config
              readOnly: true
            - name: tmp
              mountPath: /tmp

      volumes:
        - name: content
          persistentVolumeClaim:
            claimName: blogflow-content
        - name: theme
          persistentVolumeClaim:
            claimName: blogflow-theme
        - name: config
          configMap:
            name: blogflow-config
        - name: tmp
          emptyDir:
            medium: Memory
            sizeLimit: 64Mi
```

> ⚠️ **Do not use `hostPath` volumes in production.** `hostPath` mounts bypass
> Pod Security Standards (Restricted) and expose the host filesystem to the
> container. Use `PersistentVolumeClaim` (as shown above) or CSI-backed volumes
> instead. `hostPath` is acceptable only in single-node development clusters.

### Notable settings

- **`automountServiceAccountToken: false`**: BlogFlow does not call the
  Kubernetes API, so the service account token is not mounted. This removes a
  credential from the container's filesystem.
- **Deployment with `replicas: 1`**: Unlike a bare Pod, a Deployment ensures the
  pod is rescheduled if it is evicted or the node fails.
- **Resource limits**: Prevents runaway resource consumption. Adjust based on
  your traffic profile.
- **Health probes**: Kubernetes restarts the pod if it becomes unhealthy;
  traffic is only routed to ready pods.
- **No secrets**: BlogFlow needs no secret here, so the pod gets none. If BlogFlow pulls
  from git itself, add only the keys that it needs (see [Secret Management](#secret-management)).

---

## Docker Run with Security Flags

For local development or non-Kubernetes deployments, apply equivalent security
controls via `docker run`:

```bash
docker run \
  --name blogflow \
  --user 65532:65532 \
  --read-only \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  --tmpfs /tmp:rw,noexec,nosuid,size=64m \
  -v ./content:/data/content:ro \
  -v ./theme:/data/theme:ro \
  -v ./config:/data/config:ro \
  -p 8080:8080 \
  ghcr.io/your-org/blogflow@sha256:abc123def456... \
  --content /data/content --theme /data/theme --config /data/config
```

Your posts are in `./content/posts`, your theme in `./theme`, and `site.yaml` in `./config`.
User 65532 must be able to read them. Leave out the `-v` line and the flag of a directory that
you do not have. Then check the line `content scanned` in the log: `posts=0` means that
BlogFlow found no posts.

### Flag breakdown

| Flag | Purpose |
|---|---|
| `--user 65532:65532` | Run as nonroot UID/GID |
| `--read-only` | Mount container root filesystem as read-only |
| `--cap-drop ALL` | Drop all Linux capabilities |
| `--security-opt no-new-privileges:true` | Prevent privilege escalation via setuid/setgid |
| `--tmpfs /tmp:rw,noexec,nosuid,size=64m` | RAM-backed /tmp, no executable or setuid files, 64 MB limit |
| `-v ...:ro` | Content, theme and config are read-only |
| `--content`, `--theme`, `--config` | Tell BlogFlow to read the mounted directories. Without them it serves only its built-in pages |
| `ghcr.io/...@sha256:...` | Pin image by digest, not tag |

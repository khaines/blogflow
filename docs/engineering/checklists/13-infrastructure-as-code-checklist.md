# 13 — Infrastructure as Code Checklist

> **Priority**: Standard
> **Applies to**: `**/*.tf`, `**/*.tfvars`, `**/pulumi/**`, `deploy/azure/**` (Bicep),
> `deploy/helm/**`, and any declarative deployment change.
> **Grounded in**: `deploy/azure/modules/*.bicep`, `deploy/azure/parameters/`,
> `deploy/helm/blogflow/{Chart.yaml,values.yaml,templates/}`, `.github/workflows/ci.yml`

## Current IaC surfaces

BlogFlow has **no Terraform or Pulumi** today. Declarative infrastructure is:

| Surface | Path | Validated by |
|---|---|---|
| Helm chart | `deploy/helm/blogflow/` | `helm lint`, `helm template` render in CI |
| Azure Container Apps (Bicep) | `deploy/azure/modules/*.bicep`, `parameters/` | Rendered manifests are linted via `kubeconform` where they are Kubernetes resources; Bicep changes are reviewed by hand |
| Local stacks | `docker-compose.yml`, `docker-compose.dev.yml` | `make e2e` / smoke test |

Apply the provider-specific subset of the items below to the surface being changed.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| IAC-01 | Declarative, no click-ops | Configuration lives in the repo; environment-specifics come from parameters/values, not committed literals | `deploy/**` |
| IAC-02 | No hard-coded secrets | Secrets are `Secret`/Key Vault/parameters referenced by name; no plaintext password, token or key in any manifest or values file | `deploy/helm/blogflow/templates/secret.yaml`, `deploy/azure/parameters/` |
| IAC-03 | Image references are immutable | Digest-pinned or tag-pinned at deploy time by CI; no `:latest` | `deploy/helm/blogflow/values.yaml`, Bicep params |
| IAC-04 | Resource limits set | CPU/memory requests and limits present for every container | Helm `values.yaml`, Bicep `container-app.bicep` |
| IAC-05 | Security context enforced | `runAsNonRoot`, `readOnlyRootFilesystem`, `allowPrivilegeEscalation: false`, `drop: [ALL]`, seccomp default | Helm `deployment.yaml`, Bicep |
| IAC-06 | Probes wired to real endpoints | Startup/liveness/readiness paths match the app (including `private_health` on the ops port) | Helm `deployment.yaml`, `healthcheck.go` |
| IAC-07 | Availability posture declared | Replica count, PodDisruptionBudget, rolling-update strategy, and (where relevant) anti-affinity are set | `deploy/helm/blogflow/templates/pdb.yaml` |
| IAC-08 | Volumes are explicit and least-privilege | Each mount is writable only if the app needs it; `emptyDir` for scratch; persistent volume only for content if required | Helm volumes |
| IAC-09 | Resource names and labels are templated | `_helpers.tpl` (or Bicep variables) provide names, labels and selectors; no duplicated string literals | Helm templates |
| IAC-10 | Changes are validated in CI | `helm lint`, `helm template` and `kubeconform` pass; a new manifest path is added to the validation step | `ci.yml` `helm-lint`, `k8s-lint` |
| IAC-11 | Parameters have documented defaults | Every new value/parameter has a default and a one-line comment explaining when to change it | `values.yaml`, `parameters/` |
| IAC-12 | Rollout and rollback are possible | The change can be reverted by redeploying the previous chart/parameters; no destructive, irreversible migration in one step | Diff |
| IAC-13 | Provider credentials are federated or scoped | CI deploy uses OIDC federation or a scoped service principal; no long-lived cloud key | `.github/workflows/deploy.yml` |
| IAC-14 | Drift and idempotency considered | Re-applying the template is a no-op when nothing changed (no random suffixes, no timestamped names) | Diff |

## Severity guidance

| Situation | Severity |
|---|---|
| Plaintext secret in a manifest, values file or parameter file | Critical |
| Container runs as root or with write access to `/` | High |
| Probe pointed at a disabled endpoint (deploy crash-loop) | High |
| `:latest` image reference | High |
| Missing PDB/limits in a production-facing change | Medium |
| Undocumented new parameter | Low |

## Related

- [10-runtime-environment-checklist.md](./10-runtime-environment-checklist.md)
- [05-security-checklist.md](./05-security-checklist.md)
- [`docs/engineering/container-security.md`](../container-security.md)

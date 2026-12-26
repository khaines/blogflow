# Checklist Map — PR Review Skill

The first table maps changed files to review **topics**. The second names a home for each
topic. Where another skill file says "checklist", it means the rules in the topic's home.

## Primary Mapping

| Changed file pattern | Topics |
|---|---|
| `*.go` | 03 |
| `cmd/blogflow/**` | 02, 03, 04, 05 |
| `internal/content/**` | 02, 03, 04, 05 |
| `internal/overlayfs/**` | 02, 03, 04, 05 |
| `internal/config/**`, `internal/envfile/**`, `internal/csp/**`, `internal/urlpath/**` | 02, 03, 04, 05, 07 |
| `internal/gitops/**` | 02, 03, 04, 05, 07 |
| `internal/server/**` | 02, 03, 04, 05, 07, 09 |
| `internal/search/**` | 02, 03, 04, 07, 08 |
| `internal/otel/**` | 02, 03, 04, 05, 07, 09 |
| `internal/theme/**` | 02, 03, 04, 05, 11 |
| `*_test.go` | 03, 04 |
| Hot-path or algorithmic Go code | 08 |
| Go code that adds, changes or removes a log line, a metric or a span | 09 |
| `defaults/templates/**`, `defaults/static/**`, `*.html`, `*.css` | 03, 05, 07 |
| `Dockerfile*`, `docker-compose*.yml` | 05, 10 |
| `deploy/**` | 05, 10, 13 |
| `examples/**` | 05, 10, 11 |
| `scripts/**` | 02, 04, 05 |
| `.github/workflows/**` | 05, 10 |
| `go.mod`, `go.sum`, `upstream/**`, `.github/dependabot.yml`, `.trivyignore.yaml` | 05 |
| `.github/skills/**`, `.github/agents/**`, `.claude/**`, `CLAUDE.md` | 05, 11 |
| `docs/**`, `*.md` | 11 |
| `docs/engineering/design/**` | 01, 11 |
| `docs/deployment-guide.md`, `docs/engineering/container-security.md` | 05, 10, 11 |
| `CHANGELOG.md` | 11 |
| Any file that adds or changes a log field, a span attribute, a metric label, a cookie, a request from the visitor's browser to another host, or how long logs are kept | 07, 09 |
| A new top-level component directory | 01, 02 |

## Where Each Topic's Rules Live

| Topic | Home |
|---|---|
| 01 Architecture | [`docs/engineering/design/README.md`](../../../docs/engineering/design/README.md) and the design documents beside it; `CONTRIBUTING.md` [Architecture](../../../CONTRIBUTING.md#architecture); [`cloud-native-distributed-systems-architect-agent.md`](../../../docs/persona/agents/cloud-native-distributed-systems-architect-agent.md) |
| 02 Component design | `CLAUDE.md` [Key Architecture Patterns](../../../CLAUDE.md#key-architecture-patterns); [`cloud-native-systems-engineer-agent.md`](../../../docs/persona/agents/cloud-native-systems-engineer-agent.md) |
| 03 Code standards | `CONTRIBUTING.md` [Code Standards](../../../CONTRIBUTING.md#code-standards); [`.golangci.yml`](../../../.golangci.yml) |
| 04 Testing | `CONTRIBUTING.md` [Testing](../../../CONTRIBUTING.md#testing); `Makefile` targets; [`scripts/e2e-test.sh`](../../../scripts/e2e-test.sh) |
| 05 Security | `CLAUDE.md` [Security Principles](../../../CLAUDE.md#security-principles); [`container-security.md`](../../../docs/engineering/container-security.md); the deployment guide's [Webhook secret](../../../docs/deployment-guide.md#webhook-secret), [Client IP resolution](../../../docs/deployment-guide.md#client-ip-resolution), [Repository URL rules](../../../docs/deployment-guide.md#repository-url-rules), [Authentication Reference](../../../docs/deployment-guide.md#authentication-reference), [Content-Security-Policy rules](../../../docs/deployment-guide.md#content-security-policy-rules), [Static asset rules](../../../docs/deployment-guide.md#static-asset-rules), [Metrics exposure rules](../../../docs/deployment-guide.md#metrics-exposure-rules); [`webhook-handler.md`](../../../docs/engineering/design/webhook-handler.md) §2.1, §5 and §6; [`overlay-filesystem.md`](../../../docs/engineering/design/overlay-filesystem.md) §2.4 and §6.4; [`cloud-native-security-sme-agent.md`](../../../docs/persona/agents/cloud-native-security-sme-agent.md) |
| 07 Privacy | The deployment guide's [Visitor data in logs and traces](../../../docs/deployment-guide.md#visitor-data-in-logs-and-traces) (what is recorded, who keeps it, how to find and delete it), [Client IP resolution](../../../docs/deployment-guide.md#client-ip-resolution), [Removing a post](../../../docs/deployment-guide.md#removing-a-post) and [Content-Security-Policy rules](../../../docs/deployment-guide.md#content-security-policy-rules); [`001-full-text-search.md`](../../../docs/engineering/design/001-full-text-search.md) §5.3, §7.1 and §7.3 (search terms); [`privacy-compliance-grc-lead-agent.md`](../../../docs/persona/agents/privacy-compliance-grc-lead-agent.md) for judgement, not for facts: where it differs from the guide, the guide is right |
| 08 Performance | No written rules yet; judge from [`cloud-native-site-reliability-engineer-agent.md`](../../../docs/persona/agents/cloud-native-site-reliability-engineer-agent.md) |
| 09 Observability | The deployment guide's [Metrics exposure rules](../../../docs/deployment-guide.md#metrics-exposure-rules), [Sync pull health](../../../docs/deployment-guide.md#sync-pull-health) and [Sidecar reload health](../../../docs/deployment-guide.md#sidecar-reload-health); [`cloud-native-site-reliability-engineer-agent.md`](../../../docs/persona/agents/cloud-native-site-reliability-engineer-agent.md) |
| 10 Runtime environment | [`container-security.md`](../../../docs/engineering/container-security.md); the deployment guide's [Server timeout rules](../../../docs/deployment-guide.md#server-timeout-rules); [`deploy/helm/blogflow/values.yaml`](../../../deploy/helm/blogflow/values.yaml); [`cloud-native-site-reliability-engineer-agent.md`](../../../docs/persona/agents/cloud-native-site-reliability-engineer-agent.md) |
| 11 Documentation | `CONTRIBUTING.md` [Changelog](../../../CONTRIBUTING.md#changelog) and [Mermaid Diagram Standards](../../../CONTRIBUTING.md#mermaid-diagram-standards); `CLAUDE.md` [Document Format](../../../CLAUDE.md#document-format); [`000-template.md`](../../../docs/engineering/design/000-template.md); [`.github/skills/update-changelog/SKILL.md`](../update-changelog/SKILL.md) |
| 13 Infrastructure as Code | `deploy/**` and [`scripts/k8s-lint.sh`](../../../scripts/k8s-lint.sh); [`container-security.md`](../../../docs/engineering/container-security.md) [Image Pinning](../../../docs/engineering/container-security.md#image-pinning) |

## Universal Topics

- **03 Code standards** applies to every code change.
- **05 Security** gets a light scan on every change. Apply it in full when a row
  above names it, or when the change touches authentication, secrets, input
  handling, file paths, network access or dependencies.

## Topic Priority

| Priority | Topics | Rule |
|---|---|---|
| **CRITICAL** | 05, 07 | Never skipped when a file pattern matches. A blocking finding must be resolved before merge. |
| **HIGH** | 03, 04 | Findings are expected to be addressed. |
| **STANDARD** | 01, 02, 08, 09, 10, 13 | Findings are recommendations; author discretion on edge cases. |
| **SUPPLEMENTARY** | 11 | Non-blocking unless a document is factually wrong. |

## Loading Instructions

1. Match the changed files against the first table and collect the topics.
2. For each topic, open the home named in the second table and read the part that
   governs the change.
3. Quote the home and the heading if a written rule covers the finding. A defect or a
   vulnerability is a finding with its full severity even if no document has a rule
   for it. If a finding asks for a rule that no home has, say that it proposes a new
   rule.
4. A change that moves a rule must move the home in the same change: a rule that
   exists only in a review is not a rule.

The verdicts are [Phase 4.4 of the review skill](./SKILL.md#44-evaluate-changes-against-these-topics):
**Pass** (which includes "does not apply"), **Fail**, and **Indeterminate**.

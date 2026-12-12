# Engineering Checklists

Reviewer checklists for BlogFlow pull requests. They are the **source of truth** consumed by:

- `.github/skills/review-pr/` — Phase 4 loads checklists by ID from the PR's changed-file types.
- `.github/skills/design-doc/` — consults the same checklists while drafting a design document.

The mapping from file pattern → checklist ID lives in
[`.github/skills/review-pr/checklist-map.md`](../../../.github/skills/review-pr/checklist-map.md).
That map is authoritative; this directory only supplies the content.

## Index

| ID | File | Topic | Priority |
|----|------|-------|----------|
| 01 | [01-architecture-checklist.md](./01-architecture-checklist.md) | Architecture patterns | Standard |
| 02 | [02-microservice-implementation-checklist.md](./02-microservice-implementation-checklist.md) | Component/module design | Standard |
| 03 | [03-coding-conventions-checklist.md](./03-coding-conventions-checklist.md) | General coding conventions (universal) | Universal |
| 03a | [03a-go-coding-standards.md](./03a-go-coding-standards.md) | Go coding standards | High |
| 04 | [04-testing-checklist.md](./04-testing-checklist.md) | General testing | High |
| 04a | [04a-unit-testing-checklist.md](./04a-unit-testing-checklist.md) | Unit testing | High |
| 04b | [04b-integration-testing-checklist.md](./04b-integration-testing-checklist.md) | Integration testing | High |
| 05 | [05-security-checklist.md](./05-security-checklist.md) | Security | **Critical** |
| 07 | [07-privacy-checklist.md](./07-privacy-checklist.md) | Privacy / GDPR | Standard |
| 08 | [08-performance-checklist.md](./08-performance-checklist.md) | Performance | Standard |
| 09 | [09-telemetry-observability-checklist.md](./09-telemetry-observability-checklist.md) | Observability overview | Standard |
| 09a | [09a-logging-checklist.md](./09a-logging-checklist.md) | Structured logging | Standard |
| 09b | [09b-metrics-checklist.md](./09b-metrics-checklist.md) | Prometheus metrics | Standard |
| 09c | [09c-distributed-tracing-checklist.md](./09c-distributed-tracing-checklist.md) | OpenTelemetry tracing | Standard |
| 10 | [10-runtime-environment-checklist.md](./10-runtime-environment-checklist.md) | Runtime / containers / K8s | Standard |
| 11 | [11-documentation-support-checklist.md](./11-documentation-support-checklist.md) | Documentation | Supplementary |
| 13 | [13-infrastructure-as-code-checklist.md](./13-infrastructure-as-code-checklist.md) | Infrastructure as Code | Standard |
| — | [markdown-style-guide-checklist.md](./markdown-style-guide-checklist.md) | Markdown formatting | Supplementary |

IDs `06` and `12` are intentionally absent: no skill, map, or design document references
them. Do not invent content for an unreferenced ID — add it to the checklist map first.

## How to read a checklist

Every checklist uses the same shape so a reviewer can walk it mechanically:

```
## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| SEC-01 | Short imperative check | What "pass" means, concretely | File/API to inspect |
```

- **ID** — stable, greppable. Findings cite it (`SEC-01`), so a failing item can be
  discussed without re-describing it.
- **Item** — the reviewer's question, in one line. If it needs a paragraph to explain,
  it is two items.
- **Pass criteria** — what makes the item pass. “Looks fine” is not a criterion; a
  concrete artifact (a test name, a config key, a code path) is.
- **Evidence to look for** — where in this repository the reviewer should look. Most
  items cite real code paths so the check is anchored to behaviour that exists today,
  not to an aspiration.

Verdicts per item are **Pass**, **Fail**, or **N/A** (with a reason). Each **Fail**
becomes one finding in the review report, at the severity the checklist assigns.

## Status of items

Checklist items describe what BlogFlow does *today*. Where an item names a code path,
that path is the current implementation and the item is a regression guard: a PR that
removes the behaviour fails the item even if it is otherwise well written.

Some items are marked **[gap]** — they describe a property reviewers should require but
that no code currently enforces, or that is only partially enforced. A `[gap]` item is
still a reviewable finding; it is not a licence to block unrelated PRs. Design documents
in [`../design/`](../design/) track the authoritative behaviour, and this directory is
updated when that behaviour ships.

## Maintenance

- Change a checklist when the **behaviour** changes, in the same pull request.
- Never add a checklist ID without adding it to `checklist-map.md` (and vice versa).
- Items must stay reviewer-checkable from a diff plus the repository. If an item needs
  production access to evaluate, it belongs in a runbook, not here.

# 07 — Privacy / GDPR Checklist

> **Priority**: Standard (blocking where a change makes a data-protection claim untrue)
> **Applies to**: `**/user/**`, `**/profile/**`, `**/account/**`, anything that handles
> personal data, telemetry content, logs, or third-party requests.
> **Grounded in**: `internal/server/requestid.go`, `internal/server/handlers/content_metrics.go`,
> `internal/gitops/webhook.go`, `defaults/templates/`, `docs/deployment-guide.md`

## How to apply

BlogFlow is self-hosted software, not a data controller; the site operator is. The reviewer's
job is to keep the software **capable** of compliance: no unannounced collection, no personal
data in logs, no third-party requests the operator did not opt into, and documented knobs for
anything that does collect.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| PRV-01 | No new collection without a documented purpose | Any new stored or exported data point is named in the PR and in the operator docs with its purpose and retention | Diff, `docs/` |
| PRV-02 | Logs carry no personal data | No visitor IP, User-Agent, email, or full request path with query string in application logs; IPs appear only for security decisions and are the operator's own server logs | `gitops.webhook.go` log fields, `internal/server/` middleware |
| PRV-03 | Metrics are low-cardinality and non-identifying | Label values come from fixed sets (method, status, outcome); never an IP, URL, slug or user value | `internal/server/metrics.go`, `gitops.webhook_metrics.go`, `internal/search/metrics.go` |
| PRV-04 | Request IDs are random and not derived from personal data | UUID v4 from `crypto/rand`; no hashing of IP/UA into the id | `internal/server/requestid.go` |
| PRV-05 | Traces carry no personal data | Span attributes are repository URLs (sanitized), branch names, counts and booleans; no payload bodies, no credentials | `gitops.CloneOrPull` span attributes |
| PRV-06 | The default theme makes no third-party requests | No remote fonts, CDNs, analytics or embeds in `defaults/templates/` or `defaults/static/`; any such addition is opt-in and documented | `defaults/` |
| PRV-07 | Cookies and client storage are declared | Any cookie or `localStorage` use is strictly functional (no tracking), resolvable by the operator, and documented; no non-essential cookie without consent | `internal/server` middleware, `defaults/static/js/` |
| PRV-08 | Nothing is collected by default that requires consent | Analytics, search-query retention and comment features are off unless configured | `config.Default()`, `docs/config/` |
| PRV-09 | Content authoring data stays local | Author email in front matter/site config is not emitted in feeds, sitemap or HTML unless explicitly configured | `defaults/templates/`, `handlers.NewFeedHandler` |
| PRV-10 | Erasure is possible with documented steps | Deleting a post or the content repo removes it from the served site after a reload; no derived copy persists (cache flush covers rendered HTML) | `cmd/blogflow/reload.go` cache `InvalidateAll`, `internal/content/cache.go` |
| PRV-11 | Operator-facing privacy guidance stays accurate | Changes that alter what is collected update the relevant docs section in the same PR | `docs/` diff |
| PRV-12 | Personal data in error paths is redacted | Error messages and 5xx bodies never echo request bodies, tokens, or headers | `internal/server/` error paths |

## Severity guidance

| Situation | Severity |
|---|---|
| New default-on collection with no documentation or consent path | High |
| Personal data in logs, metrics labels or span attributes | High |
| Third-party request added to the default theme | Medium |
| Stale privacy/retention statement in docs | Medium |
| Undocumented but harmless operational log field | Low |

## Related

- [05-security-checklist.md](./05-security-checklist.md)
- [09a-logging-checklist.md](./09a-logging-checklist.md)
- [09b-metrics-checklist.md](./09b-metrics-checklist.md)
- Persona spec: [`../../persona/agents/privacy-compliance-grc-lead-agent.md`](../../persona/agents/privacy-compliance-grc-lead-agent.md)

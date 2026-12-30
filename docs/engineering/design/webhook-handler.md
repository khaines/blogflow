# Webhook Handler & GitOps Puller — Design Document

> **Status**: In Review
> **Issue**: [#330](https://github.com/khaines/blogflow/issues/330)
> **Author**: Cloud-Native Systems Engineer
> **Reviewers**: Cloud-Native Security SME, Cloud-Native Site Reliability Engineer, Cloud-Native Distributed Systems Architect
> **Last Updated**: 2026-12-26

## 1 · Overview

The webhook strategy (`internal/gitops/webhook.go`) admits deliveries and decides whether they
cause work; the puller (`internal/gitops/pull.go`) updates the content checkout. With a puller
wired the handler answers and one worker pulls and rescans; without one it rescans on disk.
What the overlay serves from the checkout is [`overlay-filesystem.md`](./overlay-filesystem.md).

## 2 · Logical Architecture

```mermaid
graph LR
  GH["🐙 Git provider"]:::external
  GR["🗄️ Git remote"]:::external
  subgraph BF["⚙️ BlogFlow process"]
    H["📨 Handler"]:::primary
    W["🔁 Worker"]:::primary
    P["📥 Puller"]:::secondary
    R["🧩 Reloader"]:::secondary
  end
  V[("💾 Content volume")]:::storage
  GH -->|"POST + HMAC"| H
  H -->|"one trigger"| W
  W -->|"pull"| P
  P <-->|"HTTPS or SSH"| GR
  P --> V
  W --> R
  style BF fill:#eff6ff
  classDef primary fill:#2563eb,stroke:#1e40af,color:#fff
  classDef secondary fill:#7c3aed,stroke:#5b21b6,color:#fff
  classDef external fill:#059669,stroke:#047857,color:#fff
  classDef storage fill:#d97706,stroke:#b45309,color:#fff
```

| Component | Owns |
|---|---|
| handler (`webhook.go`) | admission, the answer, the trigger |
| worker (`sync_worker.go`) | one pull-and-rescan at a time, started by a delivery or by `sync.poll_interval`, its log line and metric |
| puller (`pull.go`) | the checkout: clone, fetch, reset, re-clone, credential handling |
| reloader (`cmd/blogflow/reload.go`) | config, theme, content and search republish, under one lock |
| server (`internal/server`) | the access-log line, client IP resolution |

### 2.1 The admission order

| Step | Check | Answer if it fails | Budget |
|---|---|---|---|
| 1 | Method is POST | 405 | — |
| 2 | Client address is in `allowed_ips`, when set | 403 | rejected |
| 3 | `X-Hub-Signature-256` is present and shaped `sha256=` + 64 hex digits | 401 | rejected |
| 4 | Body is at most `max_body_size` | 413; 400 if the body cannot be read | rejected |
| 5 | HMAC-SHA256 over the body matches | 401 | rejected |
| 6 | `X-GitHub-Event` is in `allowed_events` | 403 | one WARN per minute |
| 7 | Body `ref` equals `refs/heads/<branch_filter>` | 202; 400 if the body is not JSON | — for the 202 (a DEBUG line only); one WARN per minute for the 400 |
| 8 | Verified budget has room | 429 | verified; one WARN per minute |

**G1.** The handler checks a request in this order: method, client address,
signature header, body size, signature, event, branch, verified budget. The first
check that fails decides the answer.

**G2.** Without a valid signature, the answer does not depend on the event filter,
the branch filter or the verified budget, and the request starts no pull or rescan.

**G3.** The handler reads the body only if the signature header is well formed, and
refuses a body that is larger than `max_body_size`.

**G4.** The signature covers only the body and does not expire, so BlogFlow accepts
a captured delivery again. `X-GitHub-Event` and `X-GitHub-Delivery` are not signed:
neither the event filter nor a list of delivery IDs would stop a repeat.

**G5.** The branch filter compares the `ref` in the body with
`refs/heads/<branch_filter>`. An empty filter skips the check. When BlogFlow
pulls from git, a `branch_filter` that is set and differs from the branch it
pulls is reported as one WARN at startup; the check is not relaxed: when a
delivery reaches it, a push to a branch other than `branch_filter` still gets
`202`, and that delivery starts no pull. The guide's
[Set `sync.branch` and `sync.webhook.branch_filter` to the same branch](../../deployment-guide.md#pattern-3-kubernetes--webhook--go-git-pull)
says what that costs in each case.

**G6.** Each process keeps two budgets per client address and minute. Refusals from the
client address check to the signature check use the rejected budget; past it, the answer
is `429` and the handler logs no WARN. Deliveries that pass every filter use the verified
budget; past it, the answer is `429` and no pull starts. Unsigned requests cannot use up
the verified budget. Refusals after the signature check log at most one
WARN per address and reason per minute.

**G7.** With a puller, `200` means that the signature is valid and a pull is queued.
The answer does not wait for the pull and does not contain its result.

**G8.** Without a puller, a delivery rescans the files on disk and the answer waits
for it: `200` if the rescan succeeds, `500` if it fails.

**G9.** One worker does all pulls after the startup pull: those that deliveries cause and
those of `sync.poll_interval`. Unless BlogFlow stops first, a pull starts after each accepted
delivery. Deliveries that arrive before a pull starts share it; those that arrive while it
runs share the next one. A minimum gap separates the starts of two pulls. The interval counts
from the end of the last pull and its rescan, whatever started them.

**G10.** After a failed pull or rescan, BlogFlow pulls again at the next accepted delivery
and, if `sync.poll_interval` is set, at the latest when the interval has passed. Without the
interval, it does not try again by itself. The first of these pulls that succeeds is followed
by a rescan, even if it finds no new commit. Nothing limits how long the failures can last.
A download that fails repeatedly — the first clone, or a re-clone — is instead retried with
exponential back-off, one minute doubling to a cap of one hour (guide,
[Volume strategy](../../deployment-guide.md#volume-strategy)): a sync inside the window is acked
like any other delivery and skips the clone or re-clone download — a first clone is skipped outright; on the
re-clone path the tick attempts the pull first (which may rewrite `.git/config` and may attempt a
fetch), and a pull that fails with a local repository error again skips the re-clone; the sync counts as `pull_failed` and logs `action=download_deferred`, which names the
next attempt. Without the interval, nothing retries
when the window closes: push again after that time, or restart. A successful sync, a restart, or
a call with a different repository URL, branch or content directory clears the back-off.

**G11.** After a failed pull or rescan, the posts, pages and search index of the last
successful rescan stay online, including posts that a newer commit has removed.
Configuration, templates and files under `/static/` can already be newer. Each replica is on
its own: one can be up to date while another still shows a removed post.

**G12.** If the new `site.yaml` cannot be loaded, the rescan publishes the content
with the old configuration. The outcome is still `changed`: the log line
`config reload failed` and `blogflow_sync_reload_errors_total{kind="config"}` show the error.

**G13.** Rescans never overlap. One lock covers configuration, templates, content and
search.

**G14.** BlogFlow clones again only if the local git data is unusable, and completes
the new clone before it replaces the old checkout. After any other failed fetch, the
checkout stays in place.

**G15.** Over HTTP, HTTPS and SSH, BlogFlow waits for the server at most two minutes in
the startup pull and at most ten minutes in each later pull; a pull whose server sends no data
for two minutes ends there, so a server that does not answer delays the pull of a later
delivery by at most two minutes, and the ten-minute limit is the slow-download worst case. A
server that buffers the whole pack before sending is silent during the compute and counts as
silent. The data a fetch receives is capped as well: over HTTP and HTTPS, per response — at most 256 MiB for the
packfile, 8 MiB for the reference advertisement and 64 KiB for an error answer; over SSH,
one 256 MiB budget for the whole connection, covering the handshake, the advertisement and
the pack together. A fetch past its cap fails, keeps the checkout and tries again at the
next sync. The cap bounds the data received and so the transfer; it does not bound the
memory or the time a pack's inflated objects can consume while BlogFlow unpacks it.

**G16.** Each process runs exactly one sync strategy. The webhook path exists only
with `sync.strategy: webhook`. There, after startup, a process pulls only after a delivery
that it receives itself and, if `sync.poll_interval` is set, on that interval.

**G17.** The strategy, `sync.poll_interval`, the webhook settings, `sync.repo` and
`sync.branch` are read at startup. A reload does not apply a change to them: the running value
stays in force until
a restart. [`configuration-system.md`](./configuration-system.md) §2.6 says which changes
log a WARN. After a restart, a changed `sync.branch` takes effect with the first successful
pull. Until then the old branch stays online.

**G21.** At the first successful pull of each process, at the first one after BlogFlow failed
to update the checkout, and at each new commit that it fetches, BlogFlow makes the checkout
match the fetched commit of `sync.branch`, limited to `sync.sparse_dirs`. It undoes changes
made by hand and deletes files that do not belong to that commit. A `.git` directory below the
top level and `.blogflow-*` entries at the top level can stay; BlogFlow never serves them.
If all files of the commit are in place and only the cleanup around the reset could not remove
an entry, such as an empty mount point outside `sync.sparse_dirs`, the pull succeeds: BlogFlow
publishes the content, logs an ERROR that names the entry, and tries again at the next pull
whose fetch succeeds. Until that works, the site can still show the entry. If the reset cannot
write a file or delete an entry, for example a file in the configured directories that is not
in the repository, or if the cleanup cannot read the index or a directory, the pull fails.
Other pulls do not check the files, so BlogFlow does not notice changes to them.

## 3 · Functional Test Scenarios

Each test named goes red when the part of the guarantee in its row is removed. A guarantee, or a
part of one, that has no row here is not claimed to be tested. The four handler behaviours that
[#464](https://github.com/khaines/blogflow/issues/464) listed as untested now have rows.

| What the test proves | Test |
|---|---|
| G1, G2: the signature before the event and the branch filter, and event before branch; G2, G5: no queued pull after a refusal and, without a puller, no rescan; G8: the rescan and its answer | `TestWebhookRequestsTotal_CountsEveryExit` |
| G3: the header shape, and `max_body_size` | `TestWebhookHandler_MalformedSignatureSkipsBodyRead`, `TestWebhookHandler_BodyTooLarge` |
| G1: the client address before the signature header, and the verified budget after the filters; G6: both budgets, the verified one per address, and the WARN bound | `TestWebhookHandler_ForbiddenIPUsesFailureBudget`, `TestWebhookHandler_FilteredDeliveriesSkipVerifiedBudget`, `TestWebhook_VerifiedBudget429EnqueuesNothing`, `TestWebhookHandler_XForwardedFor`, `TestWebhookHandler_WarnLineBound` |
| G7: the enqueue only | `TestWebhookWorker_HandlerEnqueuesOnly` |
| G7: the answer does not wait for the pull, within seconds rather than at the pull's limit | `TestWebhookHandler_AnswerDoesNotWaitForThePull` |
| G1: the method check before the address check; G6: the rejected budget per address, and no WARN past it | `TestWebhookHandler_MethodCheckedFirst`, `TestWebhookHandler_FailureBudgetIsPerAddress`, `TestWebhookHandler_OverBudgetLogsNoWarn` |
| G5: the startup WARN when `branch_filter` differs from the pulled branch, in the webhook arm with a puller only | `TestBuildSyncStrategy_BranchFilterMismatch` |
| G5, §5.2: the `202` answer, its header and the DEBUG line carry a cleaned ref (printable runes only, at most 256 bytes, valid UTF-8), and the shared helper cleans the other echoed values too | `TestWebhookHandler_SkippedBranchEcho`, `TestWebhookHandler_EchoHelperCleansEventName`, `TestWebhookHandler_DeliveryIDIsCleaned`, `TestPanicTextIsCleaned` |
| G9: coalescing, the gap, and the interval after the end of a run | `TestWebhookWorker_CoalescesConcurrentDeliveries`, `TestWebhookWorker_GapBetweenPullStarts`, `TestSyncWorker_Schedule`, `TestSyncWorker_DeliveryAndTickAtOnce` |
| G10: the next delivery or the next interval rescans | `TestWebhookWorker_ReloadPending`, `TestSyncWorker_WhatRescansNext`, `TestSyncWorker_Schedule` |
| G11: a failed pull rescans nothing | `TestWebhookWorker_PullErrorSkipsRescan` |
| G13: the order of publishes | `TestContentReloaderPublishesInScanOrder` |
| G14: a failed fetch keeps the checkout, and the old one until a new clone is complete | `TestCloneOrPull_FetchFailureKeepsCheckout`, `TestCloneOrPull_FailedRecloneKeepsCheckout` |
| G15: a limit on the pulls after startup, and that a clone and a fetch over HTTP and SSH stop waiting at it; a server that sends no data for two minutes ends the pull — over HTTP, HTTPS and SSH — with the checkout kept, a server that keeps sending data is never cut at that limit, a silent dial ends at it too, and the startup pull's total stays the limit that fires there. The per-response data cap: a fetch over SSH and over HTTP fails past the cap and keeps the checkout, a response of exactly the cap reads cleanly, and which cap each response gets | `TestSyncWorker_PullLimit`, `TestCloneOrPull_StalledServerEndsAtTheLimit`, `TestCloneOrPull_SilentHTTPServerEndsAtTheIdleLimit`, `TestCloneOrPull_HTTPSSilentServerEndsAtTheIdleLimit`, `TestCloneOrPull_SSHSilentServerEndsAtTheIdleLimit`, `TestCloneOrPull_SSHDialSilenceEndsAtTheLimit`, `TestCloneOrPull_StartupShape_TotalLimitStaysTheOneThatFires`, `TestCountingRoundTripper_DripKeepsThePullAlive`, `TestIdleConn_SlowButAliveThenSilent`, `TestCloneOrPull_IdleCutMidPackSweepsThePartialPack`, `TestCloneOrPull_SSHFetchDataLimit`, `TestCloneOrPull_HTTPFetchDataLimit`, `TestCountReader_Boundary`, `TestCapForResponse` |
| G16: the webhook wiring only | `TestBuildSyncStrategy_WebhookWiring`, `TestBuildSyncStrategy_WebhookPullsOnInterval` |
| G17: the strategy, interval and webhook WARNs only | `TestReloadHandler_StartupScopedWebhookValues`, `TestReloadHandler_StartupScopedPollInterval` |
| G18: a connection with the right host key, and none with an unknown or a different one, before any login; not that no setting turns the check off | `TestCloneOrPull_SSHHostKey` |
| G17: after a restart, a changed `sync.branch` takes effect with the first successful pull | `TestPull_FollowsBranch` |
| G21: a new process repairs a cut-off checkout; when a quiet pull resets; an entry that only the cleanup has to remove, and cannot, does not fail the pull, and its removal is tried again; a cleanup that cannot read the index or a directory fails the pull; the files match the commit and `sync.sparse_dirs` | `TestPull_RepairsCheckoutAtStart`, `TestPull_TrustsOnlyACompleteSync`, `TestPull_FailedCleanupIsRetried`, `TestResetCheckout_SparseFuzz`, `TestCloneOrPull_SparseCloneHoldsOnlyTheSet`, `TestPull_MissingObjectsChangeNothing`, `TestCloneOrPull_CloneOverFiles`, `TestPull_TypeChanges`, `TestClone_SparseResetFails`, `TestPull_Leftovers`, `TestPull_LeftoverInAFullCheckout`, `TestClone_SparseLeftover`, `TestReclone_SparseLeftoverFails`, `TestPull_BlindCleanupFails` |
| G22: a refused URL opens no connection and changes no file, also with a damaged checkout; an empty URL does not fall back to the saved one; when a saved credential is used | `TestCloneOrPull_RefusesURL`, `TestPlanSavedRemote` |

## 4 · Performance

The request path does no git work when a puller is wired; a wrong signature costs at most
one bounded body read and one HMAC. One process runs one strategy; for several replicas see
the guide's [High Availability](../../deployment-guide.md#high-availability-multi-replica-deployments).
No target is stated for push-to-visible time: nothing measures it (§7.4).

## 5 · Security

### 5.1 Authentication

**Inbound.** A delivery counts only with a valid HMAC-SHA256 signature over the raw
body, compared in constant time. The signature covers the body only, not the event
header, the delivery ID or the sender's address. `allowed_ips` is a second, optional
limit. It is only as good as the client address (guide,
[Client IP resolution](../../deployment-guide.md#client-ip-resolution)). The signature
decides who can ask for a pull, not what is published: BlogFlow does not compare the
delivery with the commit that it fetches. It also publishes the newest commit of
`sync.branch` without a delivery: at each start and, with `sync.poll_interval`, on that
interval.

**Outbound.** BlogFlow uses the SSH key if one is set, otherwise the token (guide,
[Authentication Reference](../../deployment-guide.md#authentication-reference)). An
`https://` remote is checked by its certificate, an SSH remote by its host key.
**G18.** BlogFlow connects to an SSH remote only if a known_hosts file contains the
remote's host key. No setting turns this check off.

**G22.** Before a clone, a fetch or a re-clone changes a file or opens a connection,
BlogFlow refuses a configured repository URL that would send a password or a token
unencrypted, that has a query or a fragment, or that it cannot read (guide,
[Repository URL rules](../../deployment-guide.md#repository-url-rules)). It uses a
credential saved in `.git/config` only over `https://`, for the same repository, and if no
other is configured.

### 5.2 Data classification

| Data | Class | Handling |
|---|---|---|
| Delivery body | Can contain contributors' names and e-mail addresses | Held in memory for the request only, except a skipped `ref`, which the `202` body, the `X-Blogflow-Branch-Skipped` header and a DEBUG line repeat. Only `ref` is read from it, and only when a branch filter is set. The echoed `ref` is cleaned before it is used: non-printable runes are dropped, an invalid UTF-8 byte becomes U+FFFD, and the text is cut at 256 bytes on a UTF-8 rune boundary |
| Signature and secret | Secret | Never logged |
| Client IP | Normally personal data | Used for the allowlist and the budgets, and held in memory for the budgets. Written to the log: see the guide, [Visitor data in logs and traces](../../deployment-guide.md#visitor-data-in-logs-and-traces) |
| Checkout | Can be private. Its `.git` holds contributors' names and e-mail addresses | Stays on the content volume, one for each replica. A removed post can remain on each of them and in the repository's history |

## 6 · Threat Model

**Beyond the diagram:** a proxy in front, whose forwarded client address counts only if the proxy is inside `server.trusted_proxy_cidrs`, and the content volume (untrusted input).

| Who | What they can do | What limits it |
|---|---|---|
| Anyone who reaches the webhook path without the secret | Cause a refusal, at most one bounded body read and one HMAC, and one access-log line for each request | `allowed_ips`; the rejected budget limits WARN lines, not access-log lines |
| Someone with one captured delivery | Repeat it, also under another allowed event name. BlogFlow then publishes what the branch holds now (without a puller, the files on disk). They cannot choose the content | The verified budget for each address and, if BlogFlow pulls, the gap: at most one pull start every 10 seconds in each process, from however many addresses. `sync.poll_interval` does not raise this limit. Replacing the secret and restarting ends it (D-4) |
| Someone who can push to the content branch | Choose what the site publishes. The webhook secret, `allowed_events` and `branch_filter` do not hold a commit back: a start publishes it too and, with `sync.poll_interval`, so does the next pull on the interval | Not limited here: limit who can push at your Git host. `overlay-filesystem.md` §6.4 says which files are never served |
| Someone who controls the Git server | Choose the content. Keep a pull waiting, so that a push goes online later, also one that removes a post. Send data until the volume or the memory is full | The time limit, the two-minute silence limit and a cap on the data received (G15): a pull with no data for two minutes ends there — over HTTP, HTTPS and SSH, per transfer; the data cap is per response over HTTP and HTTPS — at most 256 MiB for the packfile, plus small caps for the advertisement and an error answer; over SSH, one 256 MiB budget for the whole connection. Only one pull runs at a time, and no request waits for it. The limits are constants, not settings; the cap bounds the data received and so the transfer, not the memory or time a pack's inflated objects can consume while unpacking. `git://`, reachable only with `sync.allow_insecure_repo`, is not covered |
| Someone between BlogFlow and the Git remote | Over `https://` or SSH, stop updates, but not read or change the content. With an unencrypted URL (`sync.allow_insecure_repo`), choose the content | Certificate or host key (G18) |

> **A data cap, not a watchdog ([#397](https://github.com/khaines/blogflow/issues/397), decided).** go-git's packfile parse takes no context and cannot be cancelled, so a watchdog could only return to the caller while the parse goroutine kept running and writing to `.git` under the sync lock. The bound is instead on the data a fetch receives (G15). The caps are constants; there is no setting to raise or lower them. #397 decided no watchdog on the parse and a cap on the bytes received; the per-request watchdog that ends a transfer whose server sends no data is the silence limit (G15), and it acts on the transfer, not on the parse.

### 6.1 Weaknesses and their issues

| Weakness | What the operator sees | Issue |
|---|---|---|
| `branch_filter` differs from the branch BlogFlow pulls: a push to the pulled branch starts no pull | One WARN at startup in the webhook arm with a puller, naming `branch_filter` and the pulled branch; none with no puller, or when the pulled branch (the `--content-branch` value, else `sync.branch`) equals `branch_filter`. A push the branch filter skips gets `202` with the ref and `outcome="branch_skipped"`; an `allowed_events` list without `push` refuses the push first: `403`, `outcome="event_rejected"` | Accepted: see the guide, [Set `sync.branch` and `sync.webhook.branch_filter` to the same branch](../../deployment-guide.md#pattern-3-kubernetes--webhook--go-git-pull) |
| After a kill, a crash or a failed reset (full disk, missing permission, a file that BlogFlow cannot delete), the checkout stays half-updated until a pull succeeds | `pull failed` in the log; the site can show removed posts and, after a restart, a mix of old and new content | Accepted: see the guide, [BlogFlow overwrites the content directory](../../deployment-guide.md#blogflow-overwrites-the-content-directory), [#516](https://github.com/khaines/blogflow/issues/516) |
| With `poll`, a removed post stays online while a pull or a rescan fails, for example because the disk is full or two posts in the new commit have the same slug | `poll sync:` with `pull failed`, `rescan failed` or `panicked` at each interval, counted as `pull_failed` or `reload_failed` with `trigger="poll"` | [#458](https://github.com/khaines/blogflow/issues/458) |
| With the webhook strategy and a puller, a removed post stays online if the startup pull, a later pull or the rescan fails, until a later rescan publishes the removal. Without `sync.poll_interval`, only a delivery or a restart tries again | `content bootstrap: pull failed` at a start, otherwise `pull_failed` or `reload_failed`; the provider shows 200 | Accepted: see the guide, [Removing a post](../../deployment-guide.md#removing-a-post-1) |
| Stale content has a gauge but no shipped alert | `blogflow_sync_last_success_timestamp_seconds{strategy}` holds the time of the last successful sync (the startup pull for any strategy when `sync.repo` is set; poll: last successful sync; webhook: last successful sync or a successful inline rescan; sidecar: last successful reload; watch: last reload a file event started). It does not exist before the first success, or after a restart until the next success or the startup pull, and a quiet repository ages it with `webhook` and no `sync.poll_interval`, with `sidecar`, and with a webhook that does not pull at any interval | [#458](https://github.com/khaines/blogflow/issues/458) |
| Several webhook replicas: without `sync.poll_interval`, only the one that receives a delivery pulls. With it, the others follow up to one interval plus the time of the pulls before and after it later | The other replicas serve stale content, including removed posts | Accepted: see the guide, [Webhook with `poll_interval`](../../deployment-guide.md#webhook-with-poll_interval) |
| The chart's webhook setup does not pull | 404 on the webhook path | [#383](https://github.com/khaines/blogflow/issues/383) |

## 7 · Observability

### 7.1 Logging

The server's access log still records every request to the webhook path, with its client
IP, also past a budget; what the log holds and for how long is the guide's
[Visitor data in logs and traces](../../deployment-guide.md#visitor-data-in-logs-and-traces).
No line carries the secret or the signature.

If a webhook or poll pull still runs when BlogFlow exits, a WARN says so
(`webhook_pull_abandoned`, `poll_pull_abandoned`). The next successful pull completes it.

### 7.2 Metrics

**G19.** `blogflow_webhook_requests_total` counts the handler's answers to POST
requests. `blogflow_sync_pull_total` counts finished pulls after the startup pull, by what
started them: `trigger="webhook"` if at least one delivery waited for the pull,
`trigger="poll"` if only `sync.poll_interval` did. It does not count the startup pull or a
pull that a shutdown cancelled.

With a puller, `outcome="ok"` means accepted; `blogflow_sync_pull_total` and the `webhook
sync:` log lines say whether the push reached the site (guide, [Sync pull health](../../deployment-guide.md#sync-pull-health)).
With `sync.poll_interval`, a push whose own pull failed can go online with a later pull that
counts as `trigger="poll"`.

`blogflow_sync_last_success_timestamp_seconds{strategy}` (absent until the first successful
sync), `blogflow_sync_reload_errors_total{kind}` and the `revision` on the `webhook sync:
content updated` line are documented in the guide, [Sync pull health](../../deployment-guide.md#sync-pull-health).

### 7.3 Tracing

**G20.** Nothing links a pull to the delivery that caused it: several deliveries can
share one pull, and a pull starts its own trace.

### 7.4 Alerting

All outcome series exist from startup, so an alert with `absent()` on one of them does
not fire while BlogFlow is scraped. The freshness gauge is not an outcome series: it does not
exist before the first successful sync, or after a restart until the next success or the startup
pull when `sync.repo` is set, so `absent()` on it fires on a site that has never synced and on a
restarted pod that has not synced yet. No shipped alert covers stale content. The one
Azure rule is for missing metrics, and it is off when the app may scale to zero.

## 8 · Rollout & Risk

The operator steps are the guide's [Pattern 3](../../deployment-guide.md#pattern-3-kubernetes--webhook--go-git-pull).
To check a push, wait for a line with `trigger=webhook` that says
`webhook sync: content updated` or `webhook sync: already up to date`; the delivery's 200
does not show it. To go back, follow the rollback steps in [Repository URL
rules](../../deployment-guide.md#repository-url-rules).

## 9 · Open Questions & Decisions

| # | Decision | Reason |
|---|---|---|
| D-1 | The answer does not wait for the pull | A git-host outage must not become a provider-side failure, and a slow pull must not hold the request; the outcome moves to a counter (G7) |
| D-2 | No replay protection | Skipping a delivery whose commit is already in the checkout's history would keep a post online after a force-push that removed it. The verified budget, per client address, and, with a puller, the gap between pulls limit the cost of a repeat instead |
| D-3 | Two request budgets plus one log budget | An unauthenticated caller sharing an address with the provider must not be able to starve a real delivery (G6) |
| D-4 | Settings and the secret are applied at startup only | A read at reload cannot deliver a rotation: the delivery that would load the new secret is signed with it and refused before the read (G17) |
| D-5 | A failed configuration or theme reload does not fail the delivery | Publishing content is worth more than withholding it for a configuration error, and the old configuration is still valid (G12) |
| D-6 | A verified delivery over the budget still gets `429` and starts no pull | The verified budget is charged only for signature-verified deliveries that pass the event and branch filters; past it the answer is `429`, no pull starts, and BlogFlow logs at most one WARN per address and minute, counted as `outcome="verified_budget_exceeded"` (G6). When BlogFlow pulls, the 10-second minimum gap between pull starts allows at most six delivery-triggered starts per minute, so with the default `rate_limit` (10 per minute) the budget is a tripwire rather than a rate limit; with `rate_limit` set to six per minute or less the budget is the effective cap. Without a puller it is the only per-address cap on synchronous rescans, which a leaked secret could otherwise repeat at will. Accepted cost: GitHub does not automatically redeliver failed webhook deliveries, so a push whose delivery got `429` goes online at the next accepted delivery, once the pull or rescan it starts succeeds, at a restart, at a manual redelivery (which can itself get a `429`) within GitHub's 3-day window, or at a later successful pull on `sync.poll_interval` when a puller is wired and the interval is set (a failed pull rescans nothing; G10). The guide's [Pattern 3 security notes](../../deployment-guide.md#pattern-3-kubernetes--webhook--go-git-pull) hold the operator recovery |

## 10 · References

- [`configuration-system.md`](./configuration-system.md) §2.4, §2.6, §3.2 rows 36–37 and
  [`overlay-filesystem.md`](./overlay-filesystem.md) §2.4, §6.4
- The guide: [Webhook status codes](../../deployment-guide.md#webhook-status-codes),
  [SSH key requirements](../../deployment-guide.md#ssh-key-requirements)

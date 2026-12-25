# Changelog

## main / unreleased

### Bugfixes

* [BUGFIX] gitops: BlogFlow now runs only one content reload at a time. In v0.5.0, webhook deliveries that arrived together each reloaded the site at the same time. That used more memory, and nothing made sure that the newest content was published last. If BlogFlow does not pull (`sync.repo` or `--content` is not set), a delivery that arrives during a reload now waits for it, so its answer can take longer. You do not need to do anything. #317
* [BUGFIX] gitops: whitespace around `BLOGFLOW_GIT_TOKEN` is now removed, as it already was for `BLOGFLOW_GIT_TOKEN_FILE`, and a blank token counts as not set. #322
* [BUGFIX] gitops: a failed sync no longer deletes the content directory. Network, DNS, authentication, remote-side and post-fetch failures keep the existing checkout serving, so templates, static files and media stay available; the replacement clone is staged inside the content volume and installed per top-level name, with only a two-rename window per served name. Only local repository state a fresh clone repairs triggers a re-clone: a `.git` that cannot be opened, a `HEAD` that cannot be read, a lost remote configuration in `.git/config`, and local ref or object errors the fetch itself raises. A corrupt or missing object store is instead repaired by the next successful fetch, and a failure after a successful fetch (a wrong `sync.branch`, or a worktree/reset error) is reported and not auto-repaired. #311
* [BUGFIX] gitops: a corrected `sync.repo` URL is adopted on the next fetch. The fetch uses the configured URL instead of the one persisted at clone time, so a moved or renamed content repository recovers without deleting the content volume. Credentials stored only in `.git/config` are never sent to a different URL — configure `BLOGFLOW_GIT_TOKEN` or an SSH key for the new remote. #311
* [BUGFIX] gitops: re-clone scaffolding left behind by an interrupted swap (`<content>/.blogflow-old-*`, `<content>/.blogflow-reclone-*`) is reclaimed on the next sync attempt. A swap writes a record into the staged clone's `.git` naming its holding dir, staging dir and the names it adds; the next sync uses it to restore the parked checkout and remove only the names the swap had added, so an entry the previous checkout has and the new clone does not is never deleted. Only directories the engine created are reclaimed: a repo-tracked `.blogflow-*` path is never deleted, restored from or counted, is never served, and is reported once at Warn. The record file is fsynced; the renames and directory entries are not, so recovery covers a process crash, not power loss. On a committed swap the record is dropped only after its directories are gone, so a cleanup that fails is retried on the next sync; on a restore it is dropped once the parked checkout is back, and the leftovers are removed on the next sync. An invalid or duplicated record stops sync with a loud error that touches nothing, and a record naming a holding dir that is gone is tolerated loudly: no live name is deleted and the sync continues. The deployment guide tells operators never to delete scaffolding by hand, and gives one copy-aside, delete, re-clone procedure for a refused sync. Rollback failures name the retained holding directory instead of being discarded. #311
* [BUGFIX] overlayfs: the `.blogflow-` namespace is reserved on every layer and is refused and hidden exactly like `.git` (`fs.ErrPermission`, omitted from listings and directory handles, and refused through symlinks). Content repos must not commit `.blogflow-*` paths: they are never published, and gitops leaves them in place and logs one warning (a sparse checkout still removes them along with every other top-level path outside the sparse set). #311
* [BUGFIX] Server: content reloads clear the overlay's negative cache before rescanning, so a path that missed while the checkout was being swapped can no longer stay pinned to the embedded defaults for the life of the process. #311
* [BUGFIX] cmd: the bootstrap failure log now says whether the previous checkout is being served or whether only the embedded defaults are available. #311
* [BUGFIX] gitops: a webhook delivery now pulls the content repository before rescanning, so pushed content reaches the site (previously it only re-read the startup checkout). An unchanged pull no longer rebuilds or republishes the site, and a failed pull publishes nothing in that run — the next run republishes once, because a pull can fail after it has already checked out new content. #318
* [BUGFIX] Server: links to a post or tag now work when the slug or tag holds a character that has its own meaning in a URL, such as `?`, `#` or, in a tag, `/`, and when a tag has capital letters. In v0.5.0, readers who clicked the tag `Go`, `c#` or `ci/cd`, or a post with the slug `what-now?`, got a 404. The default theme, the search results, the feed and the sitemap now write the encoded address. No post, page or tag moves to a new address. **If your theme has its own templates**, its links to tags with capital letters now work too. For the other characters, use the new [link functions](docs/theme-development.md#links-to-posts-pages-and-tags), and read there first what they mean for a rollback. #325
* [BUGFIX] Server: the sitemap now lists a page at `/pages/<slug>`. v0.5.0 listed it at `/<slug>`, which never led to the page. You need no redirects, because the old addresses never worked. #325
* [BUGFIX] Server: when `site.base_url` ends in `/`, the links in the feed and the sitemap, and the default theme's `og:url`, no longer contain `//`. You do not need to change the setting. #325
* [BUGFIX] Server: feed readers, crawlers and CDNs that ask by date whether `/feed.xml` or `/sitemap.xml` has changed no longer miss changes. v0.5.0 compared only the date of the newest post (for the sitemap, the newest post or page), so it could answer `304 Not Modified` after you edited a post or added one with an older date. BlogFlow now compares only the `ETag`, and no longer sends `Last-Modified` for these two addresses. A client that sends only a date gets the whole document each time. Caches can still keep a copy for up to one hour, as before. You do not need to do anything, and old posts do not appear as new. #313

* [BUGFIX] gitops: with `sync.strategy: sidecar`, BlogFlow now follows git-sync's link if you pass that link with `--content`, such as `--content=/data/content/current`. A push then updates posts, pages, static files and templates without a restart. v0.5.0 and older read the link only when they start. After a push, the whole site was empty, or it kept showing the old content, including posts that you had removed, until a restart. **If you use git-sync**, change the version and the settings together, not one before the other: `--content`, three git-sync arguments and a new init container ([settings](docs/deployment-guide.md#key-sidecar-excerpt)). If paths in your `site.yaml` start with `current/`, such as `posts_dir: current/posts`, remove `current/` in the same change. If you keep `--content=/data/content` with `posts_dir: current/posts`, your posts update as before. The Helm chart (#383) and `examples/k8s/sidecar` (#387) do not have these settings yet, and they install version 0.1.0 (#422). With this strategy, BlogFlow no longer creates missing directories for `--content`, `--theme` and `--config`, because that could stop git-sync from creating its link. It logs a line such as `content directory not found` and exits. If `--config` goes through git-sync's link, set the strategy with `BLOGFLOW_SYNC_STRATEGY`, not only in `site.yaml`. Without `--content`, it logs an ERROR and does not show your content. The log line `symlink swap detected, reloading content` is gone: look for lines that start with `sidecar sync:` ([meaning](docs/deployment-guide.md#check-an-update)). The new metric `blogflow_sync_reload_total{strategy,outcome}` counts updates by result (`ok`, `relink_failed`, `reload_failed`). **Before a rollback**, follow the steps in [Repository URL rules](docs/deployment-guide.md#repository-url-rules). #319

### Changes

* [ENHANCEMENT] gitops: BlogFlow now logs a WARN when a config reload changes `sync.strategy` or, with the webhook strategy, the webhook secret or a setting under `sync.webhook`, for example `sync.webhook.allowed_ips change ignored until restart`. As before, BlogFlow applies these settings only when it starts, but v0.5.0 did not say so: an address that you removed from `allowed_ips` stayed allowed, and a secret that you replaced in its file stayed valid. The line never shows the secret or the addresses. **Restart BlogFlow after every change to these settings, and do not wait for the WARN**, because it can come late or not at all ([why](docs/deployment-guide.md#change-the-secret-or-another-webhook-setting)). #317
* [ENHANCEMENT] gitops: with the webhook strategy, BlogFlow now logs the WARN `webhook allowed_ips without a trusted proxy` at startup if `sync.webhook.allowed_ips` is set and `server.trusted_proxy_cidrs` is empty. Behind a proxy, the list then refuses every delivery or, if it contains the proxy's address, admits everyone who comes through the proxy. A delivery still needs a valid signature. If your Git provider connects to BlogFlow directly, there is nothing to do. As before, BlogFlow accepts a signed delivery again if someone sends it again; the deployment guide now says [what that can do](docs/deployment-guide.md#captured-deliveries). #320
* [ENHANCEMENT] gitops: when BlogFlow refuses a webhook delivery after the signature check, it now logs at most one WARN per minute for each address and reason, and it shortens a long event name. The reasons are a missing event header, an event that is not allowed, an invalid payload, and too many deliveries. In v0.5.0, every refused delivery logged a line, so someone with one captured delivery could fill the log. **If you alert on these lines**, use `blogflow_webhook_requests_total{outcome}` instead: it counts every refused delivery. #320
* [CHANGE] Server: `/static/` now serves only files, never a directory. A directory URL such as `/static/`, `/static/docs` or `/static/docs/` returns 404; v0.5.0 showed the directory's `index.html`, or a list of its files. A file named `index.html` can no longer be opened under `/static/`, because its URL redirects to the directory. **Before upgrading**, rename such files, for example to `guide.html`, and update links to them and to directory URLs. v0.5.0 serves the new name too, so you can do this first. A path with a file or directory name that starts with `.` also returns 404. This includes `/static/.well-known/security.txt`: move that file to `static/security.txt` and point your proxy or CDN at it. A name that is too long or not valid, and a link that loops, now return 404 instead of 500. `site.homepage: "static:<path>"` still works, also for an `index.html`, unless the path is or goes through a link to a hidden file or directory. At startup and after each content reload, BlogFlow logs `static file refused` for hidden files and refused links under `static/` (the first 20). See [Static asset rules](docs/deployment-guide.md#static-asset-rules). #312
* [CHANGE] Config: BlogFlow no longer starts when the content repository (`sync.repo`, `BLOGFLOW_SYNC_REPO` or `--content-repo`) is an unencrypted URL (`http://`, `git://`), a local source (`file://` or a path), a URL it cannot read, or a value that is blank or has whitespace around it. An empty value still means no content repository. **When upgrading**, change the value to `https://`, `ssh://` or `user@host:path` together with the version, not before it: v0.5.0 ignores a changed URL when it already has a checkout ([steps](docs/deployment-guide.md#repository-url-rules)). For local development only, the new `sync.allow_insecure_repo` (`BLOGFLOW_SYNC_ALLOW_INSECURE_REPO`, default `false`) allows unencrypted and local sources, and BlogFlow logs a WARN starting `insecure content repository` at startup and after every successful config reload. Prefer the environment variable: v0.5.0 and older do not start while the key is in `site.yaml`, so remove it before rolling back. The check applies to every `sync.strategy`, and a bad `sync.repo` is refused even when `--content-repo` overrides it. #322
* [CHANGE] gitops: webhook deliveries are acknowledged before the pull. BlogFlow answers 200 once the signature, event and branch filters and rate limits pass, then pulls and rescans in the background; deliveries that arrive during a pull coalesce into one more pull, and pull starts are at least 10s apart, so a push can take up to 10s longer to appear. A 200 in GitHub's delivery log now means "accepted", not "live". Each sync is logged as a "webhook sync:" line and counted in `blogflow_sync_pull_total{trigger,outcome}` (`changed`, `unchanged`, `pull_failed`, `reload_failed`) and `blogflow_sync_pull_duration_seconds`. A failed sync keeps the current content serving and is not retried until the next delivery. Webhook and poll pulls require `--content`; without it BlogFlow logs an ERROR at startup and does not pull (the checkout would land outside the layer that is served). `sync.poll_interval` is ignored outside `strategy: poll` and now logs a WARN. `sync.repo` and `sync.branch` changes take effect after a restart. The Helm chart does not pass `--content` yet; see #383. #318
* [CHANGE] gitops: a content volume must be backed by at least twice the clone size, because a re-clone stores the new checkout beside the old one; a re-clone that runs out of space logs a warning once and keeps the checkout. Only one process may pull into a content volume. See the deployment guide's "Recovering from an interrupted re-clone" section for what the `.blogflow-*` directories are and how they are reclaimed. Never delete them by hand: if sync stops, that section gives the one safe procedure. #311
* [CHANGE] content: a skipped file now logs one message, `skipping file`, with `reason`, `path`, a non-empty `error`, `size_bytes` when known and `max_bytes` for a size refusal; the reason is no longer encoded in the message text. The messages it replaces were `skipping file: read error`, `skipping file: front matter parse error`, `skipping file: post missing required date`, `skipping file: render error` and `skipping file: invalid generated slug`; an oversized file used to log `skipping file: render error` when only its body was too large, and `skipping file: read error` once the file itself was over the 64 MiB read limit. Alert on the new `blogflow_content_scan_skipped_files{reason}` gauge (`size`, `read`, `parse`, `render`, `slug`) instead of on message text, and check it after upgrading: a skipped file is not on the site, whatever the reason, and `/readyz/content` stays green as long as one post is published. A refused front matter `image` skips the whole post, with a fixed error message that does not echo the value. #324
* [CHANGE] content: the stricter URL check also blocks a few ordinary relative destinations. For an encoded colon in the first path segment (`shot%3A1.png`, `C%3A/dir`), start the path with `./`. These four forms are also blocked: `/%2Ffoo`, `%2F%2Fhost`, `\\server\share` and `/%5Cfoo`. Browsers read them as paths on your own site, so they were never live off-site links. Use a single leading `/` for a path on your site, or a full `https://` URL for another host. A colon after a path separator (`foo/bar:baz`) or in a query (`?q=a:b`) is now allowed. #316
* [CHANGE] content: a front matter `image` must be an `http` or `https` URL, or a path on your site. `mailto:` values, and protocol-relative values written with backslashes or a control character such as a tab (`\\host/og.png`, `/\host/og.png`, `/<tab>/host/og.png`), were accepted before. They are now refused, and the whole post is skipped with `reason=parse`. A colon after a path separator (`images/a:b.png`) is now accepted. #316
* [CHANGE] content: goldmark 1.8.8 changes how a few Markdown shapes render. A line holding only `</script>`, `</style>` or `</pre>` now starts an HTML block that runs to the next blank line, so everything under it is omitted from the page (shown as `<!-- raw HTML omitted -->`; with raw HTML enabled the block is passed through unrendered); add a blank line after the tag or remove it. A text line followed directly by a table and a `---` line, with no blank lines, now renders a paragraph, the table and a rule instead of an `<h2>` heading. Check content repos for these shapes before upgrading. #392
* [CHANGE] Config: BlogFlow no longer starts when `server.read_timeout`, `server.write_timeout` or `server.idle_timeout` is above 0 but below `1s`. v0.5.0 accepted those values; it already refused `0` and negative ones. **Before upgrading**, raise any such value to at least `1s` in `site.yaml` and in `BLOGFLOW_SERVER_READ_TIMEOUT`, `BLOGFLOW_SERVER_WRITE_TIMEOUT` and `BLOGFLOW_SERVER_IDLE_TIMEOUT`. v0.5.0 accepts the new value too, so you can change it first. If this restarts v0.5.0 or older, first read "Upgrading from v0.5.0 or older" in [Metrics exposure rules](docs/deployment-guide.md#metrics-exposure-rules), which says what to check and save before a restart. BlogFlow now logs the timeouts in use once at startup (`server timeouts effective`), and logs a WARN when a config reload changes one, because the change needs a restart. See [Server timeout rules](docs/deployment-guide.md#server-timeout-rules). #326
* [CHANGE] Server: `/metrics` is served only where you choose, and by default not at all. **If you scrape it**, follow the upgrade steps in [Metrics exposure rules](docs/deployment-guide.md#metrics-exposure-rules): set `server.ops_port` (`BLOGFLOW_SERVER_OPS_PORT`) to serve it on a separate port, and let only your scraper reach that port, because it has no authentication. Otherwise your scraper gets a 404, and alerts on BlogFlow metrics can go silent. `server.metrics_public: true` (`BLOGFLOW_SERVER_METRICS_PUBLIC`) serves it on the main port, to everyone who can reach the site. In the Helm chart, `service.opsPort` now makes BlogFlow listen on that port; before, it only added the port to the Service. **Check your values before you upgrade the chart:** it does not render if the ops port is used with a `LoadBalancer` or `NodePort` Service, is 8080 or the same as `service.port`, or differs from the port in `env`. Under Argo CD or Flux, the old version then keeps running. BlogFlow no longer starts when `sync.strategy` is `webhook` and `sync.webhook.path` is `/metrics`: choose another path, and change it at your Git provider too. BlogFlow logs `metrics exposure` at startup, and a WARN when a config reload changes `metrics_public` or `private_health`, because the change needs a restart. **Before you roll back to v0.5.0**, follow the rollback steps in the same section and in [Repository URL rules](docs/deployment-guide.md#repository-url-rules): v0.5.0 makes `/metrics` public again unless an ops port is set, does not start while `metrics_public` is in `site.yaml`, publishes hidden files again, and can send the current git credential to an old repository URL. #310
* [CHANGE] Server: a stricter Content-Security-Policy can make browsers block parts of a customized site. BlogFlow logs nothing when that happens, so **before you upgrade**, run the check in [Content-Security-Policy rules](docs/deployment-guide.md#content-security-policy-rules). With the default theme, (1) and (2) do not apply. (1) **Your theme has `<style>` blocks or `style="..."` attributes:** browsers now ignore them. Move the CSS to a file under `static/css/`, which also works in v0.5.0, or set `BLOGFLOW_SERVER_CSP_STYLE_SRC` to `'self','unsafe-inline'` together with the version, not before it. (2) **Your theme has its own stylesheet:** add the [table alignment rules](docs/theme-development.md#table-alignment). Otherwise table columns in posts lose their alignment. (3) **Another site loads images, scripts or stylesheets from yours**, or you use a second host name for them, such as a CDN: browsers now block this. (4) **You open the site over plain `http://` while `site.base_url` is `https://` or `server.tls_terminated` is on:** the page can lose its styles and scripts. Use the `https://` address. When the rollout is finished, purge the **whole** CDN cache, because an old `main.css` has no table alignment rules. #314
* [CHANGE] Server: a `static:` homepage now gets a Content-Security-Policy. v0.5.0 sent none. Scripts and styles written in the page still work, and so does most content from `https://` addresses. Other things can stop working, for example files from `http://` addresses on other sites, `data:` fonts, scripts that use `eval`, `<object>` and `<embed>`, and some sign-in and payment pop-ups. **Before you upgrade**, read [what the page can use](docs/theme-development.md#static-homepages), and test the page with the new version as described in [Content-Security-Policy rules](docs/deployment-guide.md#content-security-policy-rules), including its forms and pop-ups. #314
* [CHANGE] Server: BlogFlow ignores the request ID and trace headers of a proxy that is not in `server.trusted_proxy_cidrs`. If no proxy, ingress or CDN is in front of BlogFlow, there is nothing to do. Behind a proxy that is not in the list, the site keeps working, but `request_id` in the access log no longer matches your proxy's log. With tracing on, BlogFlow's spans no longer join your proxy's traces, and BlogFlow records every request instead of following your proxy's sampling, so you can store and pay for more traces. **To keep them joined**, set up the proxy, and list it together with the upgrade, not before it ([steps](docs/deployment-guide.md#client-ip-resolution)). The Helm chart (#383), `examples/k8s/sidecar` (#387), the guide's Pattern 4 Compose example (#407) and `deploy/azure` (#429) do not read `site.yaml`, so they cannot list a proxy yet. BlogFlow logs `trusted proxies` at startup, and a WARN when a config reload changes the list, because the change needs a restart. With tracing on, the access log line now has `trace_id` and `span_id`. **Before a rollback**, follow the steps in [Repository URL rules](docs/deployment-guide.md#repository-url-rules). #323
* [CHANGE] Server: an RSS `<guid>` now has `isPermaLink="false"`. Its value does not change, and neither does the Atom `<id>`, so the upgrade does not make old posts look new. If a script reads your feed, take the address of a post from the link, not from the `<guid>` or `<id>`. #325
* [CHANGE] content: a post or page is now skipped when its `slug` is a single dot, or when it has no `slug` and its file is named `.md` or `..md`. v0.5.0 showed such a post in the post list and the feed, but its link never opened it. If you have one, give it another `slug`. v0.5.0 accepts that too, so you can do it first. If `site.homepage` is `page:.`, change it to the new slug at the same time, or the homepage shows the post list. After the upgrade, BlogFlow logs `skipping file` with `reason=slug` and the path of each such file. #325
* [ENHANCEMENT] Theme: pages need less CPU time, because BlogFlow now parses each page template when it starts and after each content reload, not for every request. The pages do not change. BlogFlow now also logs `page template failed to parse`, with the file name in `template`, when a page template has a syntax error or uses an unknown function. As before, the pages that use this template return an error 500, the rest of the site works, and the health checks do not notice. **After you upgrade or change your theme**, look for this message in the log. See [Template errors](docs/theme-development.md#template-errors). #313
* [ENHANCEMENT] Search: a search uses less memory while it runs, except when the posts on the result page are very short. It can then use slightly more. The results, their order and the page links do not change. #313

### Security

* [ENHANCEMENT] Config: the deployment guide now describes `BLOGFLOW_WEBHOOK_SECRET_FILE`, which reads the webhook secret from a file and so keeps it out of the process environment. It has worked since v0.2.0, but the guide said that only `BLOGFLOW_WEBHOOK_SECRET` works. If you set both, the file wins; remove the variable, or the secret stays in the environment. The Helm chart and `examples/k8s/webhook` still put the secret in the environment: their default image is 0.1.0, which ignores the file (#422). See [Webhook secret](docs/deployment-guide.md#webhook-secret). #327
* [BUGFIX] Server: BlogFlow now accepts `X-Request-Id`, `traceparent`, `tracestate` and `baggage` only from an address in `server.trusted_proxy_cidrs`. In v0.5.0, any visitor could choose the `request_id` in your access log and, with tracing on, attach BlogFlow's spans to a trace of their choice or keep their requests out of your traces. For all other requests, BlogFlow now creates the request ID itself and starts a new trace. **If you already list a proxy, the upgrade alone is not enough:** the proxy must remove or replace these four headers, or your visitors can still choose the values. [Client IP resolution](docs/deployment-guide.md#client-ip-resolution) has the settings for nginx, Caddy and Traefik, and a test. #323
* [BUGFIX] otel: trace spans no longer carry the visitor's IP address (`client.address`, `network.peer.address`, `network.peer.port`). v0.5.0 sent it to your trace backend, and a visitor could forge `client.address`. To find the address for a trace, look up its `trace_id` in the access log. [Visitor data in logs and traces](docs/deployment-guide.md#visitor-data-in-logs-and-traces) says what logs and spans still hold. #394
* [BUGFIX] Server: `/static/` no longer publishes hidden files. v0.5.0 served files under `static/` whose own name, or a parent directory's name, starts with `.`, such as `static/.env`, and showed them in directory listings. It also followed symbolic links to hidden files elsewhere in the same content or theme directory, so `static/logo.svg -> ../.env` published the `.env` file, and a link into `.git` published files from there. These requests now return the same 404 as a missing file. A `static:` homepage that is, or goes through, a link to a hidden file or directory is refused too, and the post list is shown instead. **If your site has ever had such a file or link, treat everything in it as disclosed: replace every secret, and if it held personal data, find out now whether you must report a data breach.** Upgrading or deleting the file is not enough, because copies can remain in the git history and in caches. Check your repositories before you upgrade, and purge the **whole** CDN cache when the rollout is finished ([steps](docs/deployment-guide.md#static-asset-rules)). #312
* [BUGFIX] overlayfs: BlogFlow no longer publishes a file because a symbolic link changed while it was being opened. v0.5.0 opened the file first and only then checked where the link led. Someone who can change your content or theme directory could use that moment to publish a file from outside it, such as a mounted secret. Links into `.git` did not need that moment. BlogFlow now checks the whole path first and uses only the file that it checked. **Before you upgrade, follow the steps in [Static asset rules](docs/deployment-guide.md#static-asset-rules).** They list every link in the history of a repository. If one ever led to a private file, to `.git`, to a directory that held either, such as `static/r -> ..`, or out of its own directory, treat all of that as disclosed: replace every secret in it, and if it held personal data, find out now whether you must report a data breach. Without such a link, you need not replace anything for this fix. #321
* [BUGFIX] overlayfs: BlogFlow now refuses some links that worked or were ignored before. Links that stay inside the theme, content or config directory still work if they are relative or start exactly with that directory's path. **Before you upgrade**, check the links in each of these directories, and replace those that the rules do not allow ([steps](docs/deployment-guide.md#static-asset-rules)). Under `static/`, such a link and every address below it return 404, even if a lower layer has the file. A post or page that is such a link is left out, with a `skipping file` warning. If a template, `site.yaml`, or the `templates`, posts or pages directory is one, BlogFlow does not start. It now needs permission to read and to enter every directory that it uses. Otherwise, `static/` files return 403, or the start can fail. #321
* [BUGFIX] Server: `/metrics` is no longer public by default. v0.5.0 served it on the main port, without a login, unless an ops port was set, and by default none is. Anyone who could reach the site could read how often each post, page and tag was viewed, request counts and response times by route (including the webhook path), search and overlay file system statistics, and Go runtime details. BlogFlow recorded no visitor IP addresses, search terms or credentials in it, but v0.5.0 copied any text that a client sent as the request method ([what was public](docs/deployment-guide.md#metrics-exposure-rules)). The path now returns a short 404 that is not traced or written to the access log. **To close it before you upgrade**, set `BLOGFLOW_SERVER_OPS_PORT` on v0.5.0 to a free port, and let only your scraper and your probes reach that port, because it has no authentication. This needs a restart, and v0.5.0 can delete its copy of your content if it cannot fetch the repository then. So first read "Upgrading from v0.5.0 or older" in [Metrics exposure rules](docs/deployment-guide.md#metrics-exposure-rules), which says what to check and save before a restart. Versions before v0.5.0 ignore that variable. The Helm chart and the `examples/k8s` manifests install version 0.1.0 unless you change the image, and that version always serves `/metrics` publicly. #310
* [ENHANCEMENT] otel: upgrade to OpenTelemetry v1.48 / contrib v0.73; trace spans never carry the request query string (url.query, url.full are dropped before export), per design 001 §7.3. Also from the bump: the Prometheus bridge now converts metric units to UCUM, and otelhttp client metrics no longer include `url.scheme` by default (it is opt-in). #361
* [BUGFIX] content: an encoded or escaped link or image destination can no longer get past the URL check; it is rewritten to `#blocked`. In earlier releases the **default** renderer published protocol-relative destinations written with encoded slashes (`&#47;&#47;host`, `&#057;&#057;host`, `&#x000000002F;&#x000000002F;host`) or backslash escapes (`\/\/host`, `/\/host`), in both `href` and `src`, and disguised schemes such as `ms-msdt&#58;x` and `ftp&#58;x`. An encoded `javascript:` was published only with `WithUnsafeHTML()`, which no shipped build enables. Each scan now logs `blocked link or image destinations` with the `path` and count for every affected file, and a `blocked_destinations` total on `content scan completed`; the destination itself is never logged. **After upgrading:** finish the rollout, purge the **whole** CDN cache, then fix the files named in the log ([steps](docs/deployment-guide.md#blocked-link-and-image-destinations)). #316 #405
* [BUGFIX] content: a link or image that followed a blocked `<scheme:…>` autolink in the same block was not checked at all, so a plain `//host` there was published. The sanitizer now rewrites those autolinks after the document walk instead of during it. #399
* [BUGFIX] content: the scanner opens each markdown file, reads the size from that handle and refuses an oversized one before any of its content is read. A file is refused when its body exceeds 10 MiB or the file exceeds 10 MiB + 64 KiB + 11 bytes (the front matter block plus its delimiters), so a post whose body is within the cap keeps publishing. Before the upgrade, each scan read up to 64 MiB of every oversized file; in review, scanning one sparse 5 GiB post peaked at about 180 MiB RSS (`/usr/bin/time -l`, outside a container), above the chart's default 128Mi limit, so the pod could be OOM-killed. The read is additionally bounded by `io.LimitReader` for filesystems whose metadata is not authoritative. The caps are per file and do not bound a scan: peak memory grows with the number of posts. #324
* [BUGFIX] Config: a git token, or a username, password or token in the repository URL, is no longer sent over an unencrypted connection. Earlier releases accepted an `http://` repository URL and sent the credential in cleartext. BlogFlow now refuses that combination before it connects, even with `sync.allow_insecure_repo`, and the error never shows the URL. **If you used an `http://` repository URL with a git token, or with a username, password or token in the URL, replace that credential, but only after the upgrade, when no older version is running.** v0.5.0 keeps sending the configured token to the URL that the checkout was cloned from, even after you change `sync.repo`. If the repository URL has ever changed, do not go back with `helm rollback` or `kubectl rollout undo` either: they can bring back the old URL, and v0.5.0 then sends the current token to it, even with an empty content volume. Follow the [upgrade and rollback steps](docs/deployment-guide.md#repository-url-rules). #322
* [BUGFIX] gitops: a pull no longer sends credentials saved in a checkout's `.git/config` over an unencrypted connection. If no other git credential was configured, a checkout cloned from `http://user:password@host/...` kept sending that password on every pull, even after it was removed from `sync.repo`. BlogFlow now fetches from the configured URL without the saved credentials and logs a warning. Where it can write `.git/config`, it also replaces a saved `http://` or `git://` URL with the configured one; if that is also `http://` or `git://`, it removes a credential saved in an `http://` URL instead. If the server needs a login, sync fails and the site keeps its current content until you use an `https://` URL with `BLOGFLOW_GIT_TOKEN`, or an `ssh://` URL with `BLOGFLOW_GIT_SSH_KEY`. #322
* [ENHANCEMENT] Server: the Content-Security-Policy no longer allows inline styles on pages that a theme renders. Pages with a Mermaid diagram are the exception, because Mermaid adds its styles in the browser. You can now choose where images, fonts and stylesheets may come from, with `BLOGFLOW_SERVER_CSP_IMG_SRC`, `BLOGFLOW_SERVER_CSP_FONT_SRC` and `BLOGFLOW_SERVER_CSP_STYLE_SRC`, or with `server.csp` in `site.yaml`. By default, images and fonts from any `https://` host stay allowed. To limit which hosts they load from, [narrow the lists](docs/theme-development.md#allowing-other-hosts) and restart BlogFlow. Prefer the variables: v0.5.0 and older do not start with `server.csp` in `site.yaml`. **Before a rollback**, follow the steps in [Repository URL rules](docs/deployment-guide.md#repository-url-rules), in their order: those versions do not start with that key, and they ignore the variables too. Images and fonts from any `https://` host can then load again, and stylesheets from other hosts and `data:` fonts that you allowed are blocked. BlogFlow now also sends `Cross-Origin-Opener-Policy` and `Cross-Origin-Resource-Policy`, and `upgrade-insecure-requests` on `https://` sites. #314
* [BUGFIX] Go: require Go 1.27.5 (`go 1.27.5` in go.mod) and `golang.org/x/net` v0.64.0. Clears the reachable standard-library and x/net vulnerabilities flagged by `govulncheck` (GO-2026-7037, GO-2026-7038 and friends, GO-2026-7051, GO-2026-7052). The builder image is re-pinned to `golang:1.27.5-bookworm` by digest. #358
* [BUGFIX] Config: `server.read_timeout`, `server.write_timeout` and `server.idle_timeout` now have a 1s minimum. `0` and negative values were already refused: without a read or write limit, a client that sends a request body or reads a response slowly can hold a connection open indefinitely. Sub-second values, accepted until now, are refused too. The error names the field, the value and the minimum, and the check covers `site.yaml` and the `BLOGFLOW_SERVER_*_TIMEOUT` variables. A number without a unit in `site.yaml`, such as a bare `0`, is still refused by the YAML parser, which names the line instead. Request headers keep their fixed 5s limit. There is no maximum (#411). #326
* [BUGFIX] Server: repeated requests for `/feed.xml` and `/sitemap.xml` can no longer keep the server busy with building the same document. v0.5.0 built it again for every request, from anyone, and a sitemap can hold up to 50,000 addresses. BlogFlow now builds each document once and keeps it in memory until the content or the configuration is reloaded. You do not need to do anything. #313
* [BUGFIX] Search: a very long `?q=` no longer causes much work or a very large page. v0.5.0 processed up to about 1 MB of query before it refused it, and repeated the whole query in the page: 100 KB of spaces gave a page of 207 KB. BlogFlow now removes the spaces around a query first and limits the work for the rest. If a query is too long, the page shows at most its first 64 characters. `search.max_query_length` counts as before, and every query that v0.5.0 accepted is still accepted. #313

## 0.5.1 / 2026-10-31

Security and maintenance release. Everyone running v0.5.0 should upgrade: it was built before the fixes below, including 13 reachable Go standard-library vulnerabilities and gRPC CVE-2026-84445.

### Security

* [BUGFIX] Go: require Go 1.27.3 (`go 1.27.3` in go.mod). Go 1.27.1 left 13 reachable standard-library vulnerabilities flagged by `govulncheck`, including HTTP/2 and HTTP/1 server crash, desync and memory/CPU exhaustion bugs in `net/http` (GO-2026-6603, -6605, -6609 to -6613, -6617), two `html/template` escaping bugs (GO-2026-6599, -6600), a `net/textproto` memory-limit bypass (GO-2026-6608), `crypto/tls` ECH validation (GO-2026-6607) and `crypto/x509` distrust of compromised intermediates (GO-2026-6809). CI, Publish and Release now read the Go version from go.mod, and the builder image is pinned to `golang:1.27.3-bookworm` by digest. #341
* [BUGFIX] Server: map the HTTP method metric label to a fixed set (non-standard methods become `OTHER`) and truncate methods in logs, so arbitrary request methods can no longer create unbounded Prometheus series. #309
* [BUGFIX] gitops: credentials embedded in the repo URL are passed to go-git as auth instead of in the URL, scrubbed from existing `.git/config` remotes, and redacted from errors, logs and trace spans (unparseable URLs are redacted entirely). #309
* [BUGFIX] overlayfs: never serve paths containing a `.git` component, so a content-repo symlink cannot publish `.git/config`. #309
* [BUGFIX] Server: client-IP resolution joins every `X-Forwarded-For` header line before walking right to left and only accepts values that parse as IP addresses, closing allowlist and rate-limit bypasses behind trusted proxies. #309
* [ENHANCEMENT] Webhook: separate per-client-IP budgets for failed (unauthenticated) and signature-verified deliveries, so junk requests behind a shared proxy can no longer rate-limit real deliveries; adds the `blogflow_webhook_requests_total{outcome}` metric. #309

### Changes

* [CHANGE] Metrics: `blogflow_http_requests_total` and the request-duration histogram now report non-standard HTTP methods as `method="OTHER"`. #309
* [CHANGE] Go: move to Go 1.27 (Go 1.27 in CI and the `golang:1.27-bookworm` build image), since raised to Go 1.27.3 by #341. #297 #308
* [ENHANCEMENT] CI: add a `govulncheck` job to pull-request CI, required before the Docker build. #341

### Dependencies

* [BUGFIX] Deps: bump `google.golang.org/grpc` to v1.84.0 to fix CVE-2026-84445 (HIGH, gRPC-Go DoS via malformed RPC requests), which failed the Publish workflow's Trivy image scan. #332
* [CHANGE] Deps: bump `github.com/go-git/go-git/v5` to 5.19.3, the OpenTelemetry group, the golang-x group, `prometheus/client_golang`, `prometheus/client_model`, `yuin/goldmark` to 1.8.6, and the distroless runtime image digest. #289 #290 #292 #293 #294 #296 #299 #302 #303 #304 #333 #334 #335 #336 #337
* [CHANGE] CI: bump `github/codeql-action` to 4.39.1 and pin `golangci-lint` to v2.14.0. #291 #295 #306 #307 #331 #340

## 0.5.0 / 2026-07-30

### BlogFlow

* [FEATURE] search: optional server-rendered full-text search (no JavaScript). Enable with `search.enabled: true`; adds `GET /search?q=&page=` with a Unicode-normalized tokenizer, a bounded in-memory inverted index (`max_docs`/`max_tokens`/`max_index_bytes` caps), deterministic weighted TF-IDF ranking, plain-text excerpts, accessible default-theme templates (`search.html` + `search-result`/`search-pagination` partials, conditional header search box), and `blogflow_search_*` metrics. Content and search publish atomically in one snapshot generation. #280
* [BUGFIX] overlayfs: guard negative-cache stores with an invalidation generation so concurrent layer invalidations cannot resurrect stale upper-layer misses. #272
* [ENHANCEMENT] overlayfs: shard the negative-cache LRU to reduce hot-path contention under parallel cache hits. #271
* [CHANGE] overlayfs: negative cache now uses true LRU eviction of the least-recently-used entry at capacity (previously admission-capped — stopped caching new misses once full). #245
* [BUGFIX] overlayfs: reject files exceeding the 64 MiB read limit before fully reading them (the `fs.ReadFileFS` fast-path previously read the whole file before the size check — latent OOM on the content trust boundary); covers template loading. #234

### Security

* [BUGFIX] Go: bump the Go toolchain to 1.26.5, fixing 12 reachable Go standard-library vulnerabilities that `govulncheck` flagged on 1.26.1 — including three `html/template` XSS issues (GO-2026-4865/4980/4982), a `crypto/x509` name-constraint auth bypass (GO-2026-4866), and TLS 1.3 KeyUpdate / HTTP/2 infinite-loop DoS (GO-2026-4870, GO-2026-4918). #279
* [ENHANCEMENT] Webhook: the IP allowlist (`allowed_ips`) matches CIDR ranges (`net.ParseCIDR` / `net.IPNet.Contains`), and `NewWebhookStrategy` requires an explicit `IPResolver` so the built-in X-Forwarded-For fallback is no longer used in production. #237
* [ENHANCEMENT] Webhook: additional security hardening — the HMAC signature is verified before event/branch filtering, IPv6-robust bare-IP allowlist matching (`net.IP.Equal` instead of exact-string comparison), and fail-closed client-IP resolution. #252
* [CHANGE] Webhook: branch-mismatch response changed from `200 OK` ("accepted (no action)") to `202 Accepted` with an `X-Blogflow-Branch-Skipped` header. External consumers checking for a 200 status code on branch-skip responses must be updated. #237
* [ENHANCEMENT] Config: oversized `site.yaml` is now read with a bounded reader (`io.LimitReader`), rejecting files over the 1 MB limit before parsing to prevent memory exhaustion. #250
* [ENHANCEMENT] Server: add `server.private_health` (env `BLOGFLOW_SERVER_PRIVATE_HEALTH`) to serve `/healthz`, `/readyz` and `/readyz/content` on the internal metrics/ops port only, removing them from the public listener — a guard returns a cheap 404 for those paths before tracing/logging runs, so they cannot be reached or flooded from the internet while orchestrator probes (which hit the container port directly) keep working. The Azure Container Apps deployment enables it and repoints the liveness/readiness/startup probes to the internal ops port (8081). The built-in `healthcheck` subcommand auto-targets the ops port when `private_health` is enabled. #283
* [ENHANCEMENT] Server: `/readyz` and `/readyz/content` are now also served on the metrics port when `server.metrics_port` is configured (previously only `/healthz` was). Operators of existing dual-port deployments gain readiness endpoints on the metrics port. #283

### Configuration

* [CHANGE] Config: `server.metrics_port` (`BLOGFLOW_SERVER_METRICS_PORT`) is renamed to `server.ops_port` (`BLOGFLOW_SERVER_OPS_PORT`) to reflect its dual role (metrics + health/readiness when `private_health` is set). `metrics_port` remains a backward-compatible alias that logs a deprecation warning at startup and is **scheduled for removal in v1.0.0**; setting both `ops_port` and `metrics_port` to different values is a validation error. The internal ops-listener API was renamed to match (`Server.StartOps`/`Server.OpsServer`, `opsServer` field — `internal` package, no external impact). #284 #286
* [ENHANCEMENT] config: BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS env var now overrides sync.webhook.allowed_ips (comma-separated). #249
* [CHANGE] Webhook: the IP allowlist is now configured via `allowed_ips` (`[]string`, CIDR-aware). The earlier `ip_allowlist: true` boolean that shipped in the embedded default config (`defaults/config/defaults.yaml`) was removed; with strict config parsing (`KnownFields(true)`), a `site.yaml` that still sets `ip_allowlist` will fail to load and must be migrated to `allowed_ips`. #237

### Testing

* [ENHANCEMENT] Add test coverage for gap-analysis items #217–#235: CSP headers on non-HTML responses, symlink-escape detection, IP allowlist (bare IP + CIDR), webhook secret-length bounds, environment-override validation, and overlay-FS behaviors. #237

### Dependencies

* [BUGFIX] Deps: bump `google.golang.org/grpc` from `v1.81.1` to `v1.83.0` to resolve `GHSA-hrxh-6v49-42gf` and unblock the Publish Trivy gate. #287

## 0.4.1 / 2026-05-18

### BlogFlow

* [BUGFIX] cmd/blogflow: `defer` the sync-strategy context cancel function so the context is always released on early-exit paths (silences gosec G118). #207

### Dependencies

* [BUGFIX] Deps: Upgrade `go-git/v5` to v5.19.0 and `go-billy/v5` to v5.9.0 — addresses CVE-2026-44973 (go-billy path traversal), CVE-2026-45022 (go-git object parsing), and CVE-2026-44740 (go-billy symlink loops). #206
* [CHANGE] Deps: Bump `github.com/go-git/go-git/v5` from 5.18.0 to 5.19.0. #205
* [CHANGE] Deps: Bump the golang-x group with 2 updates. #204
* [CHANGE] Deps: Bump `github.com/fsnotify/fsnotify` from 1.9.0 to 1.10.1. #203
* [CHANGE] Deps: Bump `github.com/alecthomas/chroma/v2` from 2.23.1 to 2.24.1. #202
* [CHANGE] Deps: Bump `actions/setup-go` from 5 to 6. #201
* [CHANGE] Deps: Bump `azure/login` from 2 to 3. #200
* [CHANGE] Deps: Bump `docker/metadata-action` from 5 to 6. #199
* [CHANGE] Deps: Bump `aquasecurity/trivy-action` from 0.35.0 to 0.36.0. #198

## 0.4.0 / 2026-04-26

### BlogFlow

* [FEATURE] Handlers: Content analytics — `blogflow_content_views_total{type, slug}` Prometheus counter for content popularity tracking. #186
* [FEATURE] Handlers: OTel span attributes (`content.type`, `content.slug`, `content.title`, `content.tags`) on all content-serving requests. #186

### Documentation

* [ENHANCEMENT] Docs: Content analytics section in deployment guide with PromQL examples and span attribute reference. #186

### Deploy

* [BUGFIX] Deploy: Stop app metrics going to Log Analytics via App Insights — removes OTel Collector sidecar, uses ACA managed OTel agent for traces only. #184
* [ENHANCEMENT] Deploy: Provision Azure Monitor workspace for future Prometheus metrics (Phase 2). #184
* [ENHANCEMENT] Deploy: Parameterize Log Analytics retention (`logRetentionDays`, default 30). #184
* [ENHANCEMENT] Deploy: Add custom domain and TLS certificate parameters to deploy workflow. #184
* [ENHANCEMENT] Deploy: Complete SETUP.md rewrite with Phase 1/2 architecture, rollback procedure, and verification steps. #184

### Dependencies

* [CHANGE] Deps: Bump github.com/yuin/goldmark from 1.7.17 to 1.8.2. #196
* [CHANGE] Deps: Bump the golang-x group with 2 updates. #195
* [CHANGE] Deps: Bump azure/setup-helm from 4 to 5. #194
* [CHANGE] Deps: Bump docker/setup-buildx-action from 3 to 4. #193
* [CHANGE] Deps: Bump docker/login-action from 3 to 4. #192
* [CHANGE] Deps: Bump docker/build-push-action from 6 to 7. #191
* [CHANGE] Deps: Bump actions/checkout from 4 to 6. #190
* [CHANGE] Deps: Bump distroless/static-debian12 base image digest. #189
* [BUGFIX] Deps: Resolve 6 open code scanning alerts and enable Dependabot. #188
* [BUGFIX] Deps: Bump grpc to v1.79.3 and circl to v1.6.3 (security). #160

## 0.3.0 / 2026-03-27

### BlogFlow

* [FEATURE] Server: OpenTelemetry core SDK with opt-in HTTP tracing via `OTEL_TRACES_EXPORTER` env var. #151
* [FEATURE] Server: OTel metrics bridge — dual-export existing Prometheus metrics via OTLP. #152
* [FEATURE] Server: Trace ID and span ID automatically injected into slog log records. #151
* [FEATURE] Content: OTel spans on content scanner with posts/pages/errors attributes. #154
* [FEATURE] GitOps: OTel spans on git clone/pull operations with sanitized repo URL. #154
* [FEATURE] Theme: OTel span on template rendering with template name attribute. #154
* [FEATURE] Config: OTel span on config reload with success/failure tracking. #154
* [FEATURE] OverlayFS: OTel spans on all ContextOverlayFS operations with layer Resolution attributes. #153
* [BUGFIX] Server: Theme and config now reload alongside content on sync events (was content-only). #156

### Documentation

* [ENHANCEMENT] Docs: OpenTelemetry observability guide with docker-compose/K8s examples and provider reference. #155
* [ENHANCEMENT] Docs: Health & Readiness Endpoints section with operator decision table and K8s probe examples. #150
* [ENHANCEMENT] Docs: Mermaid diagram style guide with 7 classDef color classes. #147
* [ENHANCEMENT] Docs: Applied consistent Mermaid theme to user-facing diagrams. #148

## 0.2.1 / 2026-03-26

### BlogFlow

* [FEATURE] Server: Separate metrics listener port (`server.metrics_port`) for network isolation. #146
* [BUGFIX] CI: Update `codeql-action` from v3 to v4 and make SARIF upload non-blocking. #138

### Helm Chart

* [ENHANCEMENT] Helm: Added `service.metricsPort` for dedicated Prometheus scrape target. #146

### Documentation

* [ENHANCEMENT] Docs: Rewritten README with comprehensive v0.2.0 feature coverage. #139
* [ENHANCEMENT] Docs: Added CONTRIBUTING.md with development workflow, testing, AI agents, RFL process. #140
* [ENHANCEMENT] Docs: GitHub Pages landing page at blogflow.io. #142 #143 #144
* [BUGFIX] Docs: Corrected changelog format attribution to Prometheus/Cortex ecosystem. #141

## 0.1.0 / 2026-03-23

### BlogFlow

* [FEATURE] OverlayFS: Overlay filesystem for layering user content over embedded defaults. #4
* [FEATURE] Config: YAML configuration system with environment variable overrides. #10
* [FEATURE] Config: Runtime configuration reloading with `Reload()` and `OnChange()`. #101
* [FEATURE] Content: Goldmark markdown renderer with front matter parser, GFM, and footnotes. #12
* [FEATURE] Content: Chroma syntax highlighting for fenced code blocks. #12 #67
* [FEATURE] Content: Content scanner with in-memory index. #15
* [FEATURE] Content: Rendered HTML cache with invalidation on content reload. #35 #94
* [FEATURE] Content: Atom/RSS feed and sitemap XML generators. #30
* [FEATURE] Theme: Theme engine with Go `html/template` rendering. #16
* [FEATURE] Theme: Embedded default assets (templates, static files). #11
* [FEATURE] Server: HTTP server with graceful shutdown. #17
* [FEATURE] Server: Wired component initialization in `cmd/blogflow/main.go`. #31
* [FEATURE] Server: HTTP caching headers for feeds and sitemap. #89
* [FEATURE] Server: Prometheus `/metrics` endpoint. #79
* [FEATURE] Server: Request-ID middleware with proxy-aware client IP detection. #86
* [FEATURE] Handlers: Content route handlers (posts, pages, index) with pagination. #29
* [FEATURE] Handlers: Tag-based browsing with paginated tag listings. #29
* [FEATURE] GitOps: Sync strategy selector (webhook, poll, sidecar). #39
* [FEATURE] GitOps: go-git clone and pull operations with authentication support. #50 #40
* [FEATURE] GitOps: fsnotify-based file watcher with recursive subdirectory support. #49
* [FEATURE] GitOps: HMAC-SHA256 webhook handler with configurable body-size limits. #58 #84
* [FEATURE] GitOps: Git-sync sidecar strategy for Kubernetes deployments. #87
* [FEATURE] Security: Content-Security-Policy headers.
* [FEATURE] Security: HSTS and Permissions-Policy headers. #77
* [FEATURE] Security: X-Content-Type-Options, X-Frame-Options, and Referrer-Policy headers.
* [FEATURE] CLI: Healthcheck subcommand for distroless containers. #76
* [FEATURE] CLI: Version injection via ldflags and `--version` flag.
* [ENHANCEMENT] Config: Structured logging in config loader and content scanner. #102
* [ENHANCEMENT] Content: Link/URL sanitization blocking dangerous URI schemes in Markdown.
* [ENHANCEMENT] Server: Panic recovery middleware with stack-trace logging.
* [ENHANCEMENT] Security: Rate limiting with LRU cache and TTL-based eviction. #100
* [ENHANCEMENT] Security: Proxy-aware client IP resolution. #86
* [ENHANCEMENT] Security: Webhook body-size limits via `MaxBytesReader`. #84
* [ENHANCEMENT] Docker: Distroless container image pinned by SHA256 digest. #74
* [ENHANCEMENT] Docker: Stripped binary debug symbols for smaller images. #98
* [ENHANCEMENT] Docker: Docker Compose for local development. #37
* [FEATURE] Docs: Comprehensive deployment guide. #93
* [FEATURE] Docs: Content authoring and theme development guides. #51
* [FEATURE] Docs: Container security guide. #38
* [FEATURE] Docs: Configuration system design document. #2
* [FEATURE] Docs: README with quick-start guide and sample content. #36

### Helm Chart

* [FEATURE] Helm: Production-ready chart with sidecar and webhook strategy support. #92
* [FEATURE] Helm: Kubernetes example manifests for sidecar and webhook modes. #91
* [ENHANCEMENT] Helm: K8s hardening — secret files, startupProbe, sizeLimit, PDB. #99

### CI/CD

* [FEATURE] CI: Lint, test, and build workflows.
* [FEATURE] CI: Docker image build with size-limit check.
* [FEATURE] CI: Container smoke test verifying all endpoints.
* [FEATURE] CI: Docker Compose end-to-end test suite.
* [FEATURE] CI: Trivy vulnerability scanning (medium+ severity gate). #80
* [FEATURE] CI: Publish workflow for container images on merge to main. #96
* [FEATURE] CI: Content deploy workflow (example). #59 #97
* [FEATURE] CI: Kubernetes manifest linting with kubeconform.
* [FEATURE] CI: Helm chart linting and test template.

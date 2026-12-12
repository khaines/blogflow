# Vendored Third-Party Assets — Tracking & Update Procedure

> **Status**: Active
> **Last Updated**: 2026-12-12
> **Related**: [#328](https://github.com/khaines/blogflow/issues/328), [embedded-default-assets.md](design/embedded-default-assets.md)

---

## 1 · What is vendored

BlogFlow ships a small amount of third-party JavaScript inside `defaults/` so the binary works with zero external resources and the default CSP (`script-src 'self'`) stays intact. Today there is exactly one such asset:

| Asset | Path | Upstream | License |
|-------|------|----------|---------|
| Mermaid (minified bundle) | `defaults/static/js/mermaid.min.js` | [mermaid-js/mermaid](https://github.com/mermaid-js/mermaid) | MIT |

Our own glue code (`defaults/static/js/mermaid-init.js`) is **not** vendored: it is first-party source, reviewed like any other code, and is out of scope for the manifest described here.

Vendored files are invisible to Dependabot (it does not track files copied into the tree, only `go.mod`, GitHub Actions and Dockerfiles), and Mermaid has shipped XSS advisory fixes in the past. The manifest below is how we keep the copy honest and notice when it drifts.

---

## 2 · The manifest

Each vendored bundle has a manifest next to it:

```
defaults/static/js/
├── mermaid.manifest.json   ← metadata: version, provenance, digests
├── mermaid.min.js          ← vendored bundle (covered by the manifest)
└── mermaid-init.js         ← first-party loader
```

`defaults/static/js/mermaid.manifest.json` records:

| Field | Meaning |
|-------|---------|
| `name` | Human-readable bundle name (`mermaid`). |
| `package` | npm package to query for the latest release (`mermaid`). |
| `version` | Upstream release the vendored bytes were taken from. |
| `source` | Exact provenance of the bytes (npm tarball path, plus the equivalent jsDelivr URL). |
| `upstream` | Project home page, for changelog and advisory lookups. |
| `license` | Upstream license identifier. |
| `updateProcedure` | This document. |
| `notes` | Reviewer-facing remarks, including the `securityLevel: "strict"` contract. |
| `files[]` | One entry per vendored file: relative `path`, lowercase hex `sha256`, and `size` in bytes. |

The manifest is inside the embedded defaults tree, so it is also reachable at `/static/js/mermaid.manifest.json`. It contains no secrets — the bundle's version is already readable in the JavaScript itself — and living beside the bundle means the integrity check can read the manifest and the bundle from the same filesystem layer.

Unknown JSON fields are rejected (`DisallowUnknownFields`), so a typo such as `"sha-256"` fails loudly instead of silently disabling the check.

---

## 3 · What CI checks

```mermaid
flowchart LR
    subgraph PR["Every pull request — .github/workflows/ci.yml"]
        T["go test ./...<br/>(Test job)"] --> M["internal/vendored +<br/>root package tests"]
        M --> I{"sha256/size match<br/>the manifest?"}
        I -- no --> F1["FAIL: integrity drift"]
        I -- yes --> V{"bundle version ==<br/>manifest version?"}
        V -- no --> F1
        V -- yes --> OK["pass"]
    end

    subgraph WC["Weekly + bundle-touching PRs — mermaid-vendor-check.yml"]
        G["go run ./tools/vendorcheck"] --> I2{"sha256/size match?"}
        I2 -- no --> F2["FAIL: integrity drift"]
        I2 -- yes --> N{"registry 'latest'<br/>newer than manifest?"}
        N -- yes --> W["::warning:: annotation<br/>run stays green"]
        N -- no --> OK2["pass"]
        N -- "registry unreachable" --> W2["::warning:: annotation"]
    end
```

### 3.1 Integrity — blocking

Two independent checks, both hard failures:

1. **`go test ./...`** (existing `Test` job, every PR). `internal/vendored` parses the manifest and recomputes the SHA-256 and byte count of every listed file; the root-package test does the same against `blogflow.Defaults`, i.e. the exact bytes compiled into the binary, and additionally asserts that the version literal inside `mermaid.min.js` equals `manifest.version`. `TestMermaidInitPinsStrictSecurityLevel` and `TestMermaidInitLoadsVendoredBundleOnly` pin the `securityLevel: "strict"` setting and the same-origin bundle URL in `mermaid-init.js`.
2. **`tools/vendorcheck`** (`mermaid-vendor-check.yml`). Same digest comparison, runnable standalone; exits non-zero on any mismatch.

Integrity is blocking because a mismatch is never legitimate: it means the tree and the manifest disagree, which is exactly the tampering or half-finished-upgrade case the manifest exists to catch. It costs no network access, so it cannot be flaky.

### 3.2 Staleness — non-blocking (warn)

`tools/vendorcheck` asks the npm registry for the `latest` dist-tag of `mermaid` and compares it with `manifest.version`. A newer release produces a GitHub Actions **warning annotation** and the job still passes; only `-strict` turns drift into an exit code (for local use or a deliberate gate).

This is a deliberate choice:

- **Failing on drift would block unrelated work.** The day upstream publishes a release, every pull request that happens to touch `defaults/static/js/**` — or every pull request, if the check were in the main `ci.yml` graph — would go red for a reason its author cannot be expected to fix.
- **An upgrade is a judgement call, not a mechanical bump.** Mermaid majors have renamed APIs and config options before, and the bundle is security-relevant: an upgrade needs a read of the changelog and advisories plus a re-check that `securityLevel: "strict"` is still honoured. That is a scheduled maintenance task, not a side effect of an unrelated PR.
- **The signal still has to be visible.** The annotation appears on the workflow run and on the pull request's checks, and the workflow runs weekly, so drift cannot be forgotten silently.

A registry outage is also a warning, never a failure: an unreachable registry is noise, not evidence of staleness.

### 3.3 Where the steps live, and why there is no new `ci.yml` job

`mermaid-vendor-check.yml` is a **separate workflow** rather than a job in `ci.yml`:

- `ci.yml` has a `needs:` graph (`docker` needs `lint, test, govulncheck, helm-lint, k8s-lint`; `e2e` needs `docker`). Adding a network-dependent, warn-only job to that graph would either make the Docker build wait on it or leave it as a dangling non-gating job — neither is worth it.
- The blocking half of this work (integrity) already rides on `go test ./...`, so the `Test` job covers it without any `ci.yml` edit at all.
- Keeping it in its own file avoids conflicts with concurrent work on `ci.yml`.

The aggregate `docker`/`e2e` path therefore does **not** depend on the staleness check, by design.

---

## 4 · Update procedure

### 4.1 Bump the bundle

```bash
# 1. Pick the target release (check the changelog and any security advisories first).
VERSION=11.17.2

# 2. Download the published npm tarball and extract the minified bundle.
curl -fsSL -o "/tmp/mermaid-${VERSION}.tgz" \
  "https://registry.npmjs.org/mermaid/-/mermaid-${VERSION}.tgz"
tar -xzf "/tmp/mermaid-${VERSION}.tgz" -C /tmp package/dist/mermaid.min.js

# 3. Drop it in place.
cp /tmp/package/dist/mermaid.min.js defaults/static/js/mermaid.min.js

# 4. Record the new digest and size.
sha256sum defaults/static/js/mermaid.min.js   # macOS: shasum -a 256
wc -c < defaults/static/js/mermaid.min.js
```

Then edit `defaults/static/js/mermaid.manifest.json`: set `version`, the `files[0].sha256`, `files[0].size`, and the `source` string (both the tarball URL and any CDN URL mentioned there must name the new version).

Copying the tarball's `dist/mermaid.min.js` byte-for-byte is what makes `source` verifiable: the vendored file is upstream's build output, never a re-minified or hand-edited variant.

### 4.2 Verify

```bash
go test -count=1 ./...                       # integrity + securityLevel + version cross-check
go run ./tools/vendorcheck                   # integrity + drift report against the registry
go run ./tools/vendorcheck -strict           # non-zero while drift remains
```

Expect, after a successful bump to the newest release:

```
defaults/static/js/mermaid.manifest.json: 1/1 file(s) match mermaid
mermaid 11.17.2 is up to date (registry https://registry.npmjs.org reports 11.17.2)
```

### 4.3 Check the security settings still hold

The manifest tracks the bundle; it cannot prove the bundle still behaves. Before merging an upgrade, confirm:

1. `defaults/static/js/mermaid-init.js` still sets `securityLevel: "strict"` — if upstream renamed or removed the option, the loader must be updated and this document revisited (`TestMermaidInitPinsStrictSecurityLevel` will fail if the value changes, but not if the option is silently ignored).
2. `TestVendoredMermaidMatchesManifest` can still read a version literal from the bundle (`{version:"x.y.z"}`). A changed minifier shape fails the test; update `mermaidVersionRE` in `internal/vendored/mermaid.go` if the new bundle legitimately expresses it differently.
3. Nothing else in the bundle changed the runtime posture the default CSP assumes: no inline `eval`-style loading from a remote origin, no new `<script>` injection from diagram text.

### 4.4 Adding another vendored asset

Create `defaults/static/js/<asset>.manifest.json` with the same schema (`package` must be a valid npm name — scoped names are supported), add the files, and run `go run ./tools/vendorcheck -manifest defaults/static/js/<asset>.manifest.json`. The tool is generic over the manifest; only `ExtractMermaidVersion` and the Mermaid-specific tests are bundle-specific. Add a `<asset>.manifest.json` entry to the test table in `mermaid_manifest_test.go` (or a sibling test) so `go test ./...` covers it.

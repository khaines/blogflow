# 03 — Coding Conventions Checklist

> **Priority**: Universal — applies to every PR, whatever the language
> **Applies to**: `*.go`, `*.html`, `*.css`, `defaults/**`, and any other source file.
> **Grounded in**: `CLAUDE.md`, `.golangci.yml`, the existing `internal/` packages

## How to apply

This is the baseline every PR is measured against. It is deliberately incremental: a PR is
not required to clean up pre-existing violations, only to avoid adding new ones and to leave
touched code no worse than it found it.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| CC-01 | The change is minimal and scoped | Diff touches only what the issue needs; no drive-by reformatting of untouched files, no unrelated renames | `git diff --stat` |
| CC-02 | Naming is consistent with the codebase | `camelCase` locals, `PascalCase` exported, no stutter (`gitops.Puller`, not `gitops.GitOpsPuller`), initialisms are all-caps (`IP`, `HTTP`, `URL`, `ID`) | Diff |
| CC-03 | Comments explain why, not what | Non-obvious decisions carry a `//` or `//` block giving the reason; security-relevant code names the threat it defends against | e.g. the `F2` / `F3` comments in `internal/gitops/webhook.go` |
| CC-04 | No dead code or commented-out blocks | Unused helpers are deleted or explicitly deprecated with a reason; nothing is left commented out "for later" | `grep -n "//.*func"` on the diff |
| CC-05 | No magic numbers | Repeated limits are named constants with a unit in the name (`defaultMaxPayloadSize`, `maxEchoedRefLen`, `maxFrontMatterSize`) | Diff |
| CC-06 | No new global mutable state | Package-level `var` is limited to registered collectors, sentinel errors, and compile-time tables | `grep -n "^var "` in changed packages |
| CC-07 | Errors are handled, never discarded silently | `errcheck` passes; a deliberate ignore is `_ =` with an adjacent comment explaining why it is safe | `.golangci.yml` (`errcheck`), `_, _ = fmt.Fprint(...)` sites |
| CC-08 | Formatting is machine-owned | `gofumpt -extra` output; no manual alignment that a formatter would undo | `make fmt` / `gofumpt -l .` |
| CC-09 | Lint is clean, not suppressed | `golangci-lint run ./...` passes with no new `//nolint`; an added `//nolint` names the linter and the reason on the same line | `.golangci.yml` linters: `errcheck, govet, staticcheck, gosec, revive, misspell, exhaustive` |
| CC-10 | User-facing strings are lowercase and terse | HTTP error bodies and log messages are short, lowercase, and contain no secrets or internal paths | `http.Error(rw, "invalid signature", ...)` |
| CC-11 | Template output is escaped by construction | `html/template` is used, never `text/template` for HTML; `template.HTML`/`template.URL` is only produced by the renderer, never from front matter verbatim | `internal/theme/theme.go`, `internal/content/renderer.go` |
| CC-12 | Comments and identifiers are ASCII prose | No emojis in source, comments, log messages or commit messages; diagrams and badges live in Markdown only | Diff |
| CC-13 | Ownership of behaviour is not duplicated | A rule implemented once (rate-limit window, signature check, sanitizer) is not re-implemented in a second package | `grep` for the behaviour in `internal/` |
| CC-14 | Commits describe the change | Conventional-commit subject (`fix:`, `feat:`, `docs:`, `chore:`, `ci:`), one concern per commit, issue number in the PR body | `git log --oneline origin/main..HEAD` |

## Severity guidance

| Situation | Severity |
|---|---|
| Discarded error on a write/close path that can lose data | High |
| New `//nolint` without a reason | Medium |
| Stray formatter change mixed into a functional commit | Low |
| Comment describing the old behaviour | Low |

## Related

- [03a-go-coding-standards.md](./03a-go-coding-standards.md) — language-specific rules
- [11-documentation-support-checklist.md](./11-documentation-support-checklist.md) — prose and docs
- [markdown-style-guide-checklist.md](./markdown-style-guide-checklist.md) — Markdown formatting

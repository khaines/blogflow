# 11 — Documentation & Support Checklist

> **Priority**: Supplementary — non-blocking unless the docs become factually wrong
> **Applies to**: any `**/*.md` change, and any code change that alters documented behaviour.
> **Grounded in**: `README.md`, `docs/`, `docs/engineering/design/README.md`,
> `CHANGELOG.md`, `.github/skills/update-changelog/SKILL.md`

## How to apply

Documentation is part of the contract. A PR that changes behaviour, config keys, endpoints or
deployment steps without updating the doc that describes them leaves the repository lying. The
checklist distinguishes **must-fix** (a false statement) from **nice-to-have** (a missing
paragraph).

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| DOC-01 | Behaviour changes update their docs | Every config key, env var, endpoint, or default the PR changes is reflected in the doc that documents it | `grep` the key name across `docs/`, `README.md`, `examples/` |
| DOC-02 | New config is documented in both forms | YAML key and `BLOGFLOW_*` env override (where one exists) appear together, with type, default and range | `docs/config/`, `defaults/config/defaults.yaml` |
| DOC-03 | Stale statements are corrected, not duplicated | The old claim is fixed in place; no contradictory second paragraph is added | Diff |
| DOC-04 | Examples are runnable | Code blocks contain complete, current commands/paths; no placeholder that does not exist in the repo | Diff |
| DOC-05 | Relative links resolve | Every added link points at a path that exists in the tree; no links to removed files | Link check on the diff |
| DOC-06 | Design docs follow the template | New or changed design docs use `000-template.md` §1–§10, kebab-case filename, `Issue:` header, `Status`, `Last Updated` | `docs/engineering/design/README.md` |
| DOC-07 | Design docs describe the code as it is | Claims are grounded in current implementation with file paths; unmerged behaviour is marked as planned, not described as current | Design doc §10 references |
| DOC-08 | Checklist/skill references resolve | Any referenced checklist ID or filename exists under `docs/engineering/checklists/` and is listed in `.github/skills/review-pr/checklist-map.md` | Both files |
| DOC-09 | CHANGELOG entry matches the convention | User-visible change gets a `* [TAG] Component: description. #NNN` bullet under `main / unreleased`; docs-only PRs conventionally add none | `CHANGELOG.md`, `.github/skills/update-changelog/SKILL.md` |
| DOC-10 | Terminology is stable | Uses the project's words: content repo, theme, overlay FS, sync strategy (watch/webhook/sidecar/poll), reload — not synonyms | Diff |
| DOC-11 | Operator instructions stay complete | A change that adds a required setting, volume, or permission updates the deployment guide and the Helm/Azure docs | `docs/deployment-guide.md`, `deploy/` |
| DOC-12 | PR description matches the diff | The PR body summarises what changed, why, and how it was verified; no stale template text | PR body |
| DOC-13 | Diagrams are current | A Mermaid diagram in touched docs still matches the flow it describes | Diff |

## Severity guidance

| Situation | Severity |
|---|---|
| Documented behaviour contradicts the code the PR ships | High |
| New required config/deployment step undocumented | Medium |
| Broken relative link or renamed file not updated | Medium |
| Style/wording improvement opportunity | Low |

## Related

- [markdown-style-guide-checklist.md](./markdown-style-guide-checklist.md)
- [01-architecture-checklist.md](./01-architecture-checklist.md) — design doc requirement

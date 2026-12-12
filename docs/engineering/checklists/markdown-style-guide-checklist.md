# Markdown Style Guide Checklist

> **Priority**: Supplementary — non-blocking except for broken structure or broken links
> **Applies to**: every `**/*.md` file in the repository.
> **Grounded in**: `docs/engineering/design/*.md`, `docs/deployment-guide.md`,
> `README.md`, `CLAUDE.md` (Mermaid requirement)

## How to apply

BlogFlow's Markdown is read on GitHub and, for the site docs, rendered by the engine itself.
Keep files structurally sound (heading hierarchy, fences, links) and consistent with the
existing docs. Style nits are **Low**; a broken fence, heading hierarchy or link is a real
finding because it breaks rendering.

## Items

| ID | Item | Pass criteria | Evidence to look for |
|----|------|---------------|----------------------|
| MD-01 | One `#` H1 per file, at the top | The first heading is the only H1 and names the document | Diff |
| MD-02 | Heading levels do not skip | `#` → `##` → `###`; no `#` → `###` | Diff |
| MD-03 | Lists are consistent within a block | `-` for unordered lists throughout a file; ordered lists `1.`; continuation lines indented to content, not to the marker | Diff |
| MD-04 | Fenced code blocks declare a language | ` ```go `, ` ```yaml `, ` ```bash `, ` ```json `, etc.; a bare fence is only acceptable for output/plain text | Diff |
| MD-05 | Fences are balanced | Every opening fence has a closing fence; no unclosed block swallowing the rest of the file | Diff |
| MD-06 | Tables are well formed | Header row, separator row, consistent column count; pipes escaped inside cells; no very wide free-text cells | Diff |
| MD-07 | Relative links resolve | Links to other repo files use repo-relative paths that exist; anchors match the heading text | Link check |
| MD-08 | Absolute repo links are stable | GitHub issue/PR links use `https://github.com/khaines/blogflow/issues/NNN` (design docs use a `[#NNN](https://github.com/khaines/blogflow/issues/NNN)` header link) | `docs/engineering/design/README.md` conventions |
| MD-09 | Diagrams are Mermaid fenced blocks | ` ```mermaid ` for every diagram (no images of diagrams); diagram syntax valid, node labels quoted when they contain punctuation | `CLAUDE.md`, all design docs |
| MD-10 | Mermaid is readable | Node ids are short and stable, subgraphs named, edge labels short; a diagram with > ~20 nodes is split | Diff |
| MD-11 | No trailing whitespace outside the documented exceptions | No trailing spaces at line ends, except the two-space hard breaks used in a design-doc header block and inside table rows; prose separates lines with a blank line instead | Diff |
| MD-12 | Line-per-sentence preference | Docs wrap at sentence or clause boundaries rather than one huge line; consistent within the file | Diff |
| MD-13 | Prose is ASCII | No emojis (other than the deliberate ✅/❌/⚠️ marks already used in tables) in headings or body text; no smart quotes | Diff |
| MD-14 | Terminology and capitalisation match the repo | "BlogFlow", "overlay FS", "sync strategy", `site.yaml`, `BLOGFLOW_*` in backticks | Diff |
| MD-15 | Code and identifiers are in backticks | Inline code for paths, keys, env vars, function names, commands | Diff |
| MD-16 | Front matter is valid when present | YAML front matter delimited by `---`, required keys present (`title`, `slug`, `date`), parses without error | `docs/**`, `examples/**` content files |
| MD-17 | File names are kebab-case | `webhook-handler.md`, not `WebhookHandler.md` or `webhook_handler.md` | `docs/engineering/design/README.md` naming rules |
| MD-18 | Documents end with a newline | File ends with exactly one trailing newline, no blank pages at the end | Diff |

## Severity guidance

| Situation | Severity |
|---|---|
| Unbalanced code fence or broken heading hierarchy (renders wrong) | Medium |
| Broken relative link or dead anchor | Medium |
| Invalid Mermaid syntax (diagram does not render) | Medium |
| Inconsistent list marker, missing language on a fence | Low |
| Trailing whitespace, wording preference | Low |

## Related

- [11-documentation-support-checklist.md](./11-documentation-support-checklist.md)
- Design doc conventions: [`../design/README.md`](../design/README.md)

# Implement Work Item — Component-to-Agent Mapping

This file maps `component:*` issue labels to the specialist agent personas responsible for implementation. The `implement-work-item` skill consults this map to determine which agent writes the code, what language to use, and which topics to load.

---

## How It Works

1. Read the issue's `component:*` label.
2. Match against the **Component → Agent** table below.
3. Open the homes of the listed topics (see the [topic map](../review-pr/checklist-map.md#where-each-topics-rules-live)).
4. If no `component:*` label matches, use the **Fallback Rules** at the bottom.

---

## Component → Agent Mapping

### Core Server

| Component Label | Primary Agent | Secondary Agent | Language | Topics |
|-----------------|---------------|-----------------|----------|------------|
| `component:server` | `cloud-native-systems-engineer` | — | Go | 03, 04, 05, 07, 09 |
| `component:config` | `cloud-native-systems-engineer` | — | Go | 03, 04, 05 |
| `component:cli` | `cloud-native-systems-engineer` | — | Go | 03, 04 |
| `component:cache` | `cloud-native-systems-engineer` | — | Go | 03, 04, 05, 08 |

### Content Pipeline & Rendering

| Component Label | Primary Agent | Secondary Agent | Language | Topics |
|-----------------|---------------|-----------------|----------|------------|
| `component:content-pipeline` | `cloud-native-systems-engineer` | — | Go | 03, 04, 05 |
| `component:theme-engine` | `cloud-native-systems-engineer` | `cloud-native-front-end-engineer` | Go | 03, 04, 05 |
| `component:default-theme` | `cloud-native-front-end-engineer` | `cloud-native-systems-engineer` | Go + HTML/CSS | 03, 04 |
| `component:feed` | `cloud-native-systems-engineer` | — | Go | 03, 04, 05 |
| `component:sitemap` | `cloud-native-systems-engineer` | — | Go | 03, 04 |

### Storage & Sync

| Component Label | Primary Agent | Secondary Agent | Language | Topics |
|-----------------|---------------|-----------------|----------|------------|
| `component:overlay-fs` | `cloud-native-systems-engineer` | `cloud-native-distributed-systems-architect` | Go | 03, 04, 05, 08 |
| `component:git-sync` | `cloud-native-systems-engineer` | `cloud-native-security-sme` | Go | 03, 04, 05, 07, 09 |
| `component:git-auth` | `cloud-native-systems-engineer` | `cloud-native-security-sme` | Go | 03, 04, 05, 07, 09 |
| `component:file-watcher` | `cloud-native-systems-engineer` | — | Go | 03, 04, 05 |

### Integrations & Webhooks

| Component Label | Primary Agent | Secondary Agent | Language | Topics |
|-----------------|---------------|-----------------|----------|------------|
| `component:webhook` | `cloud-native-systems-engineer` | `cloud-native-security-sme` | Go | 03, 04, 05, 07, 09 |

### Infrastructure & Cross-Cutting

| Label | Primary Agent | Secondary Agent | Language | Topics |
|-------|---------------|-----------------|----------|------------|
| `type:infra` | `cloud-native-site-reliability-engineer` | `cloud-native-distributed-systems-architect` | Go + YAML | 03, 10, 13 |
| `type:docs` | `technical-writer` | — | Markdown | 11 |

---

## Topic Reference

Topic numbers refer to the [topic map](../review-pr/checklist-map.md#where-each-topics-rules-live): a number names a topic, and the map names the document that holds its rules.

---

## Fallback Rules

When the issue's `component:*` label does not match any entry above:

1. **Infer from design doc file patterns**: Match the design doc's API surface section within §2 and the referenced file paths against the review-pr `agent-map.md` patterns.
2. **Infer from issue type**:
   - `type:bug` on a Go component → `cloud-native-systems-engineer`
   - `type:bug` on a theme/template component → `cloud-native-front-end-engineer`
   - `type:spike` → `cloud-native-distributed-systems-architect` (architecture exploration)
   - `type:adr` → `cloud-native-distributed-systems-architect`
3. **Last resort**: Ask the user which agent persona to use.

---

## Secondary Agent Rules

Secondary agents are dispatched when the implementation touches their domain:

- **Security SME** (`cloud-native-security-sme`): Always involved when the component handles auth, secrets, git credentials, or webhook signatures. Reviews security-sensitive code after the primary agent implements it.
- **Distributed Systems Architect** (`cloud-native-distributed-systems-architect`): Involved when changes affect the overlay filesystem, content integrity boundaries, or introduce new architectural patterns.
- **Front-end Engineer** (`cloud-native-front-end-engineer`): Involved when changes affect HTML templates, CSS, or theme rendering. The primary agent handles Go logic; the front-end agent handles template and styling concerns.

Secondary agents participate in implementation only when the issue explicitly requires their domain. Otherwise, they participate during the Phase 8 review-fix-test loop via the review-pr agent-map.

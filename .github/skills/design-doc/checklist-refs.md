# Design Document — Section Cross-References

This file maps each section of the design document template
(`docs/engineering/design/000-template.md`) to the review topics it draws on. The rules of
a topic live in one place, named by [Where Each Topic's Rules Live](../review-pr/checklist-map.md#where-each-topics-rules-live):
this file names the topic, the map names the home. Reference the home; a restated value goes
stale.

## Section-to-Topic Mapping

| Section | Title | Topics | What the section must settle |
|---|---|---|---|
| §1 | Overview | — | The component, its role, and why it exists; populated from the issue |
| §2 | Logical Architecture | 01, 02 | Boundaries, order of operations, and what each part does not own |
| §2.4 | Data Model / Schema | 02 | The state the component holds, and where each setting's home is |
| §2.5 | API Surface | 02, 03 | The contract a caller sees: answers, meanings, and what they do not promise |
| §3 | Functional Test Scenarios | 04 | Scenarios, and honest coverage: "covered" only with a test that fails when the behaviour is removed |
| §4 | Performance | 08 | Load, bounds, and which numbers are measured rather than assumed |
| §5 | Security | 05, 07 | Authentication on both sides of a boundary, data classification, input bounds |
| §6 | Threat Model | 05 | Trust boundaries, and residual risks with the issue that carries each |
| §7.1 | Logging Strategy | 09 | What is logged, what is deliberately not, and how volume is bounded |
| §7.2 | Metrics & Dashboards | 09 | The signal that tells an operator the component works, and what "ok" does not mean |
| §7.3 | Distributed Tracing | 09 | What a span covers; never a correlation the code does not create |
| §7.4 | Alerting Rules | 09 | Whether a rule ships, and what a correct query would need if none does |
| §8.1 | Rollout Strategy | 10 | Settings applied at startup, and the mechanism that makes the outcome observable |
| §8.5 | Launch Checklist | 01, 05, 10 | Checks an operator can perform, each with what it proves |
| §9 | Open Questions & Decisions | — | Each decision with its reason, and each open question with its issue |
| §10 | References | — | The homes this document relies on |

## When a Section Has No Home

Some sections have no rule document because the rule does not exist yet. Write the
section, state the guarantee, and mark the gap with the issue that carries the work. Do
not invent a rule that no code enforces: a reviewer will certify it.

## Loading Instructions

1. Take the topics from the table above for the section being written.
2. Open each topic's home in the [topic map](../review-pr/checklist-map.md#where-each-topics-rules-live) and read only the part that governs this component.
3. Cite the home and the heading where a reader needs the detail; link, do not copy.

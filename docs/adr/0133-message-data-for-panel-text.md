# 0133. Message data for panel text

- Status: Accepted.
- Date: 2026-12-06

## Context

Activity, Overview, the audit log and incident evidence read the same persisted change summary. Dockwell and its CLI often generate those summaries. The panel has recognized older English templates to translate them, but the match can depend on an app or domain being in a list the reader has open. The audit in #1073 found English operation names inside otherwise Chinese pages.

The CLI, integrations, alert channels and older panels already read strings. Catalog entries have had optional translations by language tag since [ADR 0083](0083-a-stores-own-logos-and-words-and-stores-one-click-away.md).

## Decision

- Keep the existing summary string. A producer that generates a summary can also set `ChangeSummary`, with a stable `ChangeSummaryKind` and named parts that carry the original values. Full changes, lists and incident evidence include that data. Clients that generate a summary may send the same optional message with their request.
- Keep the message with the plan in the transaction that stores the summary. The message describes the plan for display and does not affect its fingerprint, application or approval. Readers who receive a redacted summary receive no message parts.
- Interpret known kinds in the panel through Lingui. A message with an unknown kind or missing required parts displays its original summary. Earlier records keep the panel's existing summary handling. A caller who supplies their own summary need only send the string.
- Local access tokens use the recorded shell account's host and the token's scope to word the generated name. The audit log's stored records and exports retain their original values.
- Alerts use the existing condition and facts for the alert title. The rule's condition serves as its title's message ID. A built-in rule is identified by who created its first revision. The alert retains the ID and threshold used when it opened. A check timeout carries a duration alongside its explanation. The extra fields are for panel display and stay outside channel messages and webhook facts.
- Catalog entries use `translations.<language tag>.summary` for a localized summary such as `translations.zh-CN.summary`. The install sheet resolves it the same way as the list and entry page. Generated input labels can carry a `labelKey` and, where a source names a port, its `labelSubject`. The original label remains the fallback. Older built-in snapshots supply the standard port label key when read.

## Consequences

Adding a generated summary takes a new kind when the sentence has new semantics, named parts at the producer, and a translation in each supported panel language. An older client can continue reading the persisted summary, and older records need no migration. Catalog publishers can add localized summaries independently of the panel's message catalog.

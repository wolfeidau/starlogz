# Deterministic project audit

> Status: Current contract
> Last reviewed: 2026-12-20
> Authority: Behavioral, compatibility, and security contract; current code and tests provide implementation evidence.

Starlogz provides deterministic project hygiene signals through MCP
`insight_audit` (scope `insights:read`) and Connect `UIService/GetProjectAudit`
(session-authenticated). Both read from one repeatable-read, read-only
PostgreSQL snapshot so summary totals and bounded finding sections stay
consistent.

## Inputs and bounds

| Parameter | Default | Bounds | Purpose |
|---|---:|---|---|
| `project` | required | non-empty | Project slug in caller's personal org |
| `stale_days` | `90` | `1..3650` | Age threshold against `verified_at` for active non-plan insights |
| `active_plan_days` | `14` | `1..365` | Age threshold against `updated_at` for active `plan` insights |
| `oversized_chars` | `1500` | `200..50000` | Character threshold (`char_length(content)`) for active non-artifact insights (`category NOT IN ('plan', 'analysis')`) |
| `old_keyless_days` | `30` | `1..3650` | Age threshold against `updated_at` for active keyless insights |
| `limit` | `20` | `1..100` | Maximum items returned per finding section |

Out-of-range overrides fail before querying the store (tool error in MCP,
`InvalidArgument` in Connect).

## Response structure

Responses return compact insight references (`id`, optional `key`, optional
`title`, `category`, `status`, `updated_at`, `verified_at`) and never include
full `content`. Every bounded section reports its exact pre-limit `total` and a
`truncated` boolean.

- `summary`: project counts across non-deleted insights (`active_count`,
  `archived_count`, `superseded_count`, `keyed_count`, `unkeyed_count`) and
  exact totals for each finding section.
- `unresolved_links`: non-deleted insights with a `[[insight:key]]` link whose
  target key has no non-deleted row in the project (`reason = missing_target`),
  plus `superseded` insights whose `superseded_by` key is missing
  (`missing_superseding_key`) or points to a non-`active` row
  (`inactive_superseding_key`). Ordered by `updated_at DESC, id DESC, target_key
  COLLATE "C" ASC, reason ASC`.
- `stale_insights`: `active` insights with `category <> 'plan'` and
  `verified_at < now() - stale_days`, ordered by `verified_at ASC, id ASC`, with
  `age_days`.
- `aging_active_plans`: `active` insights with `category = 'plan'` and
  `updated_at < now() - active_plan_days`, ordered by `updated_at ASC, id ASC`,
  with `age_days`.
- `tag_hygiene` (Connect returns these as flat `project_slug_tag_insights` and
  `singleton_tags` fields):
  - `project_slug_tag`: `active` insights carrying a tag equal to the project
    slug (case-insensitive), ordered by `updated_at DESC, id DESC`.
  - `singleton_tags`: tags appearing on exactly one `active` insight, ordered by
    `tag COLLATE "C" ASC`, each paired with its single insight reference.
- `oversized_notes`: `active` insights with `category NOT IN ('plan',
  'analysis')` and `char_length(content) > oversized_chars`, ordered by
  `char_length(content) DESC, id ASC`, with `char_length`.
- `old_keyless_insights`: `active` insights with `key IS NULL` and
  `updated_at < now() - old_keyless_days`, ordered by `updated_at ASC, id ASC`,
  with `age_days`.

## Security, privacy, and telemetry

- Queries resolve the caller's personal org and exact project first; missing and
  inaccessible projects share not-found behavior.
- Insight keys, titles, content, tags, and link targets never appear in logs or
  wide events.
- Successful MCP `insight_audit` calls emit `mcp.tool_call.completed` with
  `tool=insight_audit` and a bounded `result_count_bucket` based on total
  findings returned across all sections; see [Wide event contract](events.md).

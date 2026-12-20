# Knowledge index, search uplift, and deterministic audit

> Status: Accepted (in progress)
> Last reviewed: 2026-12-20
> Authority: Accepted design in progress; Slices 1-2 (schema, store, MCP/Connect APIs) are implemented and reflected in current contracts ([search.md](search.md), [pagination.md](pagination.md), [insight_revisions.md](insight_revisions.md), [insight_links.md](insight_links.md), [dashboard.md](dashboard.md)), while Slice 3 remains pending.

## Problem

Starlogz currently models every insight as one flat, live-or-deleted record in a chronological stream. That works for a small set of short notes, but three structural gaps appear as a project grows and starts holding plans and deep analyses off-repo:

1. Plans and deep analyses cannot be separated from short operational pitfalls. There is no lifecycle state beyond soft deletion, no optional title separate from body text, and no `category` or `status` filtering on list or search.
2. Search quality is weak for interactive and keyed lookup. `search_vector` indexes only `content` and `tags` (omitting `key`), applies no field weighting or length normalization, and UI search is hardcoded to `plainto_tsquery` without prefix matching or match snippets.
3. Maintenance has no deterministic signals. Pruning stale records, unresolved links, aging plans, oversized notes, and tag drift requires asking an agent to scan the project blindly.

## Goals

- Support plans and analyses alongside short insights without polluting default recall or duplicating tables, auth, revisions, or links.
- Fix full-text search ranking and interactive lookup using pure PostgreSQL (no extra extensions required).
- Provide a bounded, deterministic `insight_audit` report for both MCP agents and the dashboard.
- Preserve backward compatibility for existing MCP clients, Connect clients, and in-flight pagination cursors.

## Non-goals (deferred)

- Optional repository path anchors (`paths text[]`) and path-triggered recall (deferred to a follow-up slice).
- Embedding-based semantic/hybrid search or background LLM consolidation workers.
- Dashboard UI layout redesign and write actions (a follow-up slice built on these APIs).
- Packaging a new scheduled gardening workflow or skill update (follows once `insight_audit` ships).

---

## Data model and migrations

All changes extend the existing `insights` and `insight_revisions` tables. No second document table is introduced.

### Columns and constraints (`insights`)

- Expand `category` check constraint from `('fact', 'decision', 'insight', 'preference', 'context', 'general')` to add `'plan'` and `'analysis'`.
- Add `title TEXT` (nullable; normalized by trimming ASCII whitespace, empty string stored as `NULL`, max 200 UTF-8 characters).
- Add `status TEXT NOT NULL DEFAULT 'active'` with `CHECK (status IN ('active', 'archived', 'superseded'))`.
- Add `superseded_by TEXT` (nullable; trimmed target key in the same project, valid only when `status = 'superseded'` via check constraint `superseded_by IS NULL OR status = 'superseded'`).
- Add `verified_at TIMESTAMPTZ NOT NULL DEFAULT now()`, backfilled on migration to `updated_at`.

### Key uniqueness and links

The existing partial unique index `insights_project_key_live` (`(project_id, key) WHERE deleted_at IS NULL AND key IS NOT NULL`) remains unchanged across all statuses (`active`, `archived`, `superseded`).

- Archiving or superseding a keyed insight keeps its key reserved and addressable via `insight_get` and `[[insight:key]]`.
- Links from distilled `active` insights to an `archived` plan or `superseded` decision remain resolved.
- Soft-deleting an insight still releases its key, matching current behavior.
- Outgoing link and backlink references returned by `insight_get` (and Connect `GetInsight`) add `status` and optional `title` so callers see whether a linked record is `active`, `archived`, or `superseded` before fetching it.

### Revision snapshots (`insight_revisions`)

Add `title`, `status`, and `superseded_by` to `insight_revisions`, widen its `category` check constraint to include `'plan'` and `'analysis'`, and backfill existing snapshots with `title = NULL`, `status = 'active'`, `superseded_by = NULL`.

- Changes to `title`, `status`, `superseded_by`, `category`, `content`, or `tags` increment `revision` and record a full snapshot.
- `insight_restore` copies `title`, `status`, and `superseded_by` alongside existing fields.
- `verified_at` is intentionally excluded from `insight_revisions`. Marking an insight verified does not create a revision snapshot or change `updated_at`, avoiding history noise during routine reviews.

### Weighted full-text search vector

Rebuild `insights.search_vector` as a stored generated column using an `IMMUTABLE` helper that splits key separators (`-`, `_`, `/`, `.`) into spaces so identifier tokens index cleanly:

```sql
setweight(to_tsvector('english', translate(COALESCE(key, ''), '-_/.', '    ')), 'A') ||
setweight(to_tsvector('english', COALESCE(title, '')), 'A') ||
setweight(to_tsvector('english', immutable_text_array_to_string(tags)), 'B') ||
setweight(to_tsvector('english', content), 'C')
```

Notes on migrations:

- Schema column additions, check constraints, and `search_vector` rebuild run in a transactional migration (migration 32).
- Any new index on `insights` (for example, `(project_id, status, updated_at DESC, id DESC) WHERE deleted_at IS NULL` and rebuilding the GIN index after replacing `search_vector`) follows the repository's `-- starlogz:concurrent-index` convention where applicable. Note: dropping and re-adding `search_vector` drops `insights_search`, so the GIN index rebuild is a separate concurrent-index migration immediately after.

---

## Lifecycle, verification, and mutation semantics

### Status transitions

- New insights default to `status = 'active'` unless specified on `insight_write`.
- `insight_write` (keyed upsert) and `insight_update` accept optional `title`, `status`, `superseded_by`, `category`, and `verify` (boolean).
- Setting `status` back to `active` or `archived` automatically clears `superseded_by` to `NULL` unless the caller explicitly passed a non-empty `superseded_by` (which is rejected as invalid argument).
- Setting `status = 'superseded'` allows optional `superseded_by` (a target key in the same project). Setting `superseded_by` to the insight's own key is rejected.
- If `superseded_by` does not match a live `active` insight in the project, the mutation still succeeds and emits a non-blocking warning in the existing `warnings` array:
  - `unresolved_superseding_key`: no non-deleted insight with that key exists in the project.
  - `inactive_superseding_key`: the target key exists but is itself `archived` or `superseded`.
- Keyed upsert (`insight_write`) on an `archived` or `superseded` key updates it in place (keeping `status` unchanged unless explicitly provided, or defaulting omitted `status` on update to preserve existing status rather than silently reactivating).

### Verification (`verified_at`)

- `verified_at` is set to `now()` on create, content-changing update, keyed content-changing upsert, and restore.
- Tag-only, title-only, or status-only updates do not alter `verified_at` unless `verify: true` is also supplied.
- Calling `insight_update` with `verify: true` (alone or with other fields) sets `verified_at = now()`. If `verify: true` is the only change, it checks `expected_revision` (when supplied), updates `verified_at`, and does not increment `revision` or write a snapshot.
- `insight_get`, `insight_list`, and `insight_search` expose `status`, `title`, `superseded_by`, and `verified_at` in metadata so agents and the UI can judge freshness immediately.

---

## Search and list contract updates

### Ranking and query modes

Ranking switches from unnormalized `ts_rank(search_vector, query)` to length-normalized `ts_rank(search_vector, query, 1)` (divides rank by `1 + log(document_length)`). Combined with weight `A` on `key`/`title` and `B` on `tags`, short keyed pitfalls no longer get buried beneath long plans or analyses.

`query_mode` gains a third mode alongside `all` (default) and `web`:

- `all`: `plainto_tsquery('english', query)` (unchanged MCP default).
- `web`: `websearch_to_tsquery('english', query)` (supports `OR`, quoted phrases, `-excluded`).
- `prefix`: designed for live debounced UI search. If the query contains explicit `web` syntax (quotes, uppercase `OR`, or leading `-term`), it delegates to `websearch_to_tsquery`. Otherwise, it tokenizes alphanumeric words in Go, sanitizes operators, and produces a safe `to_tsquery('english', ...)` where the final token carries `:*` (for example, `lambda cold` becomes `'lambda' & 'cold':*`). This hits the GIN index directly with zero Postgres extensions.

### Filters on search and list

Both MCP (`insight_search`, `insight_list`) and Connect (`SearchInsights`, `ListInsights`) add optional filters:

- `statuses`: optional array of `active`, `archived`, `superseded`. When omitted or empty, defaults to `["active"]`. Existing live insights migrate to `active`, preserving current behavior while hiding `archived` and `superseded` records from routine recall until explicitly requested.
- `categories`: optional array of valid categories (`fact`, `decision`, `insight`, `preference`, `context`, `general`, `plan`, `analysis`). When omitted or empty, matches all categories.
- `keyed` (list only): optional enum `all` (default), `keyed`, `unkeyed`. Enables clean separation between keyed reference entries and append-only log entries.

### Compact list projection and UI search snippets

- MCP `insight_list` adds optional `detail`: `full` (default, backward-compatible), `standard` (up to 40 words / 512 UTF-8 bytes leading fragment), and `brief` (up to 20 words / 256 UTF-8 bytes leading fragment). When `detail` is `standard` or `brief`, full `content` is omitted and `snippet` is returned instead.
- Connect `SearchInsights` switches default UI `query_mode` to `prefix` (overridable by request) and adds a `snippet_html` field generated from `ts_headline` with `<mark>` start/stop delimiters passed through a strict bluemonday allowlist permitting only `<mark>` tags. Existing `rendered_html` remains populated until the UI migrates to compact rows.

### Cursor pagination compatibility

Per [pagination.md](pagination.md), cursors bind all membership-affecting filters:

- When new filters are omitted or equal to their defaults (`statuses` empty or `["active"]`, `categories` empty, `keyed` empty or `"all"`), the cursor filter hash retains its exact prior encoding so already-issued cursors stay valid.
- When any non-default filter is supplied, its canonicalized (sorted, deduplicated) representation is included in the filter hash. Changing any filter between pages returns `invalid_cursor`.
- `detail` changes only response projection and is never bound to cursors.

---

## Deterministic audit contract

Add a read-only MCP tool `insight_audit` (scope `insights:read`) and matching Connect RPC `GetProjectAudit` on `UIService`.

### Inputs

| Parameter | Type | Default | Bounds | Purpose |
|---|---|---|---|---|
| `project` | string | required | non-empty | Target project slug in caller's personal org |
| `stale_days` | int | `90` | `1..3650` | Age threshold against `verified_at` for active non-plan insights |
| `active_plan_days` | int | `14` | `1..365` | Age threshold against `updated_at` for `active` plans |
| `oversized_chars` | int | `1500` | `200..50000` | Character threshold for active non-artifact insights (`category NOT IN ('plan', 'analysis')`) |
| `old_keyless_days` | int | `30` | `1..3650` | Age threshold against `updated_at` for active keyless insights |
| `limit` | int | `20` | `1..100` | Maximum items returned per finding section |

### Output structure

Responses are strictly bounded metadata summaries and never include full `content`.

- `summary`: project counts (`active_count`, `archived_count`, `superseded_count`, `keyed_count`, `unkeyed_count`) and exact total counts for each finding category below (computed before applying `limit`).
- `unresolved_links`: non-deleted insights containing a `[[insight:key]]` link whose target key has no non-deleted row in the project, plus `superseded` insights whose `superseded_by` key is missing or not `active`. Ordered by `updated_at DESC, id DESC, target_key ASC`. Each item includes source ref (`id`, `key`, `title`, `category`, `status`, `updated_at`), `target_key`, and `reason` (`missing_target`, `missing_superseding_key`, `inactive_superseding_key`).
- `stale_insights`: `active` insights with `category != 'plan'` and `verified_at < now() - stale_days`, ordered by `verified_at ASC, id ASC`. Each item includes insight ref plus `verified_at` and `age_days`.
- `aging_active_plans`: `active` insights with `category = 'plan'` and `updated_at < now() - active_plan_days`, ordered by `updated_at ASC, id ASC`.
- `tag_hygiene`:
  - `project_slug_tag`: count and bounded list of active insights carrying a tag matching the project slug (case-insensitive).
  - `singleton_tags`: bounded list of tags used on exactly 1 active insight, ordered by `tag ASC`, each including the single insight ref.
- `oversized_notes`: `active` insights with `category NOT IN ('plan', 'analysis')` and `char_length(content) > oversized_chars`, ordered by `char_length(content) DESC, id ASC`, including `char_length`.
- `old_keyless_insights`: `active` insights with `key IS NULL` and `updated_at < now() - old_keyless_days`, ordered by `updated_at ASC, id ASC`.

Each bounded list includes its exact `total` count and a `truncated` boolean, matching `insight_get`.

### Security, privacy, and telemetry

- Queries are scoped to the authenticated caller's organization and exact project; missing and inaccessible projects share not-found behavior.
- Insight keys, titles, content, tags, and link targets never appear in logs or wide events.
- `insight_audit` emits `mcp.tool_call.completed` with `tool=insight_audit` and a bounded `result_count_bucket` based on total findings returned.

---

## Delivery slices

Each slice is independently deployable, passes `mise run check` and `go test ./...`, and updates affected current contracts in the same change per [spec/README.md](README.md):

1. Schema and store foundations (implemented): migrations 32-34 (`category` expansion, `title`, `status`, `superseded_by`, `verified_at`, revision snapshot columns, weighted `search_vector`, concurrent indexes), store types and SQL, Postgres integration tests, and current-contract updates in [search.md](search.md), [insight_revisions.md](insight_revisions.md), and [dashboard.md](dashboard.md).
2. Search, list, and mutation API uplift (implemented): `query_mode=prefix`, `statuses`/`categories`/`keyed` filters, cursor binding, `verify: true`, `insight_list` compact projections, Connect proto updates (`bun run proto:generate`), sanitized `snippet_html`, and contract updates in [search.md](search.md), [pagination.md](pagination.md), [insight_links.md](insight_links.md), [insight_revisions.md](insight_revisions.md), and [dashboard.md](dashboard.md).
3. Deterministic audit (pending): Postgres `AuditProject` store query, MCP `insight_audit` tool, Connect `GetProjectAudit` RPC, wide-event constants, integration tests, and current-contract + [AGENTS.md](../AGENTS.md) updates.
4. Decision condensation (pending): once Slices 1-3 land, condense this document into an `Implemented decision`.

## Resolved decisions (Slice 1)

1. Keyed upsert on an `archived` or `superseded` record preserves existing `status` when `insight_write` omits `status`, rather than silently reactivating it.
2. `ListTags` counts `active` insights by default so archived plans do not clutter active tag suggestions.
3. `GetProjectDashboard` scopes overview totals and distributions to `active` insights and reports `ArchivedCount` and `SupersededCount` separately.

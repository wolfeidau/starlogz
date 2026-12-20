# Knowledge index, search uplift, and deterministic audit

> Status: Implemented decision
> Last reviewed: 2026-12-20
> Authority: Historical design rationale and lasting tradeoffs; current contracts ([search.md](search.md), [pagination.md](pagination.md), [insight_revisions.md](insight_revisions.md), [insight_links.md](insight_links.md), [dashboard.md](dashboard.md), [audit.md](audit.md), [events.md](events.md)), code, migrations, and tests define supported behavior.

## Problem

Starlogz originally stored every insight as a flat live-or-deleted record in a
chronological log. As projects began storing plans and analyses off-repo
alongside short operational pitfalls, three limitations emerged:

1. Long working documents competed with short operational warnings in default
   recall because there was no lifecycle state beyond soft deletion, no optional
   title, and no category or status filtering.
2. Full-text search omitted `key` from `search_vector`, used unnormalized
   `ts_rank`, and ran UI search through `plainto_tsquery` with no prefix
   matching or match snippets.
3. Index maintenance lacked deterministic server-side hygiene signals, forcing
   agents to scan projects blindly to locate broken links, stale entries, aging
   plans, tag drift, or oversized notes.

## Decision

1. Extend the single `insights` and `insight_revisions` tables rather than
   introducing a separate document table: add `plan` and `analysis` categories,
   optional `title`, lifecycle `status` (`active`, `archived`, `superseded`),
   optional `superseded_by` key reference with non-blocking warnings, and
   `verified_at` (excluded from revision snapshots so verification touches do
   not create history churn).
2. Keep partial key uniqueness across all non-deleted statuses so `[[insight:key]]`
   links from distilled active notes to archived plans remain resolved and
   navigable. Preserve existing `status` on keyed upsert when `status` is
   omitted rather than silently reactivating archived entries.
3. Improve retrieval purely inside PostgreSQL (no extensions or external
   embedding calls): rebuild `search_vector` with weights (`key` separator-split
   and `title` at `A`, `tags` at `B`, `content` at `C`), switch to
   length-normalized `ts_rank(..., 1)`, add `query_mode=prefix` (sanitized
   trailing `:*` `to_tsquery` delegating explicit web syntax to
   `websearch_to_tsquery`), add `statuses`/`categories`/`keyed` filters with
   backward-compatible cursor filter-hash encoding, add compact projections to
   `insight_list`, and return bluemonday-sanitized `<mark>` `snippet_html` on
   Connect `SearchInsights`.
4. Scope `ListTags` and overview totals/distributions to `active` insights while
   reporting `archived_count` and `superseded_count` separately.
5. Expose deterministic, bounded, content-free hygiene reports through
   `AuditProject` (MCP `insight_audit` and Connect `GetProjectAudit`) inside a
   read-only repeatable-read snapshot.

## Tradeoffs and deferred choices

- Keeping plans and analyses on `insights` reuses auth, links, revisions, and
  search without schema duplication, at the cost of filtering by `status` and
  `category` when separating working notes from archival artifacts.
- Excluding `verified_at` from `insight_revisions` avoids noisy snapshot history
  during periodic reviews, trading away historical audit trails of past
  verification clicks.
- Pure PostgreSQL FTS with weighted fields and prefix queries avoids extension
  and embedding-service operational coupling; optional repository path anchors
  (`paths text[]`), embeddings/hybrid search, dashboard layout redesign, and
  automated gardening workflows remain separate follow-up decisions.

## Outcome

Delivered in three sequential slices:

- Slice 1 (PR #309): migrations 32-34, store types and SQL, weighted search,
  lifecycle and verification semantics, and active-scoped tags/dashboard counts.
- Slice 2 (PR #310): MCP and Connect API uplift (`title`, `status`,
  `superseded_by`, `verify`, `query_mode=prefix`, `statuses`/`categories`/`keyed`
  filters, compact `insight_list`, cursor binding, and sanitized `snippet_html`).
- Slice 3: deterministic `AuditProject` store query, MCP `insight_audit`,
  Connect `GetProjectAudit`, wide-event integration, and current contract
  promotion in [audit.md](audit.md).

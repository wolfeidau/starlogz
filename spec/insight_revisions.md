# Insight revisions and optimistic concurrency

> Status: Current contract
> Last reviewed: 2026-12-20
> Authority: Behavioral, compatibility, and security contract; current code, migrations, and tests provide implementation evidence.

Starlogz records accepted insight state changes as immutable full snapshots and
exposes a positive revision number for optimistic concurrency. History reads
are bounded and authorized; MCP callers can restore an earlier snapshot as a
new live revision.

## Revision model

Every insight has a positive integer `revision`. New and migrated insights start
at revision 1. Each accepted state change increments the current revision once
and inserts one snapshot with the same `(insight_id, revision)` identity.

Snapshots retain key, optional title, content, tags, category, source, status,
optional `superseded_by`, deletion state, operation, actor when known, and
change time. Supported operations for current mutation paths are `create`,
`baseline`, `update`, `delete`, and `restore`. Migration baselines use a null
actor because the legacy schema cannot identify the latest editor, and
snapshots recorded before migration 32 backfill with `title = NULL`,
`status = 'active'`, and `superseded_by = NULL`. `verified_at` is intentionally
excluded from snapshots so verification touches do not increment `revision` or
append history rows. Soft deletion retains snapshots; hard deletion cascades to
them.

Current-state list and search remain backed by `insights`. The revision ledger
does not change current search ranking or pagination.

## Mutation atomicity

Creates, keyed upserts, updates, soft deletes, and restores write their
current row and snapshot in one transaction. Content-bearing writes synchronize
derived insight links in that transaction. A failure in the current-row
mutation, link synchronization, or snapshot insertion rolls back the entire
mutation.

The authenticated actor is recorded for interactive mutations. Removing a
user sets historical actor references to null so revision retention does not
prevent identity erasure.

## Semantic no-ops

A semantic no-op compares the normalized persisted fields affected by the
request. It does not update `updated_at`, increment `revision`, or insert a
snapshot. An optional revision precondition is checked before no-op detection.
Passing `verify: true` with no other persisted field changes still checks
`expected_revision`, advances `verified_at` to `now()`, and leaves `updated_at`,
`revision`, and `insight_revisions` unchanged.

A content-bearing no-op still repairs the derived `insight_links` projection in
the mutation transaction. This preserves lazy extraction for content that
predates link storage. A keyed `insight_write` regenerates link warnings;
`insight_update` continues to omit warnings when persisted content is unchanged
and no supersession warning applies. Tag-only no-ops do not touch relationships.
Restoring the effective state of an already-live insight is a no-op that still
repairs links and returns warnings; restoring a deleted insight always creates a
new live revision.

## Revision exposure

Current insight representations include `revision`. MCP returns it from:

- `insight_write`;
- `insight_get`;
- `insight_list`;
- `insight_search`; and
- `insight_update`.

`insight_delete` returns the resulting deletion revision. `insight_restore`
returns the insight ID, resulting revision, and link warnings. The Connect
`Insight` message also includes revision for current read responses. Connect has
no insight mutation RPC in this contract.

## History reads

MCP `insight_history` and Connect `ListInsightHistory` list immutable snapshots
for one insight ID. History uses the insight ID rather than key because a key can
be reused after soft deletion. Both operations require an authenticated caller,
resolve the caller's organization and project first, and return the same
not-found behavior for missing, hard-deleted, and inaccessible insights.

Soft-deleted insights remain readable through history. Responses include the
insight ID and key, current revision, current deletion state, bounded full
snapshots, and an optional `next_cursor`. Each snapshot contains revision,
operation, key, content, tags, category, source, deletion time, nullable actor
UUID, and change time. Connect additionally returns server-sanitized rendered
Markdown for each snapshot.

Revisions are ordered by `revision DESC`. The default limit is 20 and the
maximum is 100. Pagination fetches `limit + 1` and continues with revisions less
than the last returned revision. The `(insight_id, revision)` primary key
supports this scan without another index.

History cursors are opaque, URL-safe, stateless, versioned, and bound to the
operation, project, and insight ID. Empty cursors request the first page.
Malformed, oversized, wrong-version, wrong-operation, or scope-mismatched
cursors return `invalid_cursor`; Connect maps this to `INVALID_ARGUMENT`.

Each page observes committed state at query time. A revision appended between
pages has a higher number than the continuation boundary, so it does not repeat
or displace older revisions on later pages. The response's current revision and
deletion state may reflect a newer mutation than the first page.

History content, actors, cursor values, and snapshot fields are excluded from
logs and wide events. Successful MCP calls emit only the tool name and a bounded
result-count bucket.

The dashboard exposes this history as a read-only, explicitly paginated panel
inside insight detail. It renders only the Connect response's server-sanitized
revision HTML and does not expose restore or another session-authenticated
insight write operation.

## Restore

MCP `insight_restore` requires `insights:write` and accepts project, insight ID,
target revision, and a required positive `expected_revision`. The caller's
organization and exact project are resolved before the insight is locked.
Missing, hard-deleted, and inaccessible insights share not-found behavior.

Restore copies the target snapshot's key, title, content, tags, category,
source, status, and `superseded_by` into the current row, clears `deleted_at`,
resets `verified_at` to `now()`, increments the current revision, and records
operation `restore` with the authenticated actor. Snapshots recorded before
migration 32 restore with `status = 'active'`, `title = NULL`, and
`superseded_by = NULL`. Revision numbers are never rewound or reused. Markdown
links are reparsed and synchronized before the transaction commits.

If another live insight has claimed the snapshot key, the operation changes
nothing and returns this bounded tool error:

```json
{"code":"key_conflict"}
```

A missing target revision returns `revision_not_found` with the requested
positive revision. A stale precondition returns the standard
`revision_conflict` body. Conflict responses and telemetry exclude insight
content, keys, tags, and actor identifiers. Restore wide events include only
the bounded tool name.

## Optional preconditions

Existing MCP mutation tools accept optional `expected_revision`:

- keyed `insight_write`: omission preserves last-write-wins behavior, `0`
  requires no live insight with that key, and a positive value requires an exact
  current revision;
- keyless `insight_write`: omission or `0` creates a new insight; a positive
  value is invalid; and
- `insight_update` and `insight_delete`: omission preserves existing behavior,
  a positive value requires an exact current revision, and `0` is invalid; and
- `insight_restore`: a positive `expected_revision` is required and must match
  the current revision of either a live or soft-deleted insight.

The mutation target is locked before comparing the precondition and remains
locked through link synchronization, snapshot insertion, and commit. A mismatch
does not mutate insight fields, timestamps, links, or snapshots.

MCP reports a mismatch as a tool execution error with `isError: true` and this
bounded JSON body:

```json
{
  "code": "revision_conflict",
  "expected_revision": 2,
  "current_revision": 3
}
```

A missing keyed target has current revision `0`. Conflict responses and
telemetry exclude insight content, keys, tags, and actor identifiers.

The design rationale and rollout outcome are retained in
[Insight history, optimistic concurrency, and cursor pagination](insight_history_and_pagination.md).

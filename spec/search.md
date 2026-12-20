# Insight search

> Status: Current contract
> Last reviewed: 2026-12-20
> Authority: Behavioral contract; current code and tests provide implementation evidence.

`insight_search` provides project-scoped PostgreSQL full-text search over live
`active` insights (covering `key`, optional `title`, `tags`, and `content`).
Results are ordered by length-normalized text-search rank, update time, and ID
as defined in [Cursor pagination](pagination.md).

## Indexed fields and ranking

`insights.search_vector` is a weighted PostgreSQL `english` `tsvector`:

- Weight `A`: `key` (with `-`, `_`, `/`, and `.` replaced by spaces so identifier segments tokenize cleanly) and optional `title`.
- Weight `B`: `tags`.
- Weight `C`: `content`.

Ranking uses `ts_rank(search_vector, query, 1)` (dividing by `1 + log(document_length)`), so short keyed or titled notes are not crowded out by longer entries. Search matches `status = 'active'` rows by default and excludes soft-deleted rows.

## MCP result projection

MCP search results contain a bounded `snippet` plus ID, optional key, optional
title, tags, category, source, status, optional `superseded_by`, update time,
`verified_at`, and revision. They do not contain an unbounded `content` field;
callers use `insight_get` to retrieve a selected result in full. A short insight
may fit entirely inside the bounded snippet.

The optional `detail` input selects the discovery projection:

| Detail | Fragments | Approximate words | UTF-8 byte maximum |
|---|---:|---:|---:|
| `standard` | 1 | 40 | 512 |
| `brief` | 1 | 20 | 256 |

`standard` is the default and preserves the existing response. Both projections
return the same metadata fields and omit full content.

Snippets use PostgreSQL `ts_headline` with the same text-search configuration
and query used for matching. Generation occurs after the ranked page is
selected. A byte-truncated snippet ends with an ellipsis within its bound.
Highlight markers are disabled. A result matching through tags alone receives
a bounded leading content fragment.

Snippet text in MCP responses is returned only as JSON text and is not trusted
HTML. Connect `SearchInsights` continues returning complete insights with
server-rendered sanitized `rendered_html`, and additionally returns a bounded
`snippet_html` generated via `ts_headline` with sentinel delimiters, HTML-escaped
text, and a strict bluemonday allowlist permitting only `<mark>` tags.

This intentionally replaces the pre-production 0.x MCP response that embedded
complete content in every search hit.

## Query modes

`query_mode` is optional; MCP defaults to `all` for compatibility, while Connect
`SearchInsights` defaults to `prefix` for interactive typing.

- `all` uses `plainto_tsquery`; every meaningful query term must match.
- `web` uses `websearch_to_tsquery`; callers can use uppercase `OR`, quoted
  phrases, and `-excluded` terms. Unqualified terms are combined with AND.
- `prefix` extracts alphanumeric tokens and appends `:*` to the trailing token
  in a sanitized `to_tsquery` so partial keys and identifiers match via the GIN
  index without extra extensions. Queries containing explicit web syntax (quotes,
  uppercase `OR`, or leading `-term`) delegate to `websearch_to_tsquery`.
  Punctuation-only queries return an empty result set cleanly.

The web and prefix modes intentionally do not expose raw PostgreSQL tsquery
operators from caller input.

## Status, category, and key filters

Both MCP `insight_search` and Connect `SearchInsights` accept optional:

- `statuses`: array of `active`, `archived`, and `superseded`. When omitted or
  empty, search matches `active` insights only.
- `categories`: array of valid categories (`fact`, `decision`, `insight`,
  `preference`, `context`, `general`, `plan`, `analysis`). When omitted or
  empty, search matches all categories.

Connect `SearchInsights` also accepts optional `keyed` (`all`, `keyed`,
`unkeyed`; omitted defaults to `all`) so dashboard scope filters apply
consistently across list and search views.

## Tag modes

`tag_mode` is optional and defaults to `all`.

- `all` requires the insight to contain every supplied tag.
- `any` requires the insight to contain at least one supplied tag.

An empty tag list does not filter results. Tags are normalized to lowercase at
the MCP boundary.

## Limits and scope

Search is limited to the caller's personal organization and the requested
project. Soft-deleted insights are excluded. The default result limit is 20
and the maximum is 100.

The optional `exclude_ids` array suppresses already surfaced insights before
ranking and limiting. It accepts at most 100 valid, non-nil UUIDs. Values are
canonicalized, deduplicated, and sorted; malformed values fail before the store
is queried. Unknown IDs and IDs from another project match nothing and disclose
no existence information. Omitted or empty exclusions preserve existing
behavior.

Callers own exclusion state. Starlogz does not retain exposure history or create
server-side recall sessions. A compound-knowledge invocation can accumulate
returned IDs across focused searches and use `insight_get` only for candidates
whose full content is required.

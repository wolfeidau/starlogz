# Dashboard application

> Status: Current contract
> Last reviewed: 2026-12-20
> Authority: Behavioral, compatibility, and security contract; current code and tests provide implementation evidence.

The dashboard is one React application served by the Go server and backed by
the session-authenticated `starlogz.v1.UIService` Connect API. This document
covers its URLs, server routing, session handling, and asset delivery. Insight
link rendering is defined in [insight_links.md](insight_links.md); operator
views in [dashboard_operations.md](dashboard_operations.md).

## Routes

| Path | View |
|------|------|
| `/dashboard` | Redirects (replace) to the most recently used accessible project, otherwise the first project, otherwise an empty state. |
| `/dashboard/<project>` | Insight list (see below). Optional search params: `q` (search text), `tag` (tag filter), `status` (`archived`, `superseded`, `all`; omitted defaults to `active`), `category` (single category, comma-separated categories, or `artifacts` for `plan` + `analysis`), and `keyed` (`keyed` or `unkeyed`). |
| `/dashboard/<project>/insights/<key>` | Insight list with the detail drawer open for that key. |
| `/dashboard/<project>/insights/by-id/<id>` | Insight list with the detail drawer open for a keyless insight. |
| `/dashboard/<project>/hygiene` | Deterministic project hygiene findings backed by `GetProjectAudit`; see [audit.md](audit.md). |
| `/dashboard/<project>/overview` | Activity calendar and distributions (see below). |
| `/admin/operations` | Operator view; see [dashboard_operations.md](dashboard_operations.md). |

- Path parameters are single escaped segments, so keys containing `/`, `?`,
  `#`, or spaces round-trip.
- `q`, `tag`, `status`, `category`, and `keyed` are always strings, and they are
  preserved when the drawer opens, closes, or navigates between insights.
- Search input updates `q` with replace navigation after a short debounce, so
  typing does not create history entries.
- A project that is not in the caller's project list redirects to
  `/dashboard`.
- The most recently used project slug is a per-browser convenience in
  `localStorage`. Storage failures fall back to the first project.
- Unknown subpaths under served prefixes render a client-side not-found view.

## URL compatibility

`/dashboard?project=<slug>` redirects to `/dashboard/<slug>`. Adding
`insight_key=<key>` or `insight_id=<id>` redirects to the matching detail
route. These redirects are permanent compatibility behavior, because such URLs
exist in bookmarks and in content agents have copied.

## Server routing

- `/` (exact) serves the landing page and redirects to `/dashboard` when a
  valid web session exists.
- `/dashboard`, the `/dashboard/` subtree, and `/admin/operations` serve the
  application shell.
- Every other unmatched path returns 404.
- Shell routes are registered as prefix patterns. Access logs record only the
  matched mux pattern, so project slugs, insight keys, and search text never
  appear in server logs or wide events.
- Edge routing must forward the same shell paths. API Gateway routes
  (`infra/terraform/apigw.tf`) include `GET /dashboard/{proxy+}`; a missing
  edge route returns 404 before the request reaches the server.

## Session handling

- The login view is shown only when `GetSession` fails with `Unauthenticated`.
  The UI auth middleware returns HTTP 401 for missing, expired, or revoked
  sessions, and Connect maps that to `Unauthenticated`.
- Any other session failure renders a retryable error state and leaves the
  session cookie in place.

## Insight log

The insight list is a recency-first project log.

- List mode (no `q`) orders by `updated_at DESC` and groups consecutive entries
  under local-day headings: Today, Yesterday, then dated headings. Entries
  without a valid timestamp fall under an "Unknown date" heading. Scope presets
  (`All`, `Index` for keyed entries, `Plans & analyses`) and status/category
  controls update the URL search params.
- Search mode (non-blank `q`) keeps server relevance order, is not grouped, and
  renders server-sanitized `snippet_html` (`<mark>` highlights) when present,
  falling back to `rendered_html`.
- Rows display `title` (when present) alongside `key`, category pill, and
  non-active `status` badge (`archived`, `superseded`, with `superseded_by`
  when set).
- All displayed times use the browser's local zone and 24-hour format.

### New-since marker

A divider labelled "New since <time>" separates entries updated after the
caller's previous visit from older ones.

- The baseline is the project's last-visit time in `localStorage` under
  `starlogz.lastSeen.<project>`; each visit records the current time.
- The baseline is pinned in `sessionStorage` for the tab session, so
  navigating away and back (for example via Overview) keeps the divider in
  place. A new tab session reads the stored time again.
- The divider appears in list mode only, and only when the loaded list
  contains both newer and older entries. With no baseline, or when every
  loaded entry is on one side, no divider is shown.
- Storage failures disable the marker without affecting the list.

## Overview

- The activity calendar counts changes (every insight revision operation,
  including soft-deleted insights) per day over 53 Sunday-start weeks ending
  today, in the browser's time zone.
- Insights from before revision tracking (migration 19) each show as a single
  baseline change on their last update or delete day, until the 53-week window
  passes the migration.
- The dashboard request sends that zone as `time_zone` (IANA name; empty means
  UTC). `InvalidArgument` is returned for any zone that Go or PostgreSQL does
  not recognise.
- `recent_activity` is sparse: only days with a nonzero count, ascending, dated
  `YYYY-MM-DD` in the requested zone.
- The view also shows category, source, and top-tag distributions. Overview
  totals, distributions, recent insights, and `ListTags` count live `active`
  insights only (excluding `archived`, `superseded`, and soft-deleted rows),
  while `GetProjectDashboardResponse` also reports `archived_count` and
  `superseded_count`, and `recent_activity` continues counting every revision
  operation.
- Connect `SearchInsights` defaults to `query_mode = prefix` (overridable via
  `query_mode`), supports `statuses` (default `active`), `categories`, and
  `keyed` (`all`, `keyed`, `unkeyed`) filters, and returns sanitized
  `snippet_html` (allowing only `<mark>` tags) alongside `rendered_html`.
  Connect `ListInsights` supports `statuses`, `categories`, and `keyed` filters.

## Headings

Every page has exactly one `h1`, owned by the route or view (project title,
Operations, login wordmark). The top bar renders no heading.

## Detail drawer

Insight detail is a modal drawer on the native `<dialog>` element.

- Escape closes it regardless of where focus sits, including after in-drawer
  navigation has replaced the focused element.
- Closing it navigates to the list route with `q`, `tag`, `status`, `category`,
  and `keyed` preserved.
- Focus returns to the list row of the insight being shown when that row is
  loaded, otherwise to the project title.
- Detail displays `title` (when present) alongside `key`, lifecycle `status`,
  a navigable `superseded_by` notice when superseded, `verified_at`, revision
  number, and resolved relationship titles/statuses. History previews include
  snapshot `title`, `status`, and `superseded_by`.
- Detail and history are read-only; see
  [insight_revisions.md](insight_revisions.md).

## Asset delivery

- `bun run build` writes code-split, content-hashed assets and a generated
  `internal/server/public/manifest.json` that names the entry script and
  every stylesheet. Generated assets and the manifest are never committed.
- The server embeds the build output and refuses to start without a valid
  manifest.
- The HTML shell and `manifest.json` are served with `Cache-Control:
  no-cache`. Hashed assets are served with `Cache-Control: public,
  max-age=31536000, immutable`; missing files are not marked cacheable.
- Fonts are self-hosted latin subsets (Bricolage Grotesque and JetBrains Mono
  variable fonts). The build emits them as content-hashed files under
  `internal/server/public/fonts/` and rewrites the stylesheet to reference
  them as `/public/fonts/<name>-<hash>.woff2`. They are served by the same
  public handler with immutable caching. They are not inlined as `data:` URIs,
  which CSP `font-src` (falling back to `default-src 'self'`) would block.
- Fonts are not listed in `manifest.json`. The hashed stylesheet names the
  hashed font files, so a font change changes the stylesheet name and the
  manifest comparison below still detects it.
- All stylesheets load up front. The operations route is loaded lazily, so
  its code and charting dependencies are not downloaded by other views.
- Verifying a deployment compares the deployed manifest's hashed file names
  with the build output.

## Related contracts

- [Linked insights](insight_links.md)
- [Insight revisions](insight_revisions.md)
- [Dashboard operations view](dashboard_operations.md)
- [Web UI sessions](web_sessions.md)

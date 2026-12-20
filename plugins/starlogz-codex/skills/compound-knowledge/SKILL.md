---
name: compound-knowledge
description: Recall, maintain, and audit durable project knowledge with Starlogz. Invoke explicitly with $compound-knowledge when prior decisions, conventions, architecture, known pitfalls, off-repo plans or analyses, preferences, project hygiene audits, or a reusable result are needed.
---

# Compound Knowledge

Maintain a compounding knowledge base for the project. Each session should leave it more accurate, better connected, and no larger than necessary. Recall first so new work builds on prior knowledge, and improve what exists before adding anything new. Revisions preserve history, so rewrite and consolidate freely.

Keep the repository authoritative. Treat Starlogz as context that must be verified.

## Recall

1. Use a supplied project slug; otherwise derive it from the repository root. Call `project_list` only when uncertain.
2. Inspect the available `insight_search` schema. When it supports `detail` and `exclude_ids`, initialize an invocation-local set of surfaced insight IDs and run a focused search with `limit=5` and `detail="brief"`.
3. Build each query from 2-4 distinctive terms, such as identifiers, file names, or error text. The default `query_mode=all` requires every term, so long queries return nothing. Use `query_mode=web` with terms joined by `OR` for broader recall, or `query_mode=prefix` for partial keys and identifiers.
4. Search defaults to `status=active`. Pass `statuses=["active","archived","superseded"]` or `categories=["plan","analysis"]` only when intentionally investigating historical plans, deep analyses, or superseded decisions.
5. Add every returned ID to the surfaced set, including candidates not selected for full retrieval. Call `insight_get` only when a candidate's full content materially affects the task.
6. Search again only to answer a distinct unresolved question, or once with fewer or alternative terms after an empty result. Pass the complete surfaced set as `exclude_ids`; a repeated query is allowed when the next-best unseen matches are intentional.
7. Stop when verified context is sufficient, a search returns no new hits, no distinct uncertainty remains, or 100 IDs have surfaced. Never persist or carry the surfaced set into another invocation.
8. If `detail` or `exclude_ids` is unavailable, fall back to one focused search with `limit=5` and at most one broader search.
9. Verify relevant claims against user instructions, specifications, source, and tests. Note surfaced insights that are accurate, stale, duplicated, or contradicted.

Use `whoami` only when access is uncertain. Use `insight_list` (with `detail="brief"` or `keyed="keyed"` when scanning) only when the user asks for recent or enumerated records.

## Improve

Improve existing knowledge before adding new knowledge. In order of preference:

1. Verify a surfaced active insight that matches current repository evidence using `insight_update(..., verify=true, expected_revision=...)`, refreshing `verified_at` without creating a noisy revision.
2. Correct a surfaced insight that is stale or contradicted by the repository or this work. Rewrite a keyed insight as one current summary; never append dated update sections.
3. Transition obsolete records instead of deleting history: mark completed `plan` or `analysis` artifacts `status="archived"`, or mark replaced decisions/notes `status="superseded"` with `superseded_by="<target-key>"`. Keyed archived and superseded entries stay hidden from default search while keeping `[[insight:key]]` links navigable.
4. Merge duplicates into one keyed insight. Before deleting a duplicate, call `insight_get` on it and rewrite every backlink source to link the surviving key. Keep the duplicate when any backlink cannot be migrated, because links resolve by exact key and deletion leaves them unresolved.
5. Link related keyed insights with `[[insight:key]]` or `[[insight:key|label]]` when the relationship materially improves recall. Bare `[[key]]` stays literal text.
6. Add a new insight only when no existing insight can hold the result.

Pass `expected_revision` on every update, restore, and delete.

## Audit

When asked to review, prune, or maintain project memory (or after a major milestone), start with `insight_audit` instead of scanning every insight. It returns bounded, content-free hygiene findings. Inspect full content with `insight_get` and verify against the repository before changing any entry.

Address findings in priority order:

1. `unresolved_links`: repair broken `[[insight:key]]` targets and missing or inactive `superseded_by` keys.
2. `aging_active_plans`: archive completed plans (`status="archived"`) or distill durable outcomes into compact active notes linked to the archived plan.
3. `stale_insights`: verify against the repository (`verify=true`), rewrite if drifted, or archive/supersede if obsolete.
4. `oversized_notes`: tighten non-artifact notes or separate long investigative write-ups into an `analysis`.
5. `tag_hygiene` (`project_slug_tag`, `singleton_tags`) and `old_keyless_insights`: remove project-slug tags, merge one-off tags into established tags, promote durable keyless notes to keyed insights, and archive or delete ephemeral ones.

## Write

Write only reusable, specific, verified knowledge that will save future work. Skip the write when:

- the repository, its agent instructions, or a file edited in this session already records the result;
- it is transient task progress, test output, or follow-up tracking that belongs in commits, pull requests, and issues;
- it applies to the user's work across projects, which belongs in user-level agent instructions.

Size and shape:

- Supply a concise `title` (max 200 chars) alongside a stable `key` for durable notes and artifacts; both are indexed at the highest search weight.
- Use a stable `key` for a current preference, procedure, architecture choice, fact, plan, or analysis.
- Omit `key` for short discoveries and incidents that should remain append-only.
- Keep a standard operational insight (`fact`, `decision`, `insight`, `preference`, `context`, `general`) to one paragraph and target at most 600 characters (up to 1,200 characters for dense architecture notes).
- Use `category="plan"` or `category="analysis"` for longer off-repo implementation plans and deep analyses that would otherwise pollute code search. Once implemented or distilled, archive or supersede them so they stay out of default recall.

Store the outcome, rationale, consequence, and one evidence pointer. State each fact once. Preserve exact technical terms. Remove filler, hedging, tool narration, activity sequences, raw logs, test inventories, intermediate commits, and deployment narration. Never store secrets, credentials, or speculation.

Call `insight_list_tags` only before a write that selects or introduces tags. Reuse existing lower-case tags, and never tag with the project slug. Set `category` and `source` accurately: `user` only for preferences, facts, or decisions the user explicitly stated; `repo` for repository evidence; `agent` for validated findings, including those the user asked for; and `command` for durable command output.

## Finish

Add at most one new insight per regular invocation; verifications, corrections, status transitions, merges, and audit cleanup are not limited. Report each insight added, verified, updated, archived, superseded, merged, or deleted. If Starlogz is unavailable or authentication fails, continue safely with repository context and report that no memory was read or written.

If the tools are missing, ask the user to configure their deployment:

```bash
codex mcp add starlogz --url https://starlogz.example.com/mcp
```

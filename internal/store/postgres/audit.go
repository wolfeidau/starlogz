package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wolfeidau/starlogz/internal/store"
)

func (s *Store) AuditProject(ctx context.Context, p store.AuditProjectParams) (*store.ProjectAudit, error) {
	staleDays := p.StaleDays
	if staleDays <= 0 {
		staleDays = store.DefaultAuditStaleDays
	}
	activePlanDays := p.ActivePlanDays
	if activePlanDays <= 0 {
		activePlanDays = store.DefaultAuditActivePlanDays
	}
	oversizedChars := p.OversizedChars
	if oversizedChars <= 0 {
		oversizedChars = store.DefaultAuditOversizedChars
	}
	oldKeylessDays := p.OldKeylessDays
	if oldKeylessDays <= 0 {
		oldKeylessDays = store.DefaultAuditOldKeylessDays
	}
	limit := p.Limit
	if limit <= 0 {
		limit = store.DefaultAuditLimit
	}
	if limit > store.MaxAuditLimit {
		limit = store.MaxAuditLimit
	}

	s.logger(ctx).DebugContext(ctx, "auditing project",
		slog.String("project_id", p.ProjectID.String()),
		slog.Int("stale_days", staleDays),
		slog.Int("active_plan_days", activePlanDays),
		slog.Int("oversized_chars", oversizedChars),
		slog.Int("old_keyless_days", oldKeylessDays),
		slog.Int("limit", limit),
	)

	// Read-only repeatable-read snapshot keeps summary counts and bounded findings consistent.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin audit project tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return nil, fmt.Errorf("read audit timestamp: %w", err)
	}

	audit := &store.ProjectAudit{}
	if err := tx.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE status = 'active'),
			count(*) FILTER (WHERE status = 'archived'),
			count(*) FILTER (WHERE status = 'superseded'),
			count(*) FILTER (WHERE key IS NOT NULL),
			count(*) FILTER (WHERE key IS NULL)
		FROM insights
		WHERE project_id = $1 AND deleted_at IS NULL`,
		p.ProjectID).Scan(
		&audit.Summary.ActiveCount,
		&audit.Summary.ArchivedCount,
		&audit.Summary.SupersededCount,
		&audit.Summary.KeyedCount,
		&audit.Summary.UnkeyedCount,
	); err != nil {
		return nil, fmt.Errorf("audit project counts: %w", err)
	}

	if audit.UnresolvedLinks, audit.Summary.UnresolvedLinksTotal, err = queryAuditUnresolvedLinks(ctx, tx, p.ProjectID, limit); err != nil {
		return nil, err
	}
	audit.UnresolvedLinksTrunc = audit.Summary.UnresolvedLinksTotal > len(audit.UnresolvedLinks)

	if audit.StaleInsights, audit.Summary.StaleInsightsTotal, err = queryAuditStaleInsights(ctx, tx, p.ProjectID, now, staleDays, limit); err != nil {
		return nil, err
	}
	audit.StaleInsightsTrunc = audit.Summary.StaleInsightsTotal > len(audit.StaleInsights)

	if audit.AgingActivePlans, audit.Summary.AgingActivePlansTotal, err = queryAuditAgingPlans(ctx, tx, p.ProjectID, now, activePlanDays, limit); err != nil {
		return nil, err
	}
	audit.AgingActivePlansTrunc = audit.Summary.AgingActivePlansTotal > len(audit.AgingActivePlans)

	if audit.ProjectSlugTagItems, audit.Summary.ProjectSlugTagTotal, err = queryAuditProjectSlugTags(ctx, tx, p.ProjectID, p.ProjectSlug, limit); err != nil {
		return nil, err
	}
	audit.ProjectSlugTagTrunc = audit.Summary.ProjectSlugTagTotal > len(audit.ProjectSlugTagItems)

	if audit.SingletonTags, audit.Summary.SingletonTagsTotal, err = queryAuditSingletonTags(ctx, tx, p.ProjectID, limit); err != nil {
		return nil, err
	}
	audit.SingletonTagsTrunc = audit.Summary.SingletonTagsTotal > len(audit.SingletonTags)

	if audit.OversizedNotes, audit.Summary.OversizedNotesTotal, err = queryAuditOversizedNotes(ctx, tx, p.ProjectID, oversizedChars, limit); err != nil {
		return nil, err
	}
	audit.OversizedNotesTrunc = audit.Summary.OversizedNotesTotal > len(audit.OversizedNotes)

	if audit.OldKeylessInsights, audit.Summary.OldKeylessTotal, err = queryAuditOldKeyless(ctx, tx, p.ProjectID, now, oldKeylessDays, limit); err != nil {
		return nil, err
	}
	audit.OldKeylessTrunc = audit.Summary.OldKeylessTotal > len(audit.OldKeylessInsights)

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit audit project tx: %w", err)
	}
	return audit, nil
}

func queryAuditUnresolvedLinks(ctx context.Context, db dbtx, projectID uuid.UUID, limit int) ([]store.AuditUnresolvedLink, int, error) {
	rows, err := db.Query(ctx, `
		WITH findings AS (
			SELECT src.id, COALESCE(src.key, '') AS key, COALESCE(src.title, '') AS title,
			       src.category, src.status, src.updated_at, src.verified_at,
			       links.target_key, $3::text AS reason
			FROM insight_links links
			JOIN insights src ON src.id = links.source_insight_id
			WHERE src.project_id = $1
			  AND src.deleted_at IS NULL
			  AND NOT EXISTS (
			      SELECT 1 FROM insights target
			      WHERE target.project_id = $1
			        AND target.key = links.target_key
			        AND target.deleted_at IS NULL
			  )
			UNION ALL
			SELECT src.id, COALESCE(src.key, '') AS key, COALESCE(src.title, '') AS title,
			       src.category, src.status, src.updated_at, src.verified_at,
			       src.superseded_by AS target_key,
			       CASE WHEN target.id IS NULL THEN $4::text ELSE $5::text END AS reason
			FROM insights src
			LEFT JOIN insights target
			  ON target.project_id = $1
			 AND target.key = src.superseded_by
			 AND target.deleted_at IS NULL
			WHERE src.project_id = $1
			  AND src.deleted_at IS NULL
			  AND src.status = 'superseded'
			  AND src.superseded_by IS NOT NULL
			  AND (target.id IS NULL OR target.status <> 'active')
		)
		SELECT id::text, key, title, category, status, updated_at, verified_at, target_key, reason,
		       count(*) OVER () AS total_count
		FROM findings
		ORDER BY updated_at DESC, id DESC, target_key COLLATE "C" ASC, reason ASC
		LIMIT $2`,
		projectID, limit,
		store.AuditLinkReasonMissingTarget,
		store.AuditLinkReasonMissingSupersedingKey,
		store.AuditLinkReasonInactiveSuperseding,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("audit unresolved links: %w", err)
	}
	defer rows.Close()

	var items []store.AuditUnresolvedLink
	total := 0
	for rows.Next() {
		var idStr string
		var item store.AuditUnresolvedLink
		if err := rows.Scan(
			&idStr, &item.Source.Key, &item.Source.Title, &item.Source.Category, &item.Source.Status,
			&item.Source.UpdatedAt, &item.Source.VerifiedAt, &item.TargetKey, &item.Reason, &total,
		); err != nil {
			return nil, 0, fmt.Errorf("scan audit unresolved link: %w", err)
		}
		item.Source.ID, err = uuid.Parse(idStr)
		if err != nil {
			return nil, 0, fmt.Errorf("parse audit source id: %w", err)
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func queryAuditStaleInsights(ctx context.Context, db dbtx, projectID uuid.UUID, now time.Time, staleDays, limit int) ([]store.AuditAgedInsight, int, error) {
	rows, err := db.Query(ctx, `
		SELECT id::text, COALESCE(key, ''), COALESCE(title, ''), category, status, updated_at, verified_at,
		       GREATEST(0, floor(extract(epoch FROM ($2::timestamptz - verified_at)) / 86400))::int AS age_days,
		       count(*) OVER () AS total_count
		FROM insights
		WHERE project_id = $1
		  AND deleted_at IS NULL
		  AND status = 'active'
		  AND category <> 'plan'
		  AND verified_at < ($2::timestamptz - make_interval(days => $3))
		ORDER BY verified_at ASC, id ASC
		LIMIT $4`,
		projectID, now, staleDays, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("audit stale insights: %w", err)
	}
	defer rows.Close()
	return scanAuditAgedInsights(rows)
}

func queryAuditAgingPlans(ctx context.Context, db dbtx, projectID uuid.UUID, now time.Time, planDays, limit int) ([]store.AuditAgedInsight, int, error) {
	rows, err := db.Query(ctx, `
		SELECT id::text, COALESCE(key, ''), COALESCE(title, ''), category, status, updated_at, verified_at,
		       GREATEST(0, floor(extract(epoch FROM ($2::timestamptz - updated_at)) / 86400))::int AS age_days,
		       count(*) OVER () AS total_count
		FROM insights
		WHERE project_id = $1
		  AND deleted_at IS NULL
		  AND status = 'active'
		  AND category = 'plan'
		  AND updated_at < ($2::timestamptz - make_interval(days => $3))
		ORDER BY updated_at ASC, id ASC
		LIMIT $4`,
		projectID, now, planDays, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("audit aging plans: %w", err)
	}
	defer rows.Close()
	return scanAuditAgedInsights(rows)
}

func queryAuditOldKeyless(ctx context.Context, db dbtx, projectID uuid.UUID, now time.Time, oldKeylessDays, limit int) ([]store.AuditAgedInsight, int, error) {
	rows, err := db.Query(ctx, `
		SELECT id::text, COALESCE(key, ''), COALESCE(title, ''), category, status, updated_at, verified_at,
		       GREATEST(0, floor(extract(epoch FROM ($2::timestamptz - updated_at)) / 86400))::int AS age_days,
		       count(*) OVER () AS total_count
		FROM insights
		WHERE project_id = $1
		  AND deleted_at IS NULL
		  AND status = 'active'
		  AND key IS NULL
		  AND updated_at < ($2::timestamptz - make_interval(days => $3))
		ORDER BY updated_at ASC, id ASC
		LIMIT $4`,
		projectID, now, oldKeylessDays, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("audit old keyless insights: %w", err)
	}
	defer rows.Close()
	return scanAuditAgedInsights(rows)
}

func scanAuditAgedInsights(rows pgx.Rows) ([]store.AuditAgedInsight, int, error) {
	var items []store.AuditAgedInsight
	total := 0
	for rows.Next() {
		var idStr string
		var item store.AuditAgedInsight
		if err := rows.Scan(
			&idStr, &item.Insight.Key, &item.Insight.Title, &item.Insight.Category, &item.Insight.Status,
			&item.Insight.UpdatedAt, &item.Insight.VerifiedAt, &item.AgeDays, &total,
		); err != nil {
			return nil, 0, fmt.Errorf("scan audit aged insight: %w", err)
		}
		var err error
		item.Insight.ID, err = uuid.Parse(idStr)
		if err != nil {
			return nil, 0, fmt.Errorf("parse audit insight id: %w", err)
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func queryAuditProjectSlugTags(ctx context.Context, db dbtx, projectID uuid.UUID, projectSlug string, limit int) ([]store.AuditInsightRef, int, error) {
	if projectSlug == "" {
		return nil, 0, nil
	}
	rows, err := db.Query(ctx, `
		SELECT id::text, COALESCE(key, ''), COALESCE(title, ''), category, status, updated_at, verified_at,
		       count(*) OVER () AS total_count
		FROM insights
		WHERE project_id = $1
		  AND deleted_at IS NULL
		  AND status = 'active'
		  AND EXISTS (SELECT 1 FROM unnest(tags) AS t WHERE lower(t) = lower($2))
		ORDER BY updated_at DESC, id DESC
		LIMIT $3`,
		projectID, projectSlug, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("audit project slug tags: %w", err)
	}
	defer rows.Close()

	var items []store.AuditInsightRef
	total := 0
	for rows.Next() {
		var idStr string
		var item store.AuditInsightRef
		if err := rows.Scan(
			&idStr, &item.Key, &item.Title, &item.Category, &item.Status,
			&item.UpdatedAt, &item.VerifiedAt, &total,
		); err != nil {
			return nil, 0, fmt.Errorf("scan audit project slug tag: %w", err)
		}
		item.ID, err = uuid.Parse(idStr)
		if err != nil {
			return nil, 0, fmt.Errorf("parse audit insight id: %w", err)
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func queryAuditSingletonTags(ctx context.Context, db dbtx, projectID uuid.UUID, limit int) ([]store.AuditSingletonTag, int, error) {
	rows, err := db.Query(ctx, `
		WITH active_tags AS (
			SELECT DISTINCT t AS tag, id, COALESCE(key, '') AS key, COALESCE(title, '') AS title,
			       category, status, updated_at, verified_at
			FROM insights
			CROSS JOIN LATERAL unnest(tags) AS t
			WHERE project_id = $1
			  AND deleted_at IS NULL
			  AND status = 'active'
		), singletons AS (
			SELECT tag
			FROM active_tags
			GROUP BY tag
			HAVING count(*) = 1
		)
		SELECT a.tag, a.id::text, a.key, a.title, a.category, a.status, a.updated_at, a.verified_at,
		       count(*) OVER () AS total_count
		FROM singletons s
		JOIN active_tags a ON a.tag = s.tag
		ORDER BY a.tag COLLATE "C" ASC
		LIMIT $2`,
		projectID, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("audit singleton tags: %w", err)
	}
	defer rows.Close()

	var items []store.AuditSingletonTag
	total := 0
	for rows.Next() {
		var idStr string
		var item store.AuditSingletonTag
		if err := rows.Scan(
			&item.Tag, &idStr, &item.Insight.Key, &item.Insight.Title, &item.Insight.Category,
			&item.Insight.Status, &item.Insight.UpdatedAt, &item.Insight.VerifiedAt, &total,
		); err != nil {
			return nil, 0, fmt.Errorf("scan audit singleton tag: %w", err)
		}
		item.Insight.ID, err = uuid.Parse(idStr)
		if err != nil {
			return nil, 0, fmt.Errorf("parse audit insight id: %w", err)
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func queryAuditOversizedNotes(ctx context.Context, db dbtx, projectID uuid.UUID, oversizedChars, limit int) ([]store.AuditOversizedNote, int, error) {
	rows, err := db.Query(ctx, `
		SELECT id::text, COALESCE(key, ''), COALESCE(title, ''), category, status, updated_at, verified_at,
		       char_length(content) AS char_length,
		       count(*) OVER () AS total_count
		FROM insights
		WHERE project_id = $1
		  AND deleted_at IS NULL
		  AND status = 'active'
		  AND category NOT IN ('plan', 'analysis')
		  AND char_length(content) > $2
		ORDER BY char_length(content) DESC, id ASC
		LIMIT $3`,
		projectID, oversizedChars, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("audit oversized notes: %w", err)
	}
	defer rows.Close()

	var items []store.AuditOversizedNote
	total := 0
	for rows.Next() {
		var idStr string
		var item store.AuditOversizedNote
		if err := rows.Scan(
			&idStr, &item.Insight.Key, &item.Insight.Title, &item.Insight.Category, &item.Insight.Status,
			&item.Insight.UpdatedAt, &item.Insight.VerifiedAt, &item.CharLength, &total,
		); err != nil {
			return nil, 0, fmt.Errorf("scan audit oversized note: %w", err)
		}
		item.Insight.ID, err = uuid.Parse(idStr)
		if err != nil {
			return nil, 0, fmt.Errorf("parse audit insight id: %w", err)
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

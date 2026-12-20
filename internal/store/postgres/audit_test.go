package postgres_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/wolfeidau/starlogz/internal/store"
)

func TestAuditProjectSignalsBoundsAndIsolation(t *testing.T) {
	st, dsn := newTestStoreAndDSN(t)
	ctx := t.Context()
	u, p := testUserAndProject(t, st, 210)
	_, otherProject := testUserAndProject(t, st, 211)

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	now := databaseNow(t, dsn).UTC()

	// Active insight with broken link, project-slug tag, singleton tag, and oversized body.
	oversized, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "oversized-fact",
		Title:     strPtr("Oversized Fact"),
		Content:   "See [[insight:missing-target]] " + strings.Repeat("x", 1600),
		Tags:      []string{p.Slug, "shared-tag", "only-once"},
		Category:  "fact",
		Source:    "repo",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	// Stale active non-plan insight (verified_at > 90 days ago).
	stale, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "stale-fact",
		Title:     strPtr("Stale Fact"),
		Content:   "Older operational fact.",
		Tags:      []string{"shared-tag"},
		Category:  "fact",
		Source:    "repo",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	// Aging active plan (> 14 days old) with long content (plans must NOT appear in oversized_notes or stale_insights).
	agingPlan, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "aging-plan",
		Title:     strPtr("Aging Active Plan"),
		Content:   strings.Repeat("plan details ", 250),
		Tags:      []string{"shared-tag"},
		Category:  "plan",
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	// Long active analysis must NOT be flagged as oversized.
	_, err = st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "long-analysis",
		Content:   strings.Repeat("analysis body ", 250),
		Tags:      []string{"shared-tag"},
		Category:  "analysis",
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	// Old keyless active insight (> 30 days old).
	oldKeyless, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Content:   "Old append-only note.",
		Tags:      []string{"shared-tag"},
		Category:  "insight",
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	// Archived plan (excluded from active hygiene signals, counted in archived_count).
	archivedPlan, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "done-plan",
		Content:   "Completed plan.",
		Tags:      []string{"archived-singleton"},
		Category:  "plan",
		Status:    store.InsightStatusArchived,
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	// Superseded insight pointing to archived plan (inactive_superseding_key) and another pointing to missing key.
	supersededInactive, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID:    p.ID,
		Key:          "superseded-inactive",
		Content:      "Replaced by archived plan.",
		Category:     "decision",
		Status:       store.InsightStatusSuperseded,
		SupersededBy: strPtr(archivedPlan.Key),
		Source:       "user",
		CreatedBy:    u.ID,
	})
	require.NoError(t, err)

	supersededMissing, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID:    p.ID,
		Key:          "superseded-missing",
		Content:      "Replaced by nonexistent key.",
		Category:     "decision",
		Status:       store.InsightStatusSuperseded,
		SupersededBy: strPtr("nonexistent-key"),
		Source:       "user",
		CreatedBy:    u.ID,
	})
	require.NoError(t, err)

	// Cross-project insight must not leak into p's audit.
	_, err = st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: otherProject.ID,
		Key:       "other-broken",
		Content:   "[[insight:other-missing]]",
		Tags:      []string{"other-singleton"},
		Category:  "fact",
		Source:    "repo",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	// Backdate timestamps deterministically.
	_, err = pool.Exec(ctx, `UPDATE insights SET updated_at = $2, verified_at = $2 WHERE id = $1`, stale.ID, now.Add(-100*24*time.Hour))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE insights SET updated_at = $2, verified_at = $2 WHERE id = $1`, agingPlan.ID, now.Add(-120*24*time.Hour))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE insights SET updated_at = $2, verified_at = $3 WHERE id = $1`, oldKeyless.ID, now.Add(-45*24*time.Hour), now)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE insights SET updated_at = $2, verified_at = $2 WHERE id = $1`, archivedPlan.ID, now.Add(-200*24*time.Hour))
	require.NoError(t, err)

	audit, err := st.AuditProject(ctx, store.AuditProjectParams{
		ProjectID:   p.ID,
		ProjectSlug: p.Slug,
	})
	require.NoError(t, err)

	require.Equal(t, 5, audit.Summary.ActiveCount)
	require.Equal(t, 1, audit.Summary.ArchivedCount)
	require.Equal(t, 2, audit.Summary.SupersededCount)
	require.Equal(t, 7, audit.Summary.KeyedCount)
	require.Equal(t, 1, audit.Summary.UnkeyedCount)

	// Unresolved links include missing_target + inactive_superseding_key + missing_superseding_key.
	require.Equal(t, 3, audit.Summary.UnresolvedLinksTotal)
	require.False(t, audit.UnresolvedLinksTrunc)
	reasons := map[string]string{}
	for _, item := range audit.UnresolvedLinks {
		reasons[item.Source.ID.String()] = item.Reason
	}
	require.Equal(t, store.AuditLinkReasonMissingTarget, reasons[oversized.ID.String()])
	require.Equal(t, store.AuditLinkReasonInactiveSuperseding, reasons[supersededInactive.ID.String()])
	require.Equal(t, store.AuditLinkReasonMissingSupersedingKey, reasons[supersededMissing.ID.String()])

	// Stale insights include stale-fact only (aging plan excluded from stale_insights; oldKeyless has fresh verified_at).
	require.Equal(t, 1, audit.Summary.StaleInsightsTotal)
	require.Len(t, audit.StaleInsights, 1)
	require.Equal(t, stale.ID, audit.StaleInsights[0].Insight.ID)
	require.GreaterOrEqual(t, audit.StaleInsights[0].AgeDays, 99)

	// Aging active plans include agingPlan only (archivedPlan excluded).
	require.Equal(t, 1, audit.Summary.AgingActivePlansTotal)
	require.Len(t, audit.AgingActivePlans, 1)
	require.Equal(t, agingPlan.ID, audit.AgingActivePlans[0].Insight.ID)

	// Tag hygiene: project slug tag and active singleton tags only (archived-singleton excluded).
	require.Equal(t, 1, audit.Summary.ProjectSlugTagTotal)
	require.Len(t, audit.ProjectSlugTagItems, 1)
	require.Equal(t, oversized.ID, audit.ProjectSlugTagItems[0].ID)

	require.Equal(t, 2, audit.Summary.SingletonTagsTotal)
	singletonNames := []string{audit.SingletonTags[0].Tag, audit.SingletonTags[1].Tag}
	require.ElementsMatch(t, []string{p.Slug, "only-once"}, singletonNames)

	// Oversized notes exclude plan and analysis.
	require.Equal(t, 1, audit.Summary.OversizedNotesTotal)
	require.Len(t, audit.OversizedNotes, 1)
	require.Equal(t, oversized.ID, audit.OversizedNotes[0].Insight.ID)
	require.Greater(t, audit.OversizedNotes[0].CharLength, 1500)

	// Old keyless insights.
	require.Equal(t, 1, audit.Summary.OldKeylessTotal)
	require.Len(t, audit.OldKeylessInsights, 1)
	require.Equal(t, oldKeyless.ID, audit.OldKeylessInsights[0].Insight.ID)

	// Bounded limit sets Truncated flag while preserving exact totals.
	bounded, err := st.AuditProject(ctx, store.AuditProjectParams{
		ProjectID:   p.ID,
		ProjectSlug: p.Slug,
		Limit:       1,
	})
	require.NoError(t, err)
	require.Equal(t, 3, bounded.Summary.UnresolvedLinksTotal)
	require.Len(t, bounded.UnresolvedLinks, 1)
	require.True(t, bounded.UnresolvedLinksTrunc)
	require.Equal(t, 2, bounded.Summary.SingletonTagsTotal)
	require.Len(t, bounded.SingletonTags, 1)
	require.True(t, bounded.SingletonTagsTrunc)
}

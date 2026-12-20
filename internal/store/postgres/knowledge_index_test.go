package postgres_test

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/wolfeidau/starlogz/internal/store"
)

func strPtr(v string) *string { return &v }

func TestKnowledgeIndexLifecycleAndValidation(t *testing.T) {
	st := newTestStore(t)
	ctx := t.Context()
	u, p := testUserAndProject(t, st, 200)

	// Invalid category, status, title length, and superseded_by combinations must fail.
	_, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Content: "x", Category: "bogus", CreatedBy: u.ID,
	})
	require.ErrorIs(t, err, store.ErrInvalidInsightCategory)

	_, err = st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Content: "x", Category: "plan", Status: "draft", CreatedBy: u.ID,
	})
	require.ErrorIs(t, err, store.ErrInvalidInsightStatus)

	tooLong := strings.Repeat("a", store.MaxInsightTitleChars+1)
	_, err = st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Content: "x", Title: &tooLong, Category: "plan", CreatedBy: u.ID,
	})
	require.ErrorIs(t, err, store.ErrInvalidInsightTitle)

	_, err = st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Key: "k1", Content: "x", Category: "fact",
		Status: store.InsightStatusActive, SupersededBy: strPtr("k2"), CreatedBy: u.ID,
	})
	require.ErrorIs(t, err, store.ErrInvalidSupersededBy)

	_, err = st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Key: "self-key", Content: "x", Category: "fact",
		Status: store.InsightStatusSuperseded, SupersededBy: strPtr("self-key"), CreatedBy: u.ID,
	})
	require.ErrorIs(t, err, store.ErrInvalidSupersededBy)

	// Create plan and analysis insights with trimmed title.
	plan, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "plan-native-lambda",
		Title:     strPtr("  Native Lambda Migration Plan \t\n"),
		Content:   "Replace Lambda Web Adapter with native Go runtime.",
		Tags:      []string{"lambda", "plan"},
		Category:  "plan",
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, "Native Lambda Migration Plan", plan.Title)
	require.Equal(t, "plan", plan.Category)
	require.Equal(t, store.InsightStatusActive, plan.Status)
	require.Empty(t, plan.SupersededBy)
	require.False(t, plan.VerifiedAt.IsZero())

	analysis, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "analysis-cold-start",
		Title:     strPtr("Cold Start Breakdown"),
		Content:   "SSM fetch takes 160ms on cold start.",
		Category:  "analysis",
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, "analysis", analysis.Category)

	// Supersede with missing target emits non-blocking unresolved_superseding_key warning.
	superseded, err := st.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:        p.OrgID,
		InsightID:    analysis.ID,
		Status:       store.InsightStatusSuperseded,
		SupersededBy: strPtr("missing-replacement"),
		ChangedBy:    u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, store.InsightStatusSuperseded, superseded.Status)
	require.Equal(t, "missing-replacement", superseded.SupersededBy)
	require.Equal(t, []store.InsightLinkWarning{{
		Code:      store.InsightWarningUnresolvedSuperseding,
		TargetKey: "missing-replacement",
	}}, superseded.LinkWarnings)

	// Archive the plan; superseding against an archived target emits inactive_superseding_key.
	archivedPlan, err := st.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:     p.OrgID,
		InsightID: plan.ID,
		Status:    store.InsightStatusArchived,
		ChangedBy: u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, store.InsightStatusArchived, archivedPlan.Status)

	supersededInactive, err := st.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:        p.OrgID,
		InsightID:    analysis.ID,
		SupersededBy: strPtr(plan.Key),
		ChangedBy:    u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, []store.InsightLinkWarning{{
		Code:      store.InsightWarningInactiveSuperseding,
		TargetKey: plan.Key,
	}}, supersededInactive.LinkWarnings)

	// Keyed upsert with omitted Status preserves archived status and title.
	upsertedArchived, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       plan.Key,
		Content:   "Updated archived plan notes.",
		Tags:      []string{"lambda"},
		Category:  "plan",
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, store.InsightStatusArchived, upsertedArchived.Status)
	require.Equal(t, "Native Lambda Migration Plan", upsertedArchived.Title)

	// Clearing title via empty string pointer stores NULL / empty string.
	clearedTitle, err := st.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:     p.OrgID,
		InsightID: plan.ID,
		Title:     strPtr("   "),
		ChangedBy: u.ID,
	})
	require.NoError(t, err)
	require.Empty(t, clearedTitle.Title)

	// Transitioning superseded -> active with omitted SupersededBy clears superseded_by.
	reactivated, err := st.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:     p.OrgID,
		InsightID: analysis.ID,
		Status:    store.InsightStatusActive,
		ChangedBy: u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, store.InsightStatusActive, reactivated.Status)
	require.Empty(t, reactivated.SupersededBy)
	require.Empty(t, reactivated.LinkWarnings)

	// Transitioning superseded -> active while passing non-empty SupersededBy fails.
	_, err = st.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:        p.OrgID,
		InsightID:    analysis.ID,
		Status:       store.InsightStatusActive,
		SupersededBy: strPtr(plan.Key),
		ChangedBy:    u.ID,
	})
	require.ErrorIs(t, err, store.ErrInvalidSupersededBy)
}

func TestKnowledgeIndexVerificationAndRevisions(t *testing.T) {
	st, dsn := newTestStoreAndDSN(t)
	ctx := t.Context()
	u, p := testUserAndProject(t, st, 201)

	created, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "verify-target",
		Title:     strPtr("Initial Title"),
		Content:   "Initial body",
		Tags:      []string{"ops"},
		Category:  "fact",
		Source:    "repo",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	// Backdate updated_at and verified_at so we can observe exact timestamp changes.
	oldTime := time.Date(2026, time.January, 15, 10, 0, 0, 0, time.UTC)
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `UPDATE insights SET updated_at = $2, verified_at = $2 WHERE id = $1`, created.ID, oldTime)
	require.NoError(t, err)

	// Metadata-only update increments revision and preserves verified_at.
	metaUpdated, err := st.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:     p.OrgID,
		InsightID: created.ID,
		Title:     strPtr("Renamed Title"),
		Category:  "analysis",
		Status:    store.InsightStatusArchived,
		ChangedBy: u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 2, metaUpdated.Revision)
	require.Equal(t, "Renamed Title", metaUpdated.Title)
	require.Equal(t, "analysis", metaUpdated.Category)
	require.Equal(t, store.InsightStatusArchived, metaUpdated.Status)
	require.True(t, metaUpdated.VerifiedAt.Equal(oldTime), "metadata-only update must preserve verified_at")

	// Verify-only update enforces expected_revision, updates verified_at, and does not bump revision or updated_at.
	wrongRev := 1
	_, err = st.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:            p.OrgID,
		InsightID:        created.ID,
		Verify:           true,
		ExpectedRevision: &wrongRev,
		ChangedBy:        u.ID,
	})
	var conflict *store.RevisionConflictError
	require.ErrorAs(t, err, &conflict)

	goodRev := 2
	verified, err := st.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:            p.OrgID,
		InsightID:        created.ID,
		Verify:           true,
		ExpectedRevision: &goodRev,
		ChangedBy:        u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 2, verified.Revision)
	require.True(t, verified.UpdatedAt.Equal(metaUpdated.UpdatedAt), "verify-only must not change updated_at")
	require.True(t, verified.VerifiedAt.After(oldTime), "verify-only must advance verified_at")

	// Revision history captures Title, Status, SupersededBy on snapshots, and has only 2 snapshots (no verify snapshot).
	history, err := st.ListInsightHistory(ctx, store.ListInsightHistoryParams{
		ProjectID: p.ID, InsightID: created.ID, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, history.Revisions, 2)
	require.Equal(t, "Renamed Title", history.Revisions[0].Title)
	require.Equal(t, store.InsightStatusArchived, history.Revisions[0].Status)
	require.Equal(t, "analysis", history.Revisions[0].Category)
	require.Equal(t, "Initial Title", history.Revisions[1].Title)
	require.Equal(t, store.InsightStatusActive, history.Revisions[1].Status)

	// Restore revision 1 restores title, status, and category, and advances verified_at.
	_, err = pool.Exec(ctx, `UPDATE insights SET verified_at = $2 WHERE id = $1`, created.ID, oldTime)
	require.NoError(t, err)
	restored, err := st.RestoreInsight(ctx, store.RestoreInsightParams{
		ProjectID:        p.ID,
		InsightID:        created.ID,
		TargetRevision:   1,
		ExpectedRevision: 2,
		ChangedBy:        u.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 3, restored.Revision)
	require.Equal(t, "Initial Title", restored.Title)
	require.Equal(t, store.InsightStatusActive, restored.Status)
	require.Equal(t, "fact", restored.Category)
	require.True(t, restored.VerifiedAt.After(oldTime), "restore must refresh verified_at")
}

func TestKnowledgeIndexLinksAcrossStatuses(t *testing.T) {
	st := newTestStore(t)
	ctx := t.Context()
	u, p := testUserAndProject(t, st, 202)

	plan, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "plan-oauth-cimd",
		Title:     strPtr("OAuth CIMD Plan"),
		Content:   "Detailed rollout plan.",
		Category:  "plan",
		Status:    store.InsightStatusArchived,
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	pitfall, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "cimd-grant-filtering",
		Title:     strPtr("CIMD Grant Filtering"),
		Content:   "Ignore unsupported grant types; see [[insight:plan-oauth-cimd]].",
		Category:  "fact",
		Source:    "repo",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)
	require.Empty(t, pitfall.LinkWarnings, "link to archived keyed insight must resolve")

	detail, err := st.GetInsight(ctx, store.GetInsightParams{
		ProjectID: p.ID, Key: pitfall.Key, RelationLimit: 10,
	})
	require.NoError(t, err)
	require.Len(t, detail.Links, 1)
	require.True(t, detail.Links[0].Resolved)
	require.Equal(t, plan.ID, detail.Links[0].ID)
	require.Equal(t, "OAuth CIMD Plan", detail.Links[0].Title)
	require.Equal(t, store.InsightStatusArchived, detail.Links[0].Status)

	planDetail, err := st.GetInsight(ctx, store.GetInsightParams{
		ProjectID: p.ID, Key: plan.Key, RelationLimit: 10,
	})
	require.NoError(t, err)
	require.Len(t, planDetail.Backlinks, 1)
	require.Equal(t, pitfall.ID, planDetail.Backlinks[0].ID)
	require.Equal(t, "CIMD Grant Filtering", planDetail.Backlinks[0].Title)
	require.Equal(t, store.InsightStatusActive, planDetail.Backlinks[0].Status)
}

func TestWeightedSearchAndPrefixMode(t *testing.T) {
	st := newTestStore(t)
	ctx := t.Context()
	u, p := testUserAndProject(t, st, 203)

	// Key-only match (words absent from body) must be searchable.
	keyHit, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "lambda-coldstart_profile",
		Title:     strPtr("Runtime Startup Breakdown"),
		Content:   "Measured timing breakdown for serverless handler initialization.",
		Category:  "insight",
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	byKey, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "coldstart", QueryMode: store.SearchQueryModeAll,
		TagMode: store.SearchTagModeAll, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, byKey.Hits, 1)
	require.Equal(t, keyHit.ID, byKey.Hits[0].Insight.ID)

	// Short titled insight must outrank a long document mentioning the term only in content.
	longDoc, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "long-background-plan",
		Title:     strPtr("General Architecture Notes"),
		Content:   strings.Repeat("background filler details about infrastructure ", 80) + "zephyrtoken " + strings.Repeat("more context ", 40),
		Category:  "plan",
		Source:    "agent",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	shortNote, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID,
		Key:       "zephyrtoken-pitfall",
		Title:     strPtr("Zephyrtoken Pitfall"),
		Content:   "Always check zephyrtoken expiry before retry.",
		Category:  "fact",
		Source:    "repo",
		CreatedBy: u.ID,
	})
	require.NoError(t, err)

	weighted, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "zephyrtoken", QueryMode: store.SearchQueryModeAll,
		TagMode: store.SearchTagModeAll, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, weighted.Hits, 2)
	require.Equal(t, shortNote.ID, weighted.Hits[0].Insight.ID)
	require.Equal(t, longDoc.ID, weighted.Hits[1].Insight.ID)

	// Prefix mode supports partial typing on hyphenated keys and multi-word queries.
	prefixKey, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "lambda-coldst", QueryMode: store.SearchQueryModePrefix,
		TagMode: store.SearchTagModeAll, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, prefixKey.Hits, 1)
	require.Equal(t, keyHit.ID, prefixKey.Hits[0].Insight.ID)

	prefixMulti, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "runtime start", QueryMode: store.SearchQueryModePrefix,
		TagMode: store.SearchTagModeAll, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, prefixMulti.Hits, 1)
	require.Equal(t, keyHit.ID, prefixMulti.Hits[0].Insight.ID)

	// Prefix mode delegates explicit web syntax (OR, quotes, exclusions).
	webViaPrefix, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "coldstart OR zephyrtoken -background", QueryMode: store.SearchQueryModePrefix,
		TagMode: store.SearchTagModeAll, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, webViaPrefix.Hits, 2)
	for _, hit := range webViaPrefix.Hits {
		require.NotEqual(t, longDoc.ID, hit.Insight.ID)
	}

	// Punctuation-only query in prefix mode returns empty results cleanly.
	punct, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "--- / ...", QueryMode: store.SearchQueryModePrefix,
		TagMode: store.SearchTagModeAll, Limit: 10,
	})
	require.NoError(t, err)
	require.Empty(t, punct.Hits)
}

func TestSearchAndListFiltersAndCompactList(t *testing.T) {
	st := newTestStore(t)
	ctx := t.Context()
	u, p := testUserAndProject(t, st, 204)

	activeFact, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Key: "active-fact", Content: "filterneedle active fact " + strings.Repeat("word ", 50),
		Category: "fact", Source: "repo", CreatedBy: u.ID,
	})
	require.NoError(t, err)

	activeKeylessPlan, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Content: "filterneedle active keyless plan",
		Category: "plan", Source: "agent", CreatedBy: u.ID,
	})
	require.NoError(t, err)

	archivedPlan, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Key: "archived-plan", Content: "filterneedle archived plan",
		Category: "plan", Status: store.InsightStatusArchived, Source: "agent", CreatedBy: u.ID,
	})
	require.NoError(t, err)

	supersededFact, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Key: "old-fact", Content: "filterneedle old superseded fact",
		Category: "fact", Status: store.InsightStatusSuperseded, SupersededBy: strPtr(activeFact.Key), Source: "repo", CreatedBy: u.ID,
	})
	require.NoError(t, err)

	// Default list and search return active rows only.
	defaultList, err := st.ListInsights(ctx, store.ListInsightsParams{ProjectID: p.ID, Limit: 20})
	require.NoError(t, err)
	require.Len(t, defaultList.Insights, 2)

	defaultSearch, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "filterneedle", QueryMode: store.SearchQueryModeAll,
		TagMode: store.SearchTagModeAll, Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, defaultSearch.Hits, 2)

	// Explicit status + category filters work on both list and search.
	archivedOnly, err := st.ListInsights(ctx, store.ListInsightsParams{
		ProjectID: p.ID, Statuses: []string{store.InsightStatusArchived}, Categories: []string{"plan"}, Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, archivedOnly.Insights, 1)
	require.Equal(t, archivedPlan.ID, archivedOnly.Insights[0].ID)

	supersededSearch, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "filterneedle", QueryMode: store.SearchQueryModeAll,
		TagMode: store.SearchTagModeAll, Statuses: []string{store.InsightStatusSuperseded}, Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, supersededSearch.Hits, 1)
	require.Equal(t, supersededFact.ID, supersededSearch.Hits[0].Insight.ID)

	// Keyed filter on ListInsights.
	keyedOnly, err := st.ListInsights(ctx, store.ListInsightsParams{
		ProjectID: p.ID, Keyed: store.InsightKeyedOnly, Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, keyedOnly.Insights, 1)
	require.Equal(t, activeFact.ID, keyedOnly.Insights[0].ID)

	unkeyedOnly, err := st.ListInsights(ctx, store.ListInsightsParams{
		ProjectID: p.ID, Keyed: store.InsightKeyedUnkeyed, Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, unkeyedOnly.Insights, 1)
	require.Equal(t, activeKeylessPlan.ID, unkeyedOnly.Insights[0].ID)

	_, err = st.ListInsights(ctx, store.ListInsightsParams{
		ProjectID: p.ID, Keyed: store.InsightKeyedFilter("invalid"), Limit: 20,
	})
	require.ErrorIs(t, err, store.ErrInvalidKeyedFilter)

	// Keyed filter on SearchInsights.
	keyedSearch, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "filterneedle", QueryMode: store.SearchQueryModeAll,
		TagMode: store.SearchTagModeAll, Keyed: store.InsightKeyedOnly, Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, keyedSearch.Hits, 1)
	require.Equal(t, activeFact.ID, keyedSearch.Hits[0].Insight.ID)

	unkeyedSearch, err := st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "filterneedle", QueryMode: store.SearchQueryModeAll,
		TagMode: store.SearchTagModeAll, Keyed: store.InsightKeyedUnkeyed, Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, unkeyedSearch.Hits, 1)
	require.Equal(t, activeKeylessPlan.ID, unkeyedSearch.Hits[0].Insight.ID)

	_, err = st.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: p.ID, Query: "filterneedle", QueryMode: store.SearchQueryModeAll,
		TagMode: store.SearchTagModeAll, Keyed: store.InsightKeyedFilter("invalid"), Limit: 20,
	})
	require.ErrorIs(t, err, store.ErrInvalidKeyedFilter)

	// Compact list projections omit Content and populate bounded Snippet.
	briefList, err := st.ListInsights(ctx, store.ListInsightsParams{
		ProjectID: p.ID, Keyed: store.InsightKeyedOnly, Projection: store.InsightSearchProjectionBrief, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, briefList.Insights, 1)
	require.Empty(t, briefList.Insights[0].Content)
	require.NotEmpty(t, briefList.Insights[0].Snippet)
	require.LessOrEqual(t, len(briefList.Insights[0].Snippet), store.MaxInsightSearchBriefSnippetBytes)
	require.True(t, utf8.ValidString(briefList.Insights[0].Snippet))
	require.True(t, strings.HasSuffix(briefList.Insights[0].Snippet, "…"))
}

func TestListTagsAndDashboardStatusScoping(t *testing.T) {
	st := newTestStore(t)
	ctx := t.Context()
	u, p := testUserAndProject(t, st, 205)

	active, err := st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Key: "active-one", Content: "active", Tags: []string{"active-tag"},
		Category: "fact", Source: "repo", CreatedBy: u.ID,
	})
	require.NoError(t, err)

	_, err = st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Key: "archived-one", Content: "archived", Tags: []string{"archived-only-tag"},
		Category: "plan", Status: store.InsightStatusArchived, Source: "agent", CreatedBy: u.ID,
	})
	require.NoError(t, err)

	_, err = st.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID: p.ID, Key: "superseded-one", Content: "superseded", Tags: []string{"superseded-only-tag"},
		Category: "decision", Status: store.InsightStatusSuperseded, SupersededBy: strPtr(active.Key), Source: "user", CreatedBy: u.ID,
	})
	require.NoError(t, err)

	tags, err := st.ListTags(ctx, p.ID, 20)
	require.NoError(t, err)
	require.Equal(t, []store.TagCount{{Name: "active-tag", Count: 1}}, tags)

	dash, err := st.GetProjectDashboard(ctx, p.ID, time.UTC)
	require.NoError(t, err)
	require.Equal(t, 1, dash.TotalInsights)
	require.Equal(t, 1, dash.ArchivedCount)
	require.Equal(t, 1, dash.SupersededCount)
	require.Equal(t, []store.CountBucket{{Name: "fact", Count: 1}}, dash.CategoryCounts)
	require.Equal(t, []store.CountBucket{{Name: "active-tag", Count: 1}}, dash.TopTags)
	require.Len(t, dash.RecentInsights, 1)
	require.Equal(t, active.ID, dash.RecentInsights[0].ID)
}

func TestKnowledgeIndexConcurrentIndexesValid(t *testing.T) {
	_, dsn := newTestStoreAndDSN(t)
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	for _, idxName := range []string{"insights_search", "insights_project_status_updated_live"} {
		var valid bool
		err := pool.QueryRow(ctx, `
			SELECT indisvalid
			FROM pg_catalog.pg_index
			WHERE indexrelid = to_regclass($1)`, idxName).Scan(&valid)
		require.NoError(t, err, "index %s must exist", idxName)
		require.True(t, valid, "index %s must be valid", idxName)
	}
}

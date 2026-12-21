package integration_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/starlogz/internal/store"
)

func TestMCPKnowledgeIndexLifecycleVerifyAndFilters(t *testing.T) {
	ctx := t.Context()
	f := newToolFixture(t)
	user := f.makeUser(t, ctx, "knowledge-index-mcp")
	sess := f.connect(t, ctx, f.tokenFor(t, user.ID, "insights:read insights:write"))

	// Write an archived plan and an active pitfall linking to it.
	planRes := callTool(t, ctx, sess, "insight_write", map[string]any{
		"project":  "ki-mcp",
		"key":      "plan-lambda-runtime",
		"title":    "Native Lambda Runtime Plan",
		"content":  "Replace Lambda Web Adapter with native Go runtime handler " + strings.Repeat("details ", 40),
		"tags":     []string{"lambda"},
		"category": "plan",
		"source":   "agent",
		"status":   "archived",
	})
	require.False(t, planRes.IsError, "write plan failed: %s", resultText(t, planRes))
	var planOut struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		Status     string `json:"status"`
		VerifiedAt string `json:"verified_at"`
		Revision   int    `json:"revision"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, planRes)), &planOut))
	require.Equal(t, "Native Lambda Runtime Plan", planOut.Title)
	require.Equal(t, "archived", planOut.Status)
	require.NotEmpty(t, planOut.VerifiedAt)
	require.Equal(t, 1, planOut.Revision)

	pitfallRes := callTool(t, ctx, sess, "insight_write", map[string]any{
		"project":  "ki-mcp",
		"key":      "lambda-coldstart-pitfall",
		"title":    "Cold Start Pitfall",
		"content":  "SSM parameter loading dominates cold start; see [[insight:plan-lambda-runtime]].",
		"tags":     []string{"lambda"},
		"category": "fact",
		"source":   "repo",
	})
	require.False(t, pitfallRes.IsError, "write pitfall failed: %s", resultText(t, pitfallRes))
	var pitfallOut struct {
		ID       string `json:"id"`
		Revision int    `json:"revision"`
		Warnings []any  `json:"warnings"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, pitfallRes)), &pitfallOut))
	require.Empty(t, pitfallOut.Warnings)

	// Keyless active analysis for keyed/category filter tests.
	analysisRes := callTool(t, ctx, sess, "insight_write", map[string]any{
		"project":  "ki-mcp",
		"title":    "Cold Start Trace Analysis",
		"content":  "Init trace confirms Go init is negligible.",
		"category": "analysis",
		"source":   "agent",
	})
	require.False(t, analysisRes.IsError, "write analysis failed: %s", resultText(t, analysisRes))

	// insight_get returns title, status, verified_at, and resolved link title + archived status.
	getRes := callTool(t, ctx, sess, "insight_get", map[string]any{
		"project": "ki-mcp",
		"key":     "lambda-coldstart-pitfall",
	})
	require.False(t, getRes.IsError, "insight_get failed: %s", resultText(t, getRes))
	var getOut struct {
		Insight struct {
			Title      string `json:"title"`
			Status     string `json:"status"`
			VerifiedAt string `json:"verified_at"`
		} `json:"insight"`
		Links []struct {
			TargetKey string `json:"target_key"`
			Resolved  bool   `json:"resolved"`
			Title     string `json:"title"`
			Status    string `json:"status"`
		} `json:"links"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, getRes)), &getOut))
	require.Equal(t, "Cold Start Pitfall", getOut.Insight.Title)
	require.Equal(t, "active", getOut.Insight.Status)
	require.NotEmpty(t, getOut.Insight.VerifiedAt)
	require.Len(t, getOut.Links, 1)
	require.True(t, getOut.Links[0].Resolved)
	require.Equal(t, "Native Lambda Runtime Plan", getOut.Links[0].Title)
	require.Equal(t, "archived", getOut.Links[0].Status)

	// Backdate verified_at and verify without creating a revision.
	oldTime := time.Date(2026, time.January, 10, 0, 0, 0, 0, time.UTC)
	f.execSQL(ctx, t, `UPDATE insights SET verified_at = $2 WHERE id = $1`, pitfallOut.ID, oldTime)

	verifyRes := callTool(t, ctx, sess, "insight_update", map[string]any{
		"id":                pitfallOut.ID,
		"verify":            true,
		"expected_revision": 1,
	})
	require.False(t, verifyRes.IsError, "verify failed: %s", resultText(t, verifyRes))
	var verifyOut struct {
		Revision   int    `json:"revision"`
		VerifiedAt string `json:"verified_at"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, verifyRes)), &verifyOut))
	require.Equal(t, 1, verifyOut.Revision)
	verifiedAt, err := time.Parse(time.RFC3339, verifyOut.VerifiedAt)
	require.NoError(t, err)
	require.True(t, verifiedAt.After(oldTime))

	// Superseding against an archived key emits inactive_superseding_key warning and records snapshot fields.
	supersedeRes := callTool(t, ctx, sess, "insight_update", map[string]any{
		"id":                pitfallOut.ID,
		"status":            "superseded",
		"superseded_by":     "plan-lambda-runtime",
		"expected_revision": 1,
	})
	require.False(t, supersedeRes.IsError, "supersede failed: %s", resultText(t, supersedeRes))
	var supersedeOut struct {
		Status       string `json:"status"`
		SupersededBy string `json:"superseded_by"`
		Revision     int    `json:"revision"`
		Warnings     []struct {
			Code      string `json:"code"`
			TargetKey string `json:"target_key"`
		} `json:"warnings"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, supersedeRes)), &supersedeOut))
	require.Equal(t, "superseded", supersedeOut.Status)
	require.Equal(t, "plan-lambda-runtime", supersedeOut.SupersededBy)
	require.Equal(t, 2, supersedeOut.Revision)
	require.Len(t, supersedeOut.Warnings, 1)
	require.Equal(t, "inactive_superseding_key", supersedeOut.Warnings[0].Code)

	histRes := callTool(t, ctx, sess, "insight_history", map[string]any{
		"project": "ki-mcp",
		"id":      pitfallOut.ID,
	})
	require.False(t, histRes.IsError)
	var histOut struct {
		Revisions []struct {
			Revision     int    `json:"revision"`
			Title        string `json:"title"`
			Status       string `json:"status"`
			SupersededBy string `json:"superseded_by"`
		} `json:"revisions"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, histRes)), &histOut))
	require.Len(t, histOut.Revisions, 2)
	require.Equal(t, "superseded", histOut.Revisions[0].Status)
	require.Equal(t, "plan-lambda-runtime", histOut.Revisions[0].SupersededBy)
	require.Equal(t, "Cold Start Pitfall", histOut.Revisions[0].Title)

	// insight_search with query_mode=prefix and explicit statuses/categories.
	prefixRes := callTool(t, ctx, sess, "insight_search", map[string]any{
		"project":    "ki-mcp",
		"query":      "plan-lambda-runt",
		"query_mode": "prefix",
		"statuses":   []string{"archived"},
		"categories": []string{"plan"},
	})
	require.False(t, prefixRes.IsError, "prefix search failed: %s", resultText(t, prefixRes))
	var searchOut struct {
		Insights []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Status string `json:"status"`
		} `json:"insights"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, prefixRes)), &searchOut))
	require.Len(t, searchOut.Insights, 1)
	require.Equal(t, planOut.ID, searchOut.Insights[0].ID)
	require.Equal(t, "archived", searchOut.Insights[0].Status)

	// insight_list with compact detail=brief and keyed/statuses/categories filters + cursor binding.
	briefListRes := callTool(t, ctx, sess, "insight_list", map[string]any{
		"project":  "ki-mcp",
		"statuses": []string{"active", "archived"},
		"detail":   "brief",
		"limit":    1,
	})
	require.False(t, briefListRes.IsError, "brief list failed: %s", resultText(t, briefListRes))
	var listOut struct {
		Insights []struct {
			ID      string `json:"id"`
			Content string `json:"content"`
			Snippet string `json:"snippet"`
		} `json:"insights"`
		NextCursor string `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, briefListRes)), &listOut))
	require.Len(t, listOut.Insights, 1)
	require.Empty(t, listOut.Insights[0].Content)
	require.NotEmpty(t, listOut.Insights[0].Snippet)
	require.NotEmpty(t, listOut.NextCursor)

	// Changing detail on continuation cursor is allowed; changing statuses fails with invalid_cursor.
	nextStandard := callTool(t, ctx, sess, "insight_list", map[string]any{
		"project":  "ki-mcp",
		"statuses": []string{"archived", "active"},
		"detail":   "standard",
		"limit":    1,
		"cursor":   listOut.NextCursor,
	})
	require.False(t, nextStandard.IsError, "changing detail should keep cursor valid: %s", resultText(t, nextStandard))

	wrongStatusCursor := callTool(t, ctx, sess, "insight_list", map[string]any{
		"project":  "ki-mcp",
		"statuses": []string{"active"},
		"limit":    1,
		"cursor":   listOut.NextCursor,
	})
	require.True(t, wrongStatusCursor.IsError)
	require.Contains(t, resultText(t, wrongStatusCursor), "invalid_cursor")

	unkeyedList := callTool(t, ctx, sess, "insight_list", map[string]any{
		"project": "ki-mcp",
		"keyed":   "unkeyed",
	})
	require.False(t, unkeyedList.IsError)
	var unkeyedOut struct {
		Insights []struct {
			Category string `json:"category"`
		} `json:"insights"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, unkeyedList)), &unkeyedOut))
	require.Len(t, unkeyedOut.Insights, 1)
	require.Equal(t, "analysis", unkeyedOut.Insights[0].Category)
}

func TestUIServiceSearchPrefixSnippetsAndDashboardCounts(t *testing.T) {
	ctx := t.Context()
	f := newToolFixture(t)
	user := f.makeUser(t, ctx, "knowledge-index-ui")
	rawToken := "knowledge-index-ui-session"
	now := time.Now()
	_, err := f.store.CreateWebSession(ctx, store.WebSession{
		TokenHash: store.HashSessionToken(rawToken), UserID: user.ID,
		IdleExpiresAt: now.Add(time.Hour), ExpiresAt: now.Add(2 * time.Hour),
	})
	require.NoError(t, err)
	sess := f.connect(t, ctx, f.tokenFor(t, user.ID, "insights:read insights:write"))

	callTool(t, ctx, sess, "insight_write", map[string]any{
		"project":  "ki-ui",
		"key":      "lambda-coldstart",
		"title":    "Lambda Cold Start",
		"content":  "Lambda startup hits <script>alert(1)</script> and <mark>raw</mark> during init.",
		"tags":     []string{"lambda"},
		"category": "fact",
		"source":   "repo",
	})
	callTool(t, ctx, sess, "insight_write", map[string]any{
		"project":  "ki-ui",
		"key":      "plan-archived",
		"title":    "Archived Plan",
		"content":  "Lambda migration plan details.",
		"category": "plan",
		"status":   "archived",
		"source":   "agent",
	})
	callTool(t, ctx, sess, "insight_write", map[string]any{
		"project":       "ki-ui",
		"key":           "old-decision",
		"content":       "Superseded lambda adapter note.",
		"category":      "decision",
		"status":        "superseded",
		"superseded_by": "lambda-coldstart",
		"source":        "user",
	})

	callTool(t, ctx, sess, "insight_write", map[string]any{
		"project":  "ki-ui",
		"content":  "Keyless lambda coldstart log entry.",
		"category": "insight",
		"source":   "agent",
	})

	// Default UI SearchInsights uses prefix mode, filters to active, and returns sanitized <mark> snippetHtml.
	searchResp := f.uiRequest(t, rawToken, "/starlogz.v1.UIService/SearchInsights", map[string]any{
		"project": "ki-ui",
		"query":   "lambd",
		"keyed":   "keyed",
	})
	require.Equal(t, http.StatusOK, searchResp.StatusCode)
	var searchBody struct {
		Insights []struct {
			Key         string `json:"key"`
			Title       string `json:"title"`
			Status      string `json:"status"`
			VerifiedAt  string `json:"verifiedAt"`
			SnippetHtml string `json:"snippetHtml"`
		} `json:"insights"`
	}
	require.NoError(t, json.NewDecoder(searchResp.Body).Decode(&searchBody))
	_ = searchResp.Body.Close()
	require.Len(t, searchBody.Insights, 1)
	hit := searchBody.Insights[0]
	require.Equal(t, "lambda-coldstart", hit.Key)
	require.Equal(t, "Lambda Cold Start", hit.Title)
	require.Equal(t, "active", hit.Status)
	require.NotEmpty(t, hit.VerifiedAt)
	require.Contains(t, hit.SnippetHtml, "<mark>Lambda</mark>")
	require.NotContains(t, hit.SnippetHtml, "<script>")
	require.NotContains(t, hit.SnippetHtml, "<mark>raw</mark>")

	// Unkeyed search returns only the keyless active hit; invalid keyed returns 400.
	unkeyedSearchResp := f.uiRequest(t, rawToken, "/starlogz.v1.UIService/SearchInsights", map[string]any{
		"project": "ki-ui",
		"query":   "lambd",
		"keyed":   "unkeyed",
	})
	require.Equal(t, http.StatusOK, unkeyedSearchResp.StatusCode)
	var unkeyedSearchBody struct {
		Insights []struct {
			Key string `json:"key"`
		} `json:"insights"`
	}
	require.NoError(t, json.NewDecoder(unkeyedSearchResp.Body).Decode(&unkeyedSearchBody))
	_ = unkeyedSearchResp.Body.Close()
	require.Len(t, unkeyedSearchBody.Insights, 1)
	require.Empty(t, unkeyedSearchBody.Insights[0].Key)

	invalidKeyedResp := f.uiRequest(t, rawToken, "/starlogz.v1.UIService/SearchInsights", map[string]any{
		"project": "ki-ui",
		"query":   "lambd",
		"keyed":   "bogus",
	})
	require.Equal(t, http.StatusBadRequest, invalidKeyedResp.StatusCode)
	_ = invalidKeyedResp.Body.Close()

	// Explicit archived status filter in UI ListInsights returns the archived plan.
	listResp := f.uiRequest(t, rawToken, "/starlogz.v1.UIService/ListInsights", map[string]any{
		"project":    "ki-ui",
		"statuses":   []string{"archived"},
		"categories": []string{"plan"},
		"keyed":      "keyed",
	})
	require.Equal(t, http.StatusOK, listResp.StatusCode)
	var listBody struct {
		Insights []struct {
			Key    string `json:"key"`
			Status string `json:"status"`
		} `json:"insights"`
	}
	require.NoError(t, json.NewDecoder(listResp.Body).Decode(&listBody))
	_ = listResp.Body.Close()
	require.Len(t, listBody.Insights, 1)
	require.Equal(t, "plan-archived", listBody.Insights[0].Key)
	require.Equal(t, "archived", listBody.Insights[0].Status)

	// GetProjectDashboard exposes active total plus archivedCount and supersededCount.
	dashResp := f.uiRequest(t, rawToken, "/starlogz.v1.UIService/GetProjectDashboard", map[string]any{
		"project": "ki-ui",
	})
	require.Equal(t, http.StatusOK, dashResp.StatusCode)
	var dashBody struct {
		TotalInsights   int `json:"totalInsights"`
		ArchivedCount   int `json:"archivedCount"`
		SupersededCount int `json:"supersededCount"`
	}
	require.NoError(t, json.NewDecoder(dashResp.Body).Decode(&dashBody))
	_ = dashResp.Body.Close()
	require.Equal(t, 2, dashBody.TotalInsights)
	require.Equal(t, 1, dashBody.ArchivedCount)
	require.Equal(t, 1, dashBody.SupersededCount)
}

func TestMCPAndUIServiceProjectAudit(t *testing.T) {
	ctx := t.Context()
	f := newToolFixture(t)
	user := f.makeUser(t, ctx, "audit-user")
	otherUser := f.makeUser(t, ctx, "audit-other-user")

	rawToken := "audit-browser-session"
	now := time.Now().UTC()
	_, err := f.store.CreateWebSession(ctx, store.WebSession{
		TokenHash: store.HashSessionToken(rawToken), UserID: user.ID,
		IdleExpiresAt: now.Add(time.Hour), ExpiresAt: now.Add(2 * time.Hour),
	})
	require.NoError(t, err)

	writeSess := f.connect(t, ctx, f.tokenFor(t, user.ID, "insights:read insights:write"))
	readSess := f.connect(t, ctx, f.tokenFor(t, user.ID, "insights:read"))
	otherReadSess := f.connect(t, ctx, f.tokenFor(t, otherUser.ID, "insights:read"))

	secretBody := "SECRET_BODY_SENTINEL_MUST_NOT_APPEAR " + strings.Repeat("details ", 250)
	oversizedRes := callTool(t, ctx, writeSess, "insight_write", map[string]any{
		"project":  "audit-proj",
		"key":      "oversized-note",
		"title":    "Oversized Note",
		"content":  "[[insight:missing-doc]] " + secretBody,
		"tags":     []string{"audit-proj", "solo-tag"},
		"category": "fact",
		"source":   "repo",
	})
	require.False(t, oversizedRes.IsError, "write oversized failed: %s", resultText(t, oversizedRes))
	var oversizedOut struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, oversizedRes)), &oversizedOut))

	planRes := callTool(t, ctx, writeSess, "insight_write", map[string]any{
		"project":  "audit-proj",
		"key":      "old-plan",
		"title":    "Old Active Plan",
		"content":  "Long-running active plan.",
		"category": "plan",
		"source":   "agent",
	})
	require.False(t, planRes.IsError)
	var planOut struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, planRes)), &planOut))

	keylessRes := callTool(t, ctx, writeSess, "insight_write", map[string]any{
		"project":  "audit-proj",
		"content":  "Old keyless entry.",
		"category": "insight",
		"source":   "agent",
	})
	require.False(t, keylessRes.IsError)
	var keylessOut struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, keylessRes)), &keylessOut))

	// Backdate timestamps to trigger stale, aging plan, and old keyless findings.
	f.execSQL(ctx, t, `UPDATE insights SET verified_at = $2 WHERE id = $1`, oversizedOut.ID, now.Add(-120*24*time.Hour))
	f.execSQL(ctx, t, `UPDATE insights SET updated_at = $2, verified_at = $2 WHERE id = $1`, planOut.ID, now.Add(-30*24*time.Hour))
	f.execSQL(ctx, t, `UPDATE insights SET updated_at = $2 WHERE id = $1`, keylessOut.ID, now.Add(-45*24*time.Hour))

	// MCP insight_audit works with read-only scope and never leaks full content.
	mcpRes := callTool(t, ctx, readSess, "insight_audit", map[string]any{
		"project": "audit-proj",
	})
	require.False(t, mcpRes.IsError, "insight_audit failed: %s", resultText(t, mcpRes))
	rawMCP := resultText(t, mcpRes)
	require.NotContains(t, rawMCP, "SECRET_BODY_SENTINEL_MUST_NOT_APPEAR")

	var mcpAudit struct {
		Summary struct {
			ActiveCount           int `json:"active_count"`
			KeyedCount            int `json:"keyed_count"`
			UnkeyedCount          int `json:"unkeyed_count"`
			UnresolvedLinksTotal  int `json:"unresolved_links_total"`
			StaleInsightsTotal    int `json:"stale_insights_total"`
			AgingActivePlansTotal int `json:"aging_active_plans_total"`
			ProjectSlugTagTotal   int `json:"project_slug_tag_total"`
			SingletonTagsTotal    int `json:"singleton_tags_total"`
			OversizedNotesTotal   int `json:"oversized_notes_total"`
			OldKeylessTotal       int `json:"old_keyless_total"`
		} `json:"summary"`
		UnresolvedLinks struct {
			Items []struct {
				TargetKey string `json:"target_key"`
				Reason    string `json:"reason"`
			} `json:"items"`
			Total     int  `json:"total"`
			Truncated bool `json:"truncated"`
		} `json:"unresolved_links"`
	}
	require.NoError(t, json.Unmarshal([]byte(rawMCP), &mcpAudit))
	require.Equal(t, 3, mcpAudit.Summary.ActiveCount)
	require.Equal(t, 2, mcpAudit.Summary.KeyedCount)
	require.Equal(t, 1, mcpAudit.Summary.UnkeyedCount)
	require.Equal(t, 1, mcpAudit.Summary.UnresolvedLinksTotal)
	require.Equal(t, 1, mcpAudit.Summary.StaleInsightsTotal)
	require.Equal(t, 1, mcpAudit.Summary.AgingActivePlansTotal)
	require.Equal(t, 1, mcpAudit.Summary.ProjectSlugTagTotal)
	require.Equal(t, 2, mcpAudit.Summary.SingletonTagsTotal)
	require.Equal(t, 1, mcpAudit.Summary.OversizedNotesTotal)
	require.Equal(t, 1, mcpAudit.Summary.OldKeylessTotal)
	require.Len(t, mcpAudit.UnresolvedLinks.Items, 1)
	require.Equal(t, "missing-doc", mcpAudit.UnresolvedLinks.Items[0].TargetKey)
	require.Equal(t, "missing_target", mcpAudit.UnresolvedLinks.Items[0].Reason)

	// Other user cannot audit another org's project.
	otherRes := callTool(t, ctx, otherReadSess, "insight_audit", map[string]any{
		"project": "audit-proj",
	})
	require.True(t, otherRes.IsError)
	require.Contains(t, resultText(t, otherRes), "not found")

	// Connect GetProjectAudit returns matching signals and enforces bounds.
	uiResp := f.uiRequest(t, rawToken, "/starlogz.v1.UIService/GetProjectAudit", map[string]any{
		"project": "audit-proj",
		"limit":   1,
	})
	require.Equal(t, http.StatusOK, uiResp.StatusCode)
	var uiAudit struct {
		Summary struct {
			ActiveCount        int `json:"activeCount"`
			SingletonTagsTotal int `json:"singletonTagsTotal"`
		} `json:"summary"`
		SingletonTags          []any `json:"singletonTags"`
		SingletonTagsTruncated bool  `json:"singletonTagsTruncated"`
	}
	require.NoError(t, json.NewDecoder(uiResp.Body).Decode(&uiAudit))
	_ = uiResp.Body.Close()
	require.Equal(t, 3, uiAudit.Summary.ActiveCount)
	require.Equal(t, 2, uiAudit.Summary.SingletonTagsTotal)
	require.Len(t, uiAudit.SingletonTags, 1)
	require.True(t, uiAudit.SingletonTagsTruncated)

	badResp := f.uiRequest(t, rawToken, "/starlogz.v1.UIService/GetProjectAudit", map[string]any{
		"project":        "audit-proj",
		"oversizedChars": 50,
	})
	_ = badResp.Body.Close()
	require.Equal(t, http.StatusBadRequest, badResp.StatusCode)
}

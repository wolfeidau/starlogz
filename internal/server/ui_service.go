package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	starlogzv1 "github.com/wolfeidau/starlogz/api/gen/proto/go/starlogz/v1"
	"github.com/wolfeidau/starlogz/internal/insightlinks"
	"github.com/wolfeidau/starlogz/internal/operations"
	"github.com/wolfeidau/starlogz/internal/store"
	"github.com/wolfeidau/starlogz/internal/wideevent"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type webSessionContextKey struct{}

func contextWithWebSession(ctx context.Context, session *store.WebSession) context.Context {
	return context.WithValue(ctx, webSessionContextKey{}, session)
}

func webSessionFromContext(ctx context.Context) (*store.WebSession, bool) {
	session, ok := ctx.Value(webSessionContextKey{}).(*store.WebSession)
	return session, ok && session != nil
}

type uiService struct {
	store     store.Store
	operators operatorAuthorizer
	telemetry operations.Provider
	events    *wideevent.Emitter
	retention time.Duration
}

func newUIService(st store.Store, operators operatorAuthorizer, telemetry operations.Provider, events *wideevent.Emitter, retention time.Duration) *uiService {
	if events == nil {
		events = wideevent.NewNoopEmitter()
	}
	if retention <= 0 {
		retention = 24 * time.Hour
	}
	return &uiService{store: st, operators: operators, telemetry: telemetry, events: events, retention: retention}
}

func (s *uiService) GetSession(ctx context.Context, _ *starlogzv1.GetSessionRequest) (*starlogzv1.GetSessionResponse, error) {
	session, user, _, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return &starlogzv1.GetSessionResponse{
		UserId:       user.ID.String(),
		Login:        user.Login,
		Email:        user.Email,
		DisplayName:  user.DisplayName,
		AvatarUrl:    user.AvatarURL,
		ProfileUrl:   user.ProfileURL,
		IsOperator:   s.operators.Allows(user),
		WebSessionId: session.ID.String(),
	}, nil
}

func (s *uiService) GetOperationsOverview(ctx context.Context, req *starlogzv1.GetOperationsOverviewRequest) (*starlogzv1.GetOperationsOverviewResponse, error) {
	_, user, _, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if !s.operators.Allows(user) {
		return nil, connect.NewError(connect.CodePermissionDenied, "operator access required")
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	overview, err := s.store.GetOperationsOverview(ctx, limit)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("get operations overview: %w", err))
	}
	return &starlogzv1.GetOperationsOverviewResponse{
		ActiveWebSessions: int32Count(overview.ActiveWebSessions),
		ActiveOauthGrants: int32Count(overview.ActiveOAuthGrants),
		RecentWebSessions: toProtoWebSessionSummaries(overview.RecentWebSessions),
		RecentOauthGrants: toProtoOAuthGrantSummaries(overview.RecentOAuthGrants),
		RecentActions:     toProtoOperatorActionSummaries(overview.RecentActions),
	}, nil
}

func (s *uiService) GetOperationsTelemetry(ctx context.Context, _ *starlogzv1.GetOperationsTelemetryRequest) (*starlogzv1.GetOperationsTelemetryResponse, error) {
	_, user, _, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if !s.operators.Allows(user) {
		return nil, connect.NewError(connect.CodePermissionDenied, "operator access required")
	}
	if s.telemetry == nil {
		return &starlogzv1.GetOperationsTelemetryResponse{}, nil
	}
	snapshot, err := s.telemetry.Get(ctx)
	if errors.Is(err, operations.ErrUnavailable) {
		return &starlogzv1.GetOperationsTelemetryResponse{}, nil
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("get operations telemetry: %w", err))
	}
	return toProtoOperationsTelemetry(snapshot), nil
}

func (s *uiService) RevokeOperationsWebSession(ctx context.Context, req *starlogzv1.RevokeOperationsWebSessionRequest) (_ *starlogzv1.RevokeOperationsWebSessionResponse, retErr error) {
	started := time.Now()
	defer func() {
		s.emitOperatorAction(ctx, wideevent.OperatorWebSessionRevokeCompleted, started, retErr)
	}()

	session, user, _, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if !s.operators.Allows(user) {
		return nil, connect.NewError(connect.CodePermissionDenied, "operator access required")
	}
	id, err := uuid.Parse(req.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "valid web session ID required")
	}
	if id == session.ID {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "current web session cannot be revoked")
	}
	if err := s.store.RevokeWebSessionByID(ctx, id, user.ID); err != nil {
		return nil, operatorMutationError("revoke web session", err)
	}
	return &starlogzv1.RevokeOperationsWebSessionResponse{}, nil
}

func (s *uiService) RevokeOperationsOAuthGrant(ctx context.Context, req *starlogzv1.RevokeOperationsOAuthGrantRequest) (_ *starlogzv1.RevokeOperationsOAuthGrantResponse, retErr error) {
	started := time.Now()
	defer func() {
		s.emitOperatorAction(ctx, wideevent.OperatorOAuthGrantRevokeCompleted, started, retErr)
	}()

	_, user, _, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if !s.operators.Allows(user) {
		return nil, connect.NewError(connect.CodePermissionDenied, "operator access required")
	}
	id, err := uuid.Parse(req.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "valid OAuth grant ID required")
	}
	if err := s.store.RevokeOAuthGrantByID(ctx, id, user.ID, time.Now().Add(s.retention)); err != nil {
		return nil, operatorMutationError("revoke OAuth grant", err)
	}
	return &starlogzv1.RevokeOperationsOAuthGrantResponse{}, nil
}

func operatorMutationError(action string, err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return connect.NewError(connect.CodeNotFound, action+": not found").WithCause(err)
	}
	return connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("%s: %w", action, err))
}

func (s *uiService) emitOperatorAction(ctx context.Context, name wideevent.Name, started time.Time, err error) {
	if err == nil {
		s.events.Completion(ctx, name, wideevent.OutcomeSuccess, wideevent.ReasonCompleted, started, nil)
		return
	}
	reason := wideevent.ReasonServerError
	switch connect.CodeOf(err) {
	case connect.CodeUnauthenticated, connect.CodePermissionDenied:
		reason = wideevent.ReasonUnauthorized
	case connect.CodeInvalidArgument, connect.CodeFailedPrecondition:
		reason = wideevent.ReasonInvalidRequest
	case connect.CodeNotFound:
		reason = wideevent.ReasonNotFound
	case connect.CodeResourceExhausted:
		reason = wideevent.ReasonThrottled
	case connect.CodeUnavailable:
		reason = wideevent.ReasonUpstreamError
	}
	s.events.Completion(ctx, name, wideevent.OutcomeFailure, reason, started, nil)
}

func (s *uiService) ListProjects(ctx context.Context, _ *starlogzv1.ListProjectsRequest) (*starlogzv1.ListProjectsResponse, error) {
	_, _, org, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	projects, err := s.store.ListProjects(ctx, org.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("list projects: %w", err))
	}
	return &starlogzv1.ListProjectsResponse{Projects: toProtoProjects(projects)}, nil
}

func (s *uiService) GetProjectDashboard(ctx context.Context, req *starlogzv1.GetProjectDashboardRequest) (*starlogzv1.GetProjectDashboardResponse, error) {
	_, _, org, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	project, err := s.projectBySlug(ctx, org.ID, req.GetProject())
	if err != nil {
		return nil, err
	}
	loc := time.UTC
	if tz := req.GetTimeZone(); tz != "" {
		// "Local" is a Go alias Postgres does not recognise.
		if loc, err = time.LoadLocation(tz); err != nil || tz == "Local" {
			return nil, connect.Errorf(connect.CodeInvalidArgument, "invalid time_zone %q", tz)
		}
	}
	dashboard, err := s.store.GetProjectDashboard(ctx, project.ID, loc)
	if errors.Is(err, store.ErrInvalidTimeZone) {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "invalid time_zone %q", req.GetTimeZone())
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("get project dashboard: %w", err))
	}
	recentInsights, err := toProtoInsights(dashboard.RecentInsights, project.Slug)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
	return &starlogzv1.GetProjectDashboardResponse{
		Project:         toProtoProject(project),
		TotalInsights:   int32Count(dashboard.TotalInsights),
		ArchivedCount:   int32Count(dashboard.ArchivedCount),
		SupersededCount: int32Count(dashboard.SupersededCount),
		CategoryCounts:  toProtoCountBuckets(dashboard.CategoryCounts),
		SourceCounts:    toProtoCountBuckets(dashboard.SourceCounts),
		TopTags:         toProtoCountBuckets(dashboard.TopTags),
		RecentActivity:  toProtoActivityBuckets(dashboard.RecentActivity),
		RecentInsights:  recentInsights,
	}, nil
}

func resolveProtoAuditBound(value *int32, defaultVal, minVal, maxVal int, name string) (int, error) {
	if value == nil {
		return defaultVal, nil
	}
	v := int(*value)
	if v < minVal || v > maxVal {
		return 0, connect.Errorf(connect.CodeInvalidArgument, "%s must be between %d and %d", name, minVal, maxVal)
	}
	return v, nil
}

func (s *uiService) GetProjectAudit(ctx context.Context, req *starlogzv1.GetProjectAuditRequest) (*starlogzv1.GetProjectAuditResponse, error) {
	_, _, org, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	staleDays, err := resolveProtoAuditBound(req.StaleDays, store.DefaultAuditStaleDays, 1, store.MaxAuditStaleDays, "stale_days")
	if err != nil {
		return nil, err
	}
	activePlanDays, err := resolveProtoAuditBound(req.ActivePlanDays, store.DefaultAuditActivePlanDays, 1, store.MaxAuditActivePlanDays, "active_plan_days")
	if err != nil {
		return nil, err
	}
	oversizedChars, err := resolveProtoAuditBound(req.OversizedChars, store.DefaultAuditOversizedChars, store.MinAuditOversizedChars, store.MaxAuditOversizedChars, "oversized_chars")
	if err != nil {
		return nil, err
	}
	oldKeylessDays, err := resolveProtoAuditBound(req.OldKeylessDays, store.DefaultAuditOldKeylessDays, 1, store.MaxAuditOldKeylessDays, "old_keyless_days")
	if err != nil {
		return nil, err
	}
	limit, err := resolveProtoAuditBound(req.Limit, store.DefaultAuditLimit, 1, store.MaxAuditLimit, "limit")
	if err != nil {
		return nil, err
	}
	project, err := s.projectBySlug(ctx, org.ID, req.GetProject())
	if err != nil {
		return nil, err
	}
	audit, err := s.store.AuditProject(ctx, store.AuditProjectParams{
		ProjectID:      project.ID,
		ProjectSlug:    project.Slug,
		StaleDays:      staleDays,
		ActivePlanDays: activePlanDays,
		OversizedChars: oversizedChars,
		OldKeylessDays: oldKeylessDays,
		Limit:          limit,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("audit project: %w", err))
	}
	return toProtoProjectAudit(audit), nil
}

func (s *uiService) ListInsights(ctx context.Context, req *starlogzv1.ListInsightsRequest) (*starlogzv1.ListInsightsResponse, error) {
	_, _, org, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	project, err := s.projectBySlug(ctx, org.ID, req.GetProject())
	if err != nil {
		return nil, err
	}
	statuses, err := parseInsightStatuses(req.GetStatuses())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	categories, err := parseInsightCategories(req.GetCategories())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	keyed, err := parseInsightKeyedFilter(req.GetKeyed())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	after, err := decodeInsightListCursor(req.GetCursor(), project.ID, req.GetTag(), statuses, categories, keyed)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errInvalidCursor.Error())
	}
	page, err := s.store.ListInsights(ctx, store.ListInsightsParams{
		ProjectID: project.ID, Tag: req.GetTag(), Statuses: statuses, Categories: categories,
		Keyed: keyed, Limit: limit, After: after,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("list insights: %w", err))
	}
	protoInsights, err := toProtoInsights(page.Insights, project.Slug)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
	response := &starlogzv1.ListInsightsResponse{Insights: protoInsights}
	if page.NextCursor != nil {
		response.NextCursor, err = encodeInsightListCursor(project.ID, req.GetTag(), statuses, categories, keyed, page.NextCursor)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("encode next cursor: %w", err))
		}
	}
	return response, nil
}

func (s *uiService) SearchInsights(ctx context.Context, req *starlogzv1.SearchInsightsRequest) (*starlogzv1.SearchInsightsResponse, error) {
	_, _, org, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	project, err := s.projectBySlug(ctx, org.ID, req.GetProject())
	if err != nil {
		return nil, err
	}
	queryMode := store.SearchQueryMode(req.GetQueryMode())
	switch queryMode {
	case "":
		queryMode = store.SearchQueryModePrefix
	case store.SearchQueryModeAll, store.SearchQueryModeWeb, store.SearchQueryModePrefix:
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "query_mode must be all, web, or prefix")
	}
	statuses, err := parseInsightStatuses(req.GetStatuses())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	categories, err := parseInsightCategories(req.GetCategories())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	keyed, err := parseInsightKeyedFilter(req.GetKeyed())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	query := req.GetQuery()
	if query == "" {
		if req.GetCursor() != "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errInvalidCursor.Error())
		}
		return &starlogzv1.SearchInsightsResponse{}, nil
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	tags := canonicalSearchTags(req.GetTags())
	after, err := decodeInsightSearchCursor(req.GetCursor(), project.ID, query, queryMode, tags, store.SearchTagModeAll, nil, statuses, categories, keyed)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errInvalidCursor.Error())
	}
	page, err := s.store.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: project.ID, Query: query, QueryMode: queryMode,
		Tags: tags, TagMode: store.SearchTagModeAll, Statuses: statuses, Categories: categories,
		Keyed: keyed, Limit: limit, After: after, HighlightSnippet: true,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("search insights: %w", err))
	}
	protoInsights := make([]*starlogzv1.Insight, len(page.Hits))
	for i, hit := range page.Hits {
		protoInsights[i], err = toProtoInsight(hit.Insight, project.Slug)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
		}
		protoInsights[i].SnippetHtml = insightlinks.RenderSearchSnippet(hit.Snippet)
	}
	response := &starlogzv1.SearchInsightsResponse{Insights: protoInsights}
	if page.NextCursor != nil {
		response.NextCursor, err = encodeInsightSearchCursor(project.ID, query, queryMode, tags, store.SearchTagModeAll, nil, statuses, categories, keyed, page.NextCursor)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("encode next cursor: %w", err))
		}
	}
	return response, nil
}

func (s *uiService) GetInsight(ctx context.Context, req *starlogzv1.GetInsightRequest) (*starlogzv1.GetInsightResponse, error) {
	_, _, org, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	relationLimit := 50
	if req.RelationLimit != nil {
		relationLimit = int(req.GetRelationLimit())
		if relationLimit < 1 || relationLimit > 100 {
			return nil, connect.NewError(connect.CodeInvalidArgument, "relation_limit must be between 1 and 100")
		}
	}
	params := store.GetInsightParams{RelationLimit: relationLimit}
	switch selector := req.GetSelector().(type) {
	case *starlogzv1.GetInsightRequest_Id:
		if selector.Id == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, "id must not be empty")
		}
		params.InsightID, err = uuid.Parse(selector.Id)
		if err != nil {
			return nil, connect.Errorf(connect.CodeInvalidArgument, "invalid insight ID: %v", err)
		}
	case *starlogzv1.GetInsightRequest_Key:
		if selector.Key == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, "key must not be empty")
		}
		params.Key = selector.Key
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "exactly one of id or key is required")
	}
	project, err := s.projectBySlug(ctx, org.ID, req.GetProject())
	if err != nil {
		return nil, err
	}
	params.ProjectID = project.ID
	detail, err := s.store.GetInsight(ctx, params)
	if errors.Is(err, store.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, "insight not found")
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("get insight: %w", err))
	}
	insight, err := toProtoInsight(detail.Insight, project.Slug)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
	links := make([]*starlogzv1.InsightReference, len(detail.Links))
	for i, link := range detail.Links {
		links[i] = &starlogzv1.InsightReference{TargetKey: link.TargetKey, Resolved: link.Resolved}
		if link.Resolved {
			links[i].Id = link.ID.String()
			links[i].Title = link.Title
			links[i].Category = link.Category
			links[i].Status = link.Status
			links[i].UpdatedAt = timestamppb.New(link.UpdatedAt)
		}
	}
	backlinks := make([]*starlogzv1.InsightReference, len(detail.Backlinks))
	for i, backlink := range detail.Backlinks {
		backlinks[i] = &starlogzv1.InsightReference{
			Id: backlink.ID.String(), Key: backlink.Key, Title: backlink.Title,
			Category: backlink.Category, Status: backlink.Status,
			UpdatedAt: timestamppb.New(backlink.UpdatedAt),
		}
	}
	return &starlogzv1.GetInsightResponse{
		Insight: insight, Links: links, Backlinks: backlinks,
		LinkCount: int32Count(detail.LinkCount), BacklinkCount: int32Count(detail.BacklinkCount),
		LinksTruncated: detail.LinksTruncated, BacklinksTruncated: detail.BacklinksTruncated,
	}, nil
}

func (s *uiService) ListInsightHistory(ctx context.Context, req *starlogzv1.ListInsightHistoryRequest) (*starlogzv1.ListInsightHistoryResponse, error) {
	_, _, org, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	project, err := s.projectBySlug(ctx, org.ID, req.GetProject())
	if err != nil {
		return nil, err
	}
	insightID, err := uuid.Parse(req.GetId())
	if err != nil {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "invalid insight ID: %v", err)
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	after, err := decodeInsightHistoryCursor(req.GetCursor(), project.ID, insightID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errInvalidCursor.Error())
	}
	page, err := s.store.ListInsightHistory(ctx, store.ListInsightHistoryParams{
		ProjectID: project.ID, InsightID: insightID, Limit: limit, After: after,
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, "insight not found")
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("list insight history: %w", err))
	}
	revisions, err := toProtoInsightRevisions(page.Revisions, project.Slug)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
	response := &starlogzv1.ListInsightHistoryResponse{
		InsightId: page.InsightID.String(), Key: page.Key, CurrentRevision: int32Count(page.CurrentRevision),
		Deleted: page.DeletedAt != nil, Revisions: revisions,
	}
	if page.NextCursor != nil {
		response.NextCursor, err = encodeInsightHistoryCursor(project.ID, insightID, page.NextCursor)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("encode next cursor: %w", err))
		}
	}
	return response, nil
}

func (s *uiService) ListTags(ctx context.Context, req *starlogzv1.ListTagsRequest) (*starlogzv1.ListTagsResponse, error) {
	_, _, org, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	project, err := s.projectBySlug(ctx, org.ID, req.GetProject())
	if err != nil {
		return nil, err
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	tags, err := s.store.ListTags(ctx, project.ID, limit)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("list tags: %w", err))
	}
	return &starlogzv1.ListTagsResponse{Tags: toProtoTagCounts(tags)}, nil
}

func (s *uiService) resolve(ctx context.Context) (*store.WebSession, *store.User, *store.Org, error) {
	if s.store == nil {
		return nil, nil, nil, connect.NewError(connect.CodeFailedPrecondition, "database not configured")
	}
	session, ok := webSessionFromContext(ctx)
	if !ok {
		return nil, nil, nil, connect.NewError(connect.CodeUnauthenticated, "missing session")
	}
	user, err := s.store.GetUserByID(ctx, session.UserID)
	if err != nil {
		return nil, nil, nil, sessionLookupError(fmt.Errorf("get user: %w", err))
	}
	org, err := s.store.GetPersonalOrgByUserID(ctx, user.ID)
	if err != nil {
		return nil, nil, nil, sessionLookupError(fmt.Errorf("get personal org: %w", err))
	}
	return session, user, org, nil
}

// Only a missing user or org invalidates the session; other store failures must surface as internal.
func sessionLookupError(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return connect.NewError(connect.CodeUnauthenticated, "session invalid").WithCause(err)
	}
	return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
}

func (s *uiService) projectBySlug(ctx context.Context, orgID uuid.UUID, slug string) (*store.Project, error) {
	if slug == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "project is required")
	}
	project, err := s.store.GetProjectBySlug(ctx, orgID, slug)
	if errors.Is(err, store.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, "project not found")
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "internal error").WithCause(fmt.Errorf("get project: %w", err))
	}
	return project, nil
}

func toProtoProjects(projects []*store.Project) []*starlogzv1.Project {
	out := make([]*starlogzv1.Project, len(projects))
	for i, p := range projects {
		out[i] = toProtoProject(p)
	}
	return out
}

func toProtoProject(p *store.Project) *starlogzv1.Project {
	if p == nil {
		return nil
	}
	return &starlogzv1.Project{
		Id:        p.ID.String(),
		Slug:      p.Slug,
		Name:      p.Name,
		CreatedAt: timestamppb.New(p.CreatedAt),
	}
}

func toProtoInsights(insights []*store.Insight, project string) ([]*starlogzv1.Insight, error) {
	out := make([]*starlogzv1.Insight, len(insights))
	for i, in := range insights {
		var err error
		out[i], err = toProtoInsight(in, project)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func toProtoInsight(in *store.Insight, project string) (*starlogzv1.Insight, error) {
	rendered, err := insightlinks.Render(in.Content, project)
	if err != nil {
		return nil, fmt.Errorf("render insight %s: %w", in.ID, err)
	}
	out := &starlogzv1.Insight{
		Id: in.ID.String(), Key: in.Key, Title: in.Title, Content: in.Content, Tags: in.Tags,
		Category: in.Category, Source: in.Source, Status: in.Status, SupersededBy: in.SupersededBy,
		CreatedAt: timestamppb.New(in.CreatedAt), UpdatedAt: timestamppb.New(in.UpdatedAt),
		RenderedHtml: rendered, Revision: int32Count(in.Revision),
	}
	if !in.VerifiedAt.IsZero() {
		out.VerifiedAt = timestamppb.New(in.VerifiedAt)
	}
	return out, nil
}

func toProtoInsightRevisions(revisions []*store.InsightRevision, project string) ([]*starlogzv1.InsightRevision, error) {
	out := make([]*starlogzv1.InsightRevision, len(revisions))
	for i, revision := range revisions {
		rendered, err := insightlinks.Render(revision.Content, project)
		if err != nil {
			return nil, fmt.Errorf("render insight %s revision %d: %w", revision.InsightID, revision.Revision, err)
		}
		out[i] = &starlogzv1.InsightRevision{
			Revision: int32Count(revision.Revision), Operation: revision.Operation, Key: revision.Key,
			Title: revision.Title, Content: revision.Content, Tags: revision.Tags, Category: revision.Category,
			Source: revision.Source, Status: revision.Status, SupersededBy: revision.SupersededBy,
			ChangedAt: timestamppb.New(revision.ChangedAt), RenderedHtml: rendered,
		}
		if revision.DeletedAt != nil {
			out[i].DeletedAt = timestamppb.New(*revision.DeletedAt)
		}
		if revision.ChangedBy != nil {
			out[i].ChangedBy = revision.ChangedBy.String()
		}
	}
	return out, nil
}

func toProtoCountBuckets(buckets []store.CountBucket) []*starlogzv1.CountBucket {
	out := make([]*starlogzv1.CountBucket, len(buckets))
	for i, b := range buckets {
		out[i] = &starlogzv1.CountBucket{Name: b.Name, Count: int32Count(b.Count)}
	}
	return out
}

func toProtoTagCounts(tags []store.TagCount) []*starlogzv1.CountBucket {
	out := make([]*starlogzv1.CountBucket, len(tags))
	for i, t := range tags {
		out[i] = &starlogzv1.CountBucket{Name: t.Name, Count: int32Count(t.Count)}
	}
	return out
}

func toProtoActivityBuckets(buckets []store.ActivityBucket) []*starlogzv1.ActivityBucket {
	out := make([]*starlogzv1.ActivityBucket, len(buckets))
	for i, b := range buckets {
		out[i] = &starlogzv1.ActivityBucket{Date: b.Date, Count: int32Count(b.Count)}
	}
	return out
}

func toProtoWebSessionSummaries(summaries []*store.WebSessionSummary) []*starlogzv1.WebSessionSummary {
	out := make([]*starlogzv1.WebSessionSummary, len(summaries))
	for i, summary := range summaries {
		out[i] = &starlogzv1.WebSessionSummary{
			Id: summary.ID.String(), UserId: summary.UserID.String(), Login: summary.Login,
			DisplayName: summary.DisplayName, CreatedAt: timestamppb.New(summary.CreatedAt),
			LastSeenAt: timestamppb.New(summary.LastSeenAt), IdleExpiresAt: timestamppb.New(summary.IdleExpiresAt),
			ExpiresAt: timestamppb.New(summary.ExpiresAt), Active: summary.Active,
		}
		if summary.RevokedAt != nil {
			out[i].RevokedAt = timestamppb.New(*summary.RevokedAt)
		}
	}
	return out
}

func toProtoOAuthGrantSummaries(summaries []*store.OAuthGrantSummary) []*starlogzv1.OAuthGrantSummary {
	out := make([]*starlogzv1.OAuthGrantSummary, len(summaries))
	for i, summary := range summaries {
		out[i] = &starlogzv1.OAuthGrantSummary{
			Id: summary.ID.String(), UserId: summary.UserID.String(), Login: summary.Login, DisplayName: summary.DisplayName,
			ClientId: summary.ClientID, ClientName: summary.ClientName, Scope: summary.Scope,
			JwtExpiresAt:          timestamppb.New(summary.JWTExpiresAt),
			RefreshTokenExpiresAt: timestamppb.New(summary.RefreshTokenExpires),
			UpdatedAt:             timestamppb.New(summary.UpdatedAt), Active: summary.Active,
		}
	}
	return out
}

func toProtoOperatorActionSummaries(summaries []*store.OperatorActionSummary) []*starlogzv1.OperatorActionSummary {
	out := make([]*starlogzv1.OperatorActionSummary, len(summaries))
	for i, summary := range summaries {
		out[i] = &starlogzv1.OperatorActionSummary{
			Id: summary.ID.String(), ActorUserId: summary.ActorUserID.String(),
			ActorLogin: summary.ActorLogin, ActorDisplayName: summary.ActorDisplayName,
			Action: summary.Action, TargetId: summary.TargetID.String(),
			TargetUserId: summary.TargetUserID.String(), TargetLogin: summary.TargetLogin,
			TargetDisplayName: summary.TargetDisplayName, TargetClientId: summary.TargetClientID,
			CreatedAt: timestamppb.New(summary.CreatedAt),
		}
	}
	return out
}

func toProtoOperationsTelemetry(snapshot *operations.Snapshot) *starlogzv1.GetOperationsTelemetryResponse {
	if snapshot == nil {
		return &starlogzv1.GetOperationsTelemetryResponse{}
	}
	response := &starlogzv1.GetOperationsTelemetryResponse{
		Available:                 true,
		GeneratedAt:               timestamppb.New(snapshot.GeneratedAt),
		WindowStartedAt:           timestamppb.New(snapshot.WindowStartedAt),
		WindowEndedAt:             timestamppb.New(snapshot.WindowEndedAt),
		TotalToolCalls:            int32Count(snapshot.TotalToolCalls),
		FailedToolCalls:           int32Count(snapshot.FailedToolCalls),
		P95ToolDurationMs:         snapshot.P95ToolDurationMS,
		SuccessfulDashboardLogins: int32Count(snapshot.SuccessfulDashboardLogins),
		ToolSeries:                make([]*starlogzv1.OperationsTimeBucket, len(snapshot.ToolSeries)),
		Tools:                     make([]*starlogzv1.OperationsToolAggregate, len(snapshot.Tools)),
		OauthFlows:                make([]*starlogzv1.OperationsFlowAggregate, len(snapshot.OAuthFlows)),
		OauthFailures:             make([]*starlogzv1.OperationsFailureAggregate, len(snapshot.OAuthFailures)),
	}
	for i, bucket := range snapshot.ToolSeries {
		response.ToolSeries[i] = &starlogzv1.OperationsTimeBucket{
			StartedAt: timestamppb.New(bucket.StartedAt),
			Success:   int32Count(bucket.Success),
			Failure:   int32Count(bucket.Failure),
		}
	}
	for i, tool := range snapshot.Tools {
		response.Tools[i] = &starlogzv1.OperationsToolAggregate{
			Tool: tool.Tool, Calls: int32Count(tool.Calls), Failures: int32Count(tool.Failures),
		}
	}
	for i, flow := range snapshot.OAuthFlows {
		response.OauthFlows[i] = &starlogzv1.OperationsFlowAggregate{
			EventName: flow.EventName, Success: int32Count(flow.Success), Failure: int32Count(flow.Failure),
		}
	}
	for i, failure := range snapshot.OAuthFailures {
		response.OauthFailures[i] = &starlogzv1.OperationsFailureAggregate{
			EventName: failure.EventName, Reason: failure.Reason, Count: int32Count(failure.Count),
		}
	}
	return response
}

func toProtoAuditInsightRef(ref store.AuditInsightRef) *starlogzv1.AuditInsightRef {
	out := &starlogzv1.AuditInsightRef{
		Id:        ref.ID.String(),
		Key:       ref.Key,
		Title:     ref.Title,
		Category:  ref.Category,
		Status:    ref.Status,
		UpdatedAt: timestamppb.New(ref.UpdatedAt),
	}
	if !ref.VerifiedAt.IsZero() {
		out.VerifiedAt = timestamppb.New(ref.VerifiedAt)
	}
	return out
}

func toProtoAuditAgedInsights(items []store.AuditAgedInsight) []*starlogzv1.AuditAgedInsight {
	out := make([]*starlogzv1.AuditAgedInsight, len(items))
	for i, item := range items {
		out[i] = &starlogzv1.AuditAgedInsight{
			Insight: toProtoAuditInsightRef(item.Insight),
			AgeDays: int32Count(item.AgeDays),
		}
	}
	return out
}

func toProtoProjectAudit(audit *store.ProjectAudit) *starlogzv1.GetProjectAuditResponse {
	links := make([]*starlogzv1.AuditUnresolvedLink, len(audit.UnresolvedLinks))
	for i, item := range audit.UnresolvedLinks {
		links[i] = &starlogzv1.AuditUnresolvedLink{
			Source:    toProtoAuditInsightRef(item.Source),
			TargetKey: item.TargetKey,
			Reason:    item.Reason,
		}
	}
	slugRefs := make([]*starlogzv1.AuditInsightRef, len(audit.ProjectSlugTagItems))
	for i, ref := range audit.ProjectSlugTagItems {
		slugRefs[i] = toProtoAuditInsightRef(ref)
	}
	singletons := make([]*starlogzv1.AuditSingletonTag, len(audit.SingletonTags))
	for i, item := range audit.SingletonTags {
		singletons[i] = &starlogzv1.AuditSingletonTag{
			Tag:     item.Tag,
			Insight: toProtoAuditInsightRef(item.Insight),
		}
	}
	oversized := make([]*starlogzv1.AuditOversizedNote, len(audit.OversizedNotes))
	for i, item := range audit.OversizedNotes {
		oversized[i] = &starlogzv1.AuditOversizedNote{
			Insight:    toProtoAuditInsightRef(item.Insight),
			CharLength: int32Count(item.CharLength),
		}
	}
	return &starlogzv1.GetProjectAuditResponse{
		Summary: &starlogzv1.AuditProjectSummary{
			ActiveCount:           int32Count(audit.Summary.ActiveCount),
			ArchivedCount:         int32Count(audit.Summary.ArchivedCount),
			SupersededCount:       int32Count(audit.Summary.SupersededCount),
			KeyedCount:            int32Count(audit.Summary.KeyedCount),
			UnkeyedCount:          int32Count(audit.Summary.UnkeyedCount),
			UnresolvedLinksTotal:  int32Count(audit.Summary.UnresolvedLinksTotal),
			StaleInsightsTotal:    int32Count(audit.Summary.StaleInsightsTotal),
			AgingActivePlansTotal: int32Count(audit.Summary.AgingActivePlansTotal),
			ProjectSlugTagTotal:   int32Count(audit.Summary.ProjectSlugTagTotal),
			SingletonTagsTotal:    int32Count(audit.Summary.SingletonTagsTotal),
			OversizedNotesTotal:   int32Count(audit.Summary.OversizedNotesTotal),
			OldKeylessTotal:       int32Count(audit.Summary.OldKeylessTotal),
		},
		UnresolvedLinks:           links,
		UnresolvedLinksTruncated:  audit.UnresolvedLinksTrunc,
		StaleInsights:             toProtoAuditAgedInsights(audit.StaleInsights),
		StaleInsightsTruncated:    audit.StaleInsightsTrunc,
		AgingActivePlans:          toProtoAuditAgedInsights(audit.AgingActivePlans),
		AgingActivePlansTruncated: audit.AgingActivePlansTrunc,
		ProjectSlugTagInsights:    slugRefs,
		ProjectSlugTagTruncated:   audit.ProjectSlugTagTrunc,
		SingletonTags:             singletons,
		SingletonTagsTruncated:    audit.SingletonTagsTrunc,
		OversizedNotes:            oversized,
		OversizedNotesTruncated:   audit.OversizedNotesTrunc,
		OldKeylessInsights:        toProtoAuditAgedInsights(audit.OldKeylessInsights),
		OldKeylessTruncated:       audit.OldKeylessTrunc,
	}
}

func int32Count(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < 0 {
		return 0
	}
	return int32(n)
}

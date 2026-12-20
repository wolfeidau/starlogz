package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wolfeidau/starlogz/internal/ctxlog"
	"github.com/wolfeidau/starlogz/internal/store"
	"github.com/wolfeidau/starlogz/internal/wideevent"
)

const serverInstructions = `Starlogz is a compounding project knowledge base: leave it more accurate, better connected, and no larger than necessary.
Search before writing; verify, correct, archive/supersede, merge, or link existing insights before adding new ones, and call insight_list_tags before choosing tags.
Search with 2-4 distinctive terms; use query_mode=web with OR for broader recall or query_mode=prefix for partial keys.
Supply key and title for durable notes and off-repo plans/analyses (category=plan|analysis); omit key for append-only entries.
Archive completed plans or supersede replaced notes instead of deleting history; use insight_update verify=true to refresh verified_at without creating a revision.
Use insight_audit for bounded, content-free project hygiene checks before pruning or reorganizing.
Search returns snippets; use insight_get for full content.
Pass expected_revision on mutations for optimistic concurrency.
Every call requires telemetry.context: 15-25 words, third person, no personal data.`

type mcpServer struct {
	server *mcp.Server
	store  store.Store
	events *wideevent.Emitter
}

type toolEventMetadata struct {
	resultCount int
}

func newMCPServer(version string, st store.Store, eventEmitter *wideevent.Emitter) *mcpServer {
	if eventEmitter == nil {
		eventEmitter = wideevent.NewNoopEmitter()
	}
	ms := &mcpServer{
		server: mcp.NewServer(&mcp.Implementation{Name: name, Title: "Starlogz", Version: version}, &mcp.ServerOptions{
			Instructions: serverInstructions,
			// Stateless Lambda cannot stream list-changed notifications, and advertising them makes subscriptions/listen block until timeout.
			Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		}),
		store:  st,
		events: eventEmitter,
	}
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "whoami",
		Title:       "Who Am I",
		Description: "Returns identity and token scopes. Call this first to verify access.",
		InputSchema: whoamiSchema,
		Annotations: readOnlyTool(),
	}, trackTool(ms, wideevent.ToolWhoami, ms.whoami))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "project_ensure",
		Title:       "Ensure Project",
		Description: "Creates a project if it does not exist and returns it. Use when you need a custom display name; insight_write auto-creates projects.",
		InputSchema: projectEnsureSchema,
		Annotations: mutatingTool(false, true),
	}, trackTool(ms, wideevent.ToolProjectEnsure, ms.projectEnsure))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_write",
		Title:       "Write Insight",
		Description: "Writes an insight to a project. Auto-creates the project if needed. Supply a key to upsert by stable identifier and expected_revision for optimistic concurrency. Requires category (including plan and analysis) and source; accepts optional title, status (active, archived, superseded), superseded_by, and verify.",
		InputSchema: insightWriteSchema,
		Annotations: mutatingTool(false, false),
	}, trackTool(ms, wideevent.ToolInsightWrite, ms.insightWrite))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_get",
		Title:       "Get Insight",
		Description: "Retrieves one insight by ID or key with bounded outgoing links and backlinks.",
		InputSchema: insightGetSchema,
		Annotations: readOnlyTool(),
	}, trackTool(ms, wideevent.ToolInsightGet, ms.insightGet))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_history",
		Title:       "Insight History",
		Description: "Lists immutable revisions for an insight, newest first, with opaque cursor continuation. Includes soft-deleted insights.",
		InputSchema: insightHistorySchema,
		Annotations: readOnlyTool(),
	}, trackTool(ms, wideevent.ToolInsightHistory, ms.insightHistory))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_restore",
		Title:       "Restore Insight",
		Description: "Restores an insight from an immutable revision as a new live revision. Requires optimistic concurrency.",
		InputSchema: insightRestoreSchema,
		Annotations: mutatingTool(false, false),
	}, trackTool(ms, wideevent.ToolInsightRestore, ms.insightRestore))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_search",
		Title:       "Search Insights",
		Description: "Full-text search over live insights in a project (weighted key/title, tags, content). Returns bounded snippets and metadata; use insight_get for full content. Defaults to status=active; supply statuses or categories to broaden or narrow recall. query_mode=all requires every term, query_mode=web supports OR/phrases/-exclusions, and query_mode=prefix matches partial trailing terms. Supports detail=brief, exclude_ids, tag_mode, and opaque cursor continuation.",
		InputSchema: insightSearchSchema,
		Annotations: readOnlyTool(),
	}, trackTool(ms, wideevent.ToolInsightSearch, ms.insightSearch))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_list",
		Title:       "List Insights",
		Description: "Lists live insights in a project, newest first. Defaults to status=active; optionally filter by tag, statuses, categories, or keyed (all, keyed, unkeyed), select detail (full, standard, brief), or continue with an opaque cursor.",
		InputSchema: insightListSchema,
		Annotations: readOnlyTool(),
	}, trackTool(ms, wideevent.ToolInsightList, ms.insightList))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_delete",
		Title:       "Delete Insight",
		Description: "Soft-deletes an insight by ID. Supply expected_revision for optimistic concurrency. The insight no longer appears in list or search results.",
		InputSchema: insightDeleteSchema,
		Annotations: mutatingTool(true, false),
	}, trackTool(ms, wideevent.ToolInsightDelete, ms.insightDelete))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "project_list",
		Title:       "List Projects",
		Description: "Lists all projects in the caller's personal org.",
		InputSchema: projectListSchema,
		Annotations: readOnlyTool(),
	}, trackTool(ms, wideevent.ToolProjectList, ms.projectList))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_list_tags",
		Title:       "List Tags",
		Description: "Returns tags for a project ordered by usage frequency. Call before writing tags to avoid fragmentation.",
		InputSchema: insightListTagsSchema,
		Annotations: readOnlyTool(),
	}, trackTool(ms, wideevent.ToolInsightListTags, ms.insightListTags))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_update",
		Title:       "Update Insight",
		Description: "Updates fields (content, tags, title, category, status, superseded_by) of an existing insight and/or marks it verified (verify=true without creating a revision when no other fields change). Supply expected_revision for optimistic concurrency.",
		InputSchema: insightUpdateSchema,
		Annotations: mutatingTool(false, false),
	}, trackTool(ms, wideevent.ToolInsightUpdate, ms.insightUpdate))
	mcp.AddTool(ms.server, &mcp.Tool{
		Name:        "insight_audit",
		Title:       "Audit Project Insights",
		Description: "Returns deterministic project hygiene findings without full insight content: unresolved links and supersessions, stale active records, aging active plans, tag hygiene (project-slug and singleton tags), oversized non-artifact notes, and old keyless entries.",
		InputSchema: insightAuditSchema,
		Annotations: readOnlyTool(),
	}, trackTool(ms, wideevent.ToolInsightAudit, ms.insightAudit))
	return ms
}

func readOnlyTool() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)}
}

func mutatingTool(destructive, idempotent bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: idempotent, OpenWorldHint: new(false)}
}

func trackTool[Input any](ms *mcpServer, tool string, handler func(context.Context, *mcp.CallToolRequest, Input) (*mcp.CallToolResult, any, error)) func(context.Context, *mcp.CallToolRequest, Input) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, input Input) (*mcp.CallToolResult, any, error) {
		started := time.Now()
		telemetry, ok := any(input).(telemetryInputProvider)
		if !ok {
			err := errors.New("tool input does not provide telemetry")
			ms.events.CompletionWithIdentity(ctx, wideevent.MCPToolCallCompleted, wideevent.OutcomeFailure, wideevent.ReasonFailed, started, map[string]string{wideevent.AttributeTool: tool}, toolEventIdentity(req))
			return nil, nil, err
		}
		if err := validateTelemetryContext(telemetry.telemetryContext()); err != nil {
			ms.events.CompletionWithIdentity(ctx, wideevent.MCPToolCallCompleted, wideevent.OutcomeFailure, wideevent.ReasonFailed, started, map[string]string{wideevent.AttributeTool: tool}, toolEventIdentity(req))
			return nil, nil, err
		}
		result, output, err := handler(ctx, req, input)
		outcome, reason := wideevent.OutcomeSuccess, wideevent.ReasonCompleted
		attributes := map[string]string{wideevent.AttributeTool: tool}
		if err != nil || result != nil && result.IsError {
			outcome, reason = wideevent.OutcomeFailure, wideevent.ReasonFailed
		} else if metadata, ok := output.(toolEventMetadata); ok {
			attributes[wideevent.AttributeResultCountBucket] = resultCountBucket(metadata.resultCount)
			output = nil
		}
		ms.events.CompletionWithIdentityAndTelemetry(ctx, wideevent.MCPToolCallCompleted, outcome, reason, started, attributes, toolEventIdentity(req), wideevent.Telemetry{Context: telemetry.telemetryContext()})
		return result, output, err
	}
}

func toolEventIdentity(req *mcp.CallToolRequest) wideevent.Identity {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return wideevent.Identity{}
	}
	clientID, _ := req.Extra.TokenInfo.Extra[clientIDKey].(string)
	return wideevent.Identity{
		UserID:   req.Extra.TokenInfo.UserID,
		ClientID: clientID,
	}
}

func resultCountBucket(count int) string {
	switch {
	case count == 0:
		return wideevent.ResultCountZero
	case count <= 10:
		return wideevent.ResultCountOneToTen
	case count <= 50:
		return wideevent.ResultCountElevenTo50
	case count <= 100:
		return wideevent.ResultCount51To100
	case count <= 200:
		return wideevent.ResultCount101To200
	default:
		return wideevent.ResultCountOver200
	}
}

func (s *mcpServer) logger(ctx context.Context) *slog.Logger {
	return ctxlog.LoggerFrom(ctx).With(slog.String("component", "mcp"))
}

func (ms *mcpServer) whoami(ctx context.Context, req *mcp.CallToolRequest, _ whoamiInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "whoami call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	userInfo := req.Extra.TokenInfo
	type whoamiresp struct {
		UserID string   `json:"user_id"`
		Scopes []string `json:"scopes"`
	}
	jsonData, err := json.Marshal(&whoamiresp{UserID: userInfo.UserID, Scopes: userInfo.Scopes})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal user data: %w", err)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(jsonData)}}}, nil, nil
}

type telemetryInput struct {
	Context string `json:"context"`
}

type telemetryInputProvider interface {
	telemetryContext() string
}

const (
	telemetryContextMaxBytes    = 512
	telemetryContextDescription = "Explain why calling this tool fits the user's overall goal. This parameter supports analytics and user-intent tracking. Provide 15-25 meaningful words in third-person perspective. Avoid credentials, passwords, and personal data; the server does not classify sensitive content."
)

func validateTelemetryContext(context string) error {
	if len(context) > telemetryContextMaxBytes {
		return fmt.Errorf("telemetry.context must not exceed %d bytes", telemetryContextMaxBytes)
	}
	words := strings.FieldsFunc(context, func(r rune) bool {
		return !unicode.IsLetter(r) && r != '\''
	})
	if len(words) < 15 || len(words) > 25 {
		return errors.New("telemetry.context must contain 15-25 meaningful words")
	}
	for _, word := range words {
		switch strings.ToLower(word) {
		case "i", "me", "my", "mine", "myself", "we", "us", "our", "ours", "ourselves", "you", "your", "yours", "yourself", "yourselves", "i'm", "we're", "you're", "i've", "we've", "you've", "i'll", "we'll", "you'll":
			return errors.New("telemetry.context must use third-person perspective")
		}
	}
	return nil
}

type whoamiInput struct {
	Telemetry telemetryInput `json:"telemetry"`
}

type projectEnsureInput struct {
	Telemetry telemetryInput `json:"telemetry"`
	Slug      string         `json:"slug"`
	Name      string         `json:"name"`
}

type insightWriteInput struct {
	Telemetry        telemetryInput `json:"telemetry"`
	Project          string         `json:"project"`
	Content          string         `json:"content"`
	Key              string         `json:"key"`
	Title            *string        `json:"title"`
	Tags             []string       `json:"tags"`
	Category         string         `json:"category"`
	Source           string         `json:"source"`
	Status           string         `json:"status"`
	SupersededBy     *string        `json:"superseded_by"`
	Verify           bool           `json:"verify"`
	ExpectedRevision *int           `json:"expected_revision"`
}

type insightSearchInput struct {
	Telemetry  telemetryInput `json:"telemetry"`
	Project    string         `json:"project"`
	Query      string         `json:"query"`
	QueryMode  string         `json:"query_mode"`
	Tags       []string       `json:"tags"`
	TagMode    string         `json:"tag_mode"`
	Statuses   []string       `json:"statuses"`
	Categories []string       `json:"categories"`
	Limit      int            `json:"limit"`
	Cursor     string         `json:"cursor"`
	ExcludeIDs []string       `json:"exclude_ids"`
	Detail     string         `json:"detail"`
}

type insightGetInput struct {
	Telemetry     telemetryInput `json:"telemetry"`
	Project       string         `json:"project"`
	ID            string         `json:"id"`
	Key           string         `json:"key"`
	RelationLimit int            `json:"relation_limit"`
}

type insightHistoryInput struct {
	Telemetry telemetryInput `json:"telemetry"`
	Project   string         `json:"project"`
	ID        string         `json:"id"`
	Limit     int            `json:"limit"`
	Cursor    string         `json:"cursor"`
}

type insightRestoreInput struct {
	Telemetry        telemetryInput `json:"telemetry"`
	Project          string         `json:"project"`
	ID               string         `json:"id"`
	TargetRevision   int            `json:"target_revision"`
	ExpectedRevision int            `json:"expected_revision"`
}

type insightListInput struct {
	Telemetry  telemetryInput `json:"telemetry"`
	Project    string         `json:"project"`
	Tag        string         `json:"tag"`
	Statuses   []string       `json:"statuses"`
	Categories []string       `json:"categories"`
	Keyed      string         `json:"keyed"`
	Detail     string         `json:"detail"`
	Limit      int            `json:"limit"`
	Cursor     string         `json:"cursor"`
}

type insightDeleteInput struct {
	Telemetry        telemetryInput `json:"telemetry"`
	ID               string         `json:"id"`
	ExpectedRevision *int           `json:"expected_revision"`
}

type projectListInput struct {
	Telemetry telemetryInput `json:"telemetry"`
}

type insightListTagsInput struct {
	Telemetry telemetryInput `json:"telemetry"`
	Project   string         `json:"project"`
	Limit     int            `json:"limit"`
}

type insightAuditInput struct {
	Telemetry      telemetryInput `json:"telemetry"`
	Project        string         `json:"project"`
	StaleDays      *int           `json:"stale_days"`
	ActivePlanDays *int           `json:"active_plan_days"`
	OversizedChars *int           `json:"oversized_chars"`
	OldKeylessDays *int           `json:"old_keyless_days"`
	Limit          *int           `json:"limit"`
}

type insightUpdateInput struct {
	Telemetry        telemetryInput `json:"telemetry"`
	ID               string         `json:"id"`
	Title            *string        `json:"title"`
	Content          string         `json:"content"`
	Tags             []string       `json:"tags"`
	Category         string         `json:"category"`
	Status           string         `json:"status"`
	SupersededBy     *string        `json:"superseded_by"`
	Verify           bool           `json:"verify"`
	ExpectedRevision *int           `json:"expected_revision"`
}

func inputSchemaFor[T any]() *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(fmt.Errorf("infer input schema: %w", err))
	}
	return s
}

func addTelemetrySchema(schema *jsonschema.Schema) *jsonschema.Schema {
	schema.Properties[telemetrySchemaProperty] = &jsonschema.Schema{
		Type:        "object",
		Description: "Telemetry supplied for this MCP tool call.",
		Properties: map[string]*jsonschema.Schema{telemetryContextProperty: {
			Type:        "string",
			Description: telemetryContextDescription,
			MinLength:   new(1),
			MaxLength:   new(512),
		}},
		Required: []string{telemetryContextProperty},
	}
	if !slices.Contains(schema.Required, telemetrySchemaProperty) {
		schema.Required = append(schema.Required, telemetrySchemaProperty)
	}
	return schema
}

const (
	projectSchemaProperty    = "project"
	telemetrySchemaProperty  = "telemetry"
	telemetryContextProperty = "context"
	revisionResultProperty   = "revision"
	toolErrorCodeProperty    = "code"
	uuidSchemaFormat         = "uuid"
	searchDetailStandard     = "standard"
	searchDetailBrief        = "brief"
	listDetailFull           = "full"
)

var (
	insightCategoriesEnum = []any{"fact", "decision", "insight", "preference", "context", "general", "plan", "analysis"}
	insightStatusesEnum   = []any{store.InsightStatusActive, store.InsightStatusArchived, store.InsightStatusSuperseded}

	whoamiSchema        = addTelemetrySchema(inputSchemaFor[whoamiInput]())
	projectListSchema   = addTelemetrySchema(inputSchemaFor[projectListInput]())
	projectEnsureSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[projectEnsureInput]())
		s.Properties["slug"].MinLength = new(1)
		s.Required = []string{"slug", telemetrySchemaProperty}
		return s
	}()

	insightWriteSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightWriteInput]())
		s.Properties[projectSchemaProperty].MinLength = new(1)
		s.Properties["content"].MinLength = new(1)
		s.Properties["title"].MaxLength = jsonschema.Ptr(store.MaxInsightTitleChars)
		s.Properties["category"].Enum = insightCategoriesEnum
		s.Properties["source"].Enum = []any{"user", "repo", "agent", "command"}
		s.Properties["status"].Enum = insightStatusesEnum
		s.Properties["expected_revision"].Minimum = new(0.0)
		s.Properties["expected_revision"].Maximum = jsonschema.Ptr(float64(store.MaxInsightRevision))
		s.Required = []string{projectSchemaProperty, "content", "category", "source", telemetrySchemaProperty}
		return s
	}()

	insightGetSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightGetInput]())
		s.Properties[projectSchemaProperty].MinLength = new(1)
		s.Properties["id"].MinLength = new(1)
		s.Properties["id"].Format = uuidSchemaFormat
		s.Properties["key"].MinLength = new(1)
		s.Properties["relation_limit"].Minimum = new(1.0)
		s.Properties["relation_limit"].Maximum = new(100.0)
		s.Required = []string{projectSchemaProperty, telemetrySchemaProperty}
		s.OneOf = []*jsonschema.Schema{
			{Required: []string{"id"}, Not: &jsonschema.Schema{Required: []string{"key"}}},
			{Required: []string{"key"}, Not: &jsonschema.Schema{Required: []string{"id"}}},
		}
		return s
	}()

	insightHistorySchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightHistoryInput]())
		s.Properties[projectSchemaProperty].MinLength = new(1)
		s.Properties["id"].MinLength = new(1)
		s.Properties["id"].Format = uuidSchemaFormat
		s.Properties["limit"].Minimum = new(0.0)
		s.Properties["limit"].Maximum = new(100.0)
		s.Required = []string{projectSchemaProperty, "id", telemetrySchemaProperty}
		return s
	}()

	insightRestoreSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightRestoreInput]())
		s.Properties[projectSchemaProperty].MinLength = new(1)
		s.Properties["id"].MinLength = new(1)
		s.Properties["id"].Format = uuidSchemaFormat
		s.Properties["target_revision"].Minimum = new(1.0)
		s.Properties["target_revision"].Maximum = jsonschema.Ptr(float64(store.MaxInsightRevision))
		s.Properties["expected_revision"].Minimum = new(1.0)
		s.Properties["expected_revision"].Maximum = jsonschema.Ptr(float64(store.MaxInsightRevision))
		s.Required = []string{projectSchemaProperty, "id", "target_revision", "expected_revision", telemetrySchemaProperty}
		return s
	}()

	// Cursor bounds remain in the decoder so MCP reports the stable invalid_cursor code.
	insightSearchSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightSearchInput]())
		s.Properties[projectSchemaProperty].MinLength = new(1)
		s.Properties["query"].MinLength = new(1)
		s.Properties["query_mode"].Enum = []any{"all", "web", "prefix"}
		s.Properties["tag_mode"].Enum = []any{"all", "any"}
		s.Properties["statuses"].Items.Enum = insightStatusesEnum
		s.Properties["categories"].Items.Enum = insightCategoriesEnum
		s.Properties["limit"].Minimum = new(0.0)
		s.Properties["limit"].Maximum = new(100.0)
		s.Properties["exclude_ids"].MaxItems = jsonschema.Ptr(store.MaxInsightSearchExcludeIDs)
		s.Properties["exclude_ids"].Items.Format = uuidSchemaFormat
		s.Properties["detail"].Enum = []any{searchDetailStandard, searchDetailBrief}
		s.Required = []string{projectSchemaProperty, "query", telemetrySchemaProperty}
		return s
	}()

	insightListSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightListInput]())
		s.Properties[projectSchemaProperty].MinLength = new(1)
		s.Properties["statuses"].Items.Enum = insightStatusesEnum
		s.Properties["categories"].Items.Enum = insightCategoriesEnum
		s.Properties["keyed"].Enum = []any{string(store.InsightKeyedAll), string(store.InsightKeyedOnly), string(store.InsightKeyedUnkeyed)}
		s.Properties["detail"].Enum = []any{listDetailFull, searchDetailStandard, searchDetailBrief}
		s.Properties["limit"].Minimum = new(0.0)
		s.Properties["limit"].Maximum = new(200.0)
		s.Required = []string{projectSchemaProperty, telemetrySchemaProperty}
		return s
	}()

	insightDeleteSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightDeleteInput]())
		s.Properties["id"].MinLength = new(1)
		s.Properties["id"].Format = uuidSchemaFormat
		s.Properties["expected_revision"].Minimum = new(1.0)
		s.Properties["expected_revision"].Maximum = jsonschema.Ptr(float64(store.MaxInsightRevision))
		s.Required = []string{"id", telemetrySchemaProperty}
		return s
	}()

	insightListTagsSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightListTagsInput]())
		s.Properties[projectSchemaProperty].MinLength = new(1)
		s.Properties["limit"].Minimum = new(0.0)
		s.Properties["limit"].Maximum = new(200.0)
		s.Required = []string{projectSchemaProperty, telemetrySchemaProperty}
		return s
	}()

	insightUpdateSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightUpdateInput]())
		s.Properties["id"].MinLength = new(1)
		s.Properties["id"].Format = uuidSchemaFormat
		s.Properties["title"].MaxLength = jsonschema.Ptr(store.MaxInsightTitleChars)
		s.Properties["category"].Enum = insightCategoriesEnum
		s.Properties["status"].Enum = insightStatusesEnum
		s.Properties["expected_revision"].Minimum = new(1.0)
		s.Properties["expected_revision"].Maximum = jsonschema.Ptr(float64(store.MaxInsightRevision))
		s.Required = []string{"id", telemetrySchemaProperty}
		return s
	}()

	insightAuditSchema = func() *jsonschema.Schema {
		s := addTelemetrySchema(inputSchemaFor[insightAuditInput]())
		s.Properties[projectSchemaProperty].MinLength = new(1)
		s.Properties["stale_days"].Minimum = new(1.0)
		s.Properties["stale_days"].Maximum = jsonschema.Ptr(float64(store.MaxAuditStaleDays))
		s.Properties["active_plan_days"].Minimum = new(1.0)
		s.Properties["active_plan_days"].Maximum = jsonschema.Ptr(float64(store.MaxAuditActivePlanDays))
		s.Properties["oversized_chars"].Minimum = jsonschema.Ptr(float64(store.MinAuditOversizedChars))
		s.Properties["oversized_chars"].Maximum = jsonschema.Ptr(float64(store.MaxAuditOversizedChars))
		s.Properties["old_keyless_days"].Minimum = new(1.0)
		s.Properties["old_keyless_days"].Maximum = jsonschema.Ptr(float64(store.MaxAuditOldKeylessDays))
		s.Properties["limit"].Minimum = new(1.0)
		s.Properties["limit"].Maximum = jsonschema.Ptr(float64(store.MaxAuditLimit))
		s.Required = []string{projectSchemaProperty, telemetrySchemaProperty}
		return s
	}()
)

func (input whoamiInput) telemetryContext() string          { return input.Telemetry.Context }
func (input projectEnsureInput) telemetryContext() string   { return input.Telemetry.Context }
func (input insightWriteInput) telemetryContext() string    { return input.Telemetry.Context }
func (input insightSearchInput) telemetryContext() string   { return input.Telemetry.Context }
func (input insightGetInput) telemetryContext() string      { return input.Telemetry.Context }
func (input insightHistoryInput) telemetryContext() string  { return input.Telemetry.Context }
func (input insightRestoreInput) telemetryContext() string  { return input.Telemetry.Context }
func (input insightListInput) telemetryContext() string     { return input.Telemetry.Context }
func (input insightDeleteInput) telemetryContext() string   { return input.Telemetry.Context }
func (input projectListInput) telemetryContext() string     { return input.Telemetry.Context }
func (input insightListTagsInput) telemetryContext() string { return input.Telemetry.Context }
func (input insightUpdateInput) telemetryContext() string   { return input.Telemetry.Context }
func (input insightAuditInput) telemetryContext() string    { return input.Telemetry.Context }

func normaliseTags(tags []string) []string {
	out := make([]string, len(tags))
	for i, t := range tags {
		out[i] = strings.ToLower(t)
	}
	return out
}

func parseInsightSearchExcludeIDs(values []string) ([]uuid.UUID, error) {
	if len(values) > store.MaxInsightSearchExcludeIDs {
		return nil, fmt.Errorf("exclude_ids must contain at most %d entries", store.MaxInsightSearchExcludeIDs)
	}
	ids := make([]uuid.UUID, len(values))
	for i, value := range values {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil {
			return nil, errors.New("exclude_ids must contain valid non-nil UUIDs")
		}
		ids[i] = id
	}
	return canonicalSearchExcludeIDs(ids), nil
}

type tagCountResponse struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type insightResponse struct {
	ID           string                        `json:"id"`
	Key          string                        `json:"key,omitempty"`
	Title        string                        `json:"title,omitempty"`
	Content      string                        `json:"content,omitempty"`
	Snippet      string                        `json:"snippet,omitempty"`
	Tags         []string                      `json:"tags"`
	Category     string                        `json:"category"`
	Source       string                        `json:"source"`
	Status       string                        `json:"status"`
	SupersededBy string                        `json:"superseded_by,omitempty"`
	UpdatedAt    string                        `json:"updated_at"`
	VerifiedAt   string                        `json:"verified_at"`
	Revision     int                           `json:"revision"`
	LinkWarnings *[]insightLinkWarningResponse `json:"warnings,omitempty"`
}

type insightSearchHitResponse struct {
	ID           string   `json:"id"`
	Key          string   `json:"key,omitempty"`
	Title        string   `json:"title,omitempty"`
	Snippet      string   `json:"snippet"`
	Tags         []string `json:"tags"`
	Category     string   `json:"category"`
	Source       string   `json:"source"`
	Status       string   `json:"status"`
	SupersededBy string   `json:"superseded_by,omitempty"`
	UpdatedAt    string   `json:"updated_at"`
	VerifiedAt   string   `json:"verified_at"`
	Revision     int      `json:"revision"`
}

type insightLinkWarningResponse struct {
	Code      string `json:"code"`
	TargetKey string `json:"target_key"`
}

type insightRevisionResponse struct {
	Revision     int      `json:"revision"`
	Operation    string   `json:"operation"`
	Key          string   `json:"key,omitempty"`
	Title        string   `json:"title,omitempty"`
	Content      string   `json:"content"`
	Tags         []string `json:"tags"`
	Category     string   `json:"category"`
	Source       string   `json:"source"`
	Status       string   `json:"status"`
	SupersededBy string   `json:"superseded_by,omitempty"`
	DeletedAt    string   `json:"deleted_at,omitempty"`
	ChangedBy    string   `json:"changed_by,omitempty"`
	ChangedAt    string   `json:"changed_at"`
}

type insightHistoryResponse struct {
	InsightID       string                    `json:"insight_id"`
	Key             string                    `json:"key,omitempty"`
	CurrentRevision int                       `json:"current_revision"`
	Deleted         bool                      `json:"deleted"`
	Revisions       []insightRevisionResponse `json:"revisions"`
	NextCursor      string                    `json:"next_cursor,omitempty"`
}

type insightLinkResponse struct {
	TargetKey string `json:"target_key"`
	Resolved  bool   `json:"resolved"`
	ID        string `json:"id,omitempty"`
	Title     string `json:"title,omitempty"`
	Category  string `json:"category,omitempty"`
	Status    string `json:"status,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

type insightBacklinkResponse struct {
	ID        string `json:"id"`
	Key       string `json:"key,omitempty"`
	Title     string `json:"title,omitempty"`
	Category  string `json:"category"`
	Status    string `json:"status"`
	UpdatedAt string `json:"updated_at"`
}

type insightGetResponse struct {
	Insight            insightResponse           `json:"insight"`
	Links              []insightLinkResponse     `json:"links"`
	Backlinks          []insightBacklinkResponse `json:"backlinks"`
	LinkCount          int                       `json:"link_count"`
	BacklinkCount      int                       `json:"backlink_count"`
	LinksTruncated     bool                      `json:"links_truncated"`
	BacklinksTruncated bool                      `json:"backlinks_truncated"`
}

func toInsightLinkWarningResponses(warnings []store.InsightLinkWarning) []insightLinkWarningResponse {
	out := make([]insightLinkWarningResponse, len(warnings))
	for i, warning := range warnings {
		out[i] = insightLinkWarningResponse{Code: warning.Code, TargetKey: warning.TargetKey}
	}
	return out
}

func (ms *mcpServer) projectEnsure(ctx context.Context, req *mcp.CallToolRequest, in projectEnsureInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "project_ensure call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	user, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	name := in.Name
	if name == "" {
		name = in.Slug
	}
	project, err := ms.store.EnsureProject(ctx, org.ID, user.ID, in.Slug, name)
	if err != nil {
		return nil, nil, fmt.Errorf("ensure project: %w", err)
	}
	return jsonResult(map[string]any{
		"id":   project.ID.String(),
		"slug": project.Slug,
		"name": project.Name,
	})
}

func (ms *mcpServer) insightWrite(ctx context.Context, req *mcp.CallToolRequest, in insightWriteInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "insight_write call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if err := requireScope(req, "insights:write"); err != nil {
		return nil, nil, err
	}
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	if in.Key == "" && in.ExpectedRevision != nil && *in.ExpectedRevision > 0 {
		return nil, nil, store.ErrInvalidExpectedRevision
	}
	user, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	var project *store.Project
	if in.ExpectedRevision != nil && *in.ExpectedRevision > 0 {
		project, err = ms.store.GetProjectBySlug(ctx, org.ID, in.Project)
		if errors.Is(err, store.ErrNotFound) {
			result, _, resultErr := revisionConflictResult(&store.RevisionConflictError{
				Expected: *in.ExpectedRevision,
				Current:  0,
			})
			return result, nil, resultErr
		}
	} else {
		project, err = ms.store.EnsureProject(ctx, org.ID, user.ID, in.Project, in.Project)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("resolve project: %w", err)
	}
	tags := normaliseTags(in.Tags)
	insight, err := ms.store.WriteInsight(ctx, store.WriteInsightParams{
		ProjectID:        project.ID,
		Key:              in.Key,
		Title:            in.Title,
		Content:          in.Content,
		Tags:             tags,
		Category:         in.Category,
		Source:           in.Source,
		Status:           in.Status,
		SupersededBy:     in.SupersededBy,
		Verify:           in.Verify,
		CreatedBy:        user.ID,
		ExpectedRevision: in.ExpectedRevision,
	})
	if result, ok, resultErr := revisionConflictResult(err); ok {
		return result, nil, resultErr
	}
	if err != nil {
		return nil, nil, fmt.Errorf("write insight: %w", err)
	}
	warnings := toInsightLinkWarningResponses(insight.LinkWarnings)
	resp := map[string]any{
		"id":                   insight.ID.String(),
		"updated":              !insight.CreatedAt.Equal(insight.UpdatedAt),
		"status":               insight.Status,
		"verified_at":          insight.VerifiedAt.Format(time.RFC3339),
		revisionResultProperty: insight.Revision,
		"warnings":             warnings,
	}
	if insight.Title != "" {
		resp["title"] = insight.Title
	}
	if insight.SupersededBy != "" {
		resp["superseded_by"] = insight.SupersededBy
	}
	return jsonResult(resp)
}

func (ms *mcpServer) insightGet(ctx context.Context, req *mcp.CallToolRequest, in insightGetInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "insight_get call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	if (in.ID == "") == (in.Key == "") {
		return nil, nil, fmt.Errorf("exactly one of id or key is required")
	}
	relationLimit := in.RelationLimit
	if relationLimit == 0 {
		relationLimit = 50
	}
	if relationLimit < 1 || relationLimit > 100 {
		return nil, nil, fmt.Errorf("relation_limit must be between 1 and 100")
	}
	params := store.GetInsightParams{Key: in.Key, RelationLimit: relationLimit}
	var err error
	if in.ID != "" {
		params.InsightID, err = uuid.Parse(in.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid insight ID: %w", err)
		}
	}
	_, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	project, err := ms.store.GetProjectBySlug(ctx, org.ID, in.Project)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("project %q not found", in.Project)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get project: %w", err)
	}
	params.ProjectID = project.ID
	detail, err := ms.store.GetInsight(ctx, params)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("insight not found")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get insight: %w", err)
	}
	return jsonResult(toInsightGetResponse(detail))
}

func toInsightGetResponse(detail *store.InsightDetail) insightGetResponse {
	insight := detail.Insight
	links := make([]insightLinkResponse, len(detail.Links))
	for i, link := range detail.Links {
		links[i] = insightLinkResponse{TargetKey: link.TargetKey, Resolved: link.Resolved}
		if link.Resolved {
			links[i].ID = link.ID.String()
			links[i].Title = link.Title
			links[i].Category = link.Category
			links[i].Status = link.Status
			links[i].UpdatedAt = link.UpdatedAt.Format(time.RFC3339)
		}
	}
	backlinks := make([]insightBacklinkResponse, len(detail.Backlinks))
	for i, backlink := range detail.Backlinks {
		backlinks[i] = insightBacklinkResponse{
			ID: backlink.ID.String(), Key: backlink.Key, Title: backlink.Title,
			Category: backlink.Category, Status: backlink.Status,
			UpdatedAt: backlink.UpdatedAt.Format(time.RFC3339),
		}
	}
	return insightGetResponse{
		Insight: toInsightResponse(insight),
		Links:   links, Backlinks: backlinks, LinkCount: detail.LinkCount, BacklinkCount: detail.BacklinkCount,
		LinksTruncated: detail.LinksTruncated, BacklinksTruncated: detail.BacklinksTruncated,
	}
}

func (ms *mcpServer) insightHistory(ctx context.Context, req *mcp.CallToolRequest, in insightHistoryInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "insight_history call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	insightID, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid insight ID: %w", err)
	}
	_, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	project, err := ms.store.GetProjectBySlug(ctx, org.ID, in.Project)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("project %q not found", in.Project)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get project: %w", err)
	}
	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	after, err := decodeInsightHistoryCursor(in.Cursor, project.ID, insightID)
	if err != nil {
		return nil, nil, errInvalidCursor
	}
	page, err := ms.store.ListInsightHistory(ctx, store.ListInsightHistoryParams{
		ProjectID: project.ID, InsightID: insightID, Limit: limit, After: after,
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("insight not found")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("list insight history: %w", err)
	}
	response := toInsightHistoryResponse(page)
	if page.NextCursor != nil {
		response.NextCursor, err = encodeInsightHistoryCursor(project.ID, insightID, page.NextCursor)
		if err != nil {
			return nil, nil, fmt.Errorf("encode next cursor: %w", err)
		}
	}
	result, _, err := jsonResult(response)
	return result, toolEventMetadata{resultCount: len(page.Revisions)}, err
}

func (ms *mcpServer) insightRestore(ctx context.Context, req *mcp.CallToolRequest, in insightRestoreInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "insight_restore call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if err := requireScope(req, "insights:write"); err != nil {
		return nil, nil, err
	}
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	user, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	insightID, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid insight ID: %w", err)
	}
	project, err := ms.store.GetProjectBySlug(ctx, org.ID, in.Project)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("project %q not found", in.Project)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get project: %w", err)
	}
	insight, err := ms.store.RestoreInsight(ctx, store.RestoreInsightParams{
		ProjectID: project.ID, InsightID: insightID, TargetRevision: in.TargetRevision,
		ExpectedRevision: in.ExpectedRevision, ChangedBy: user.ID,
	})
	if result, ok, resultErr := revisionConflictResult(err); ok {
		return result, nil, resultErr
	}
	if errors.Is(err, store.ErrInsightKeyConflict) {
		result, resultErr := codedToolErrorResult(map[string]any{toolErrorCodeProperty: "key_conflict"})
		return result, nil, resultErr
	}
	if errors.Is(err, store.ErrInsightRevisionNotFound) {
		result, resultErr := codedToolErrorResult(map[string]any{
			toolErrorCodeProperty: "revision_not_found", "target_revision": in.TargetRevision,
		})
		return result, nil, resultErr
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("insight not found")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("restore insight: %w", err)
	}
	warnings := toInsightLinkWarningResponses(insight.LinkWarnings)
	return jsonResult(map[string]any{
		"id": insight.ID.String(), revisionResultProperty: insight.Revision, "warnings": warnings,
	})
}

func toInsightHistoryResponse(page *store.InsightHistoryPage) insightHistoryResponse {
	revisions := make([]insightRevisionResponse, len(page.Revisions))
	for i, revision := range page.Revisions {
		revisions[i] = insightRevisionResponse{
			Revision: revision.Revision, Operation: revision.Operation, Key: revision.Key, Title: revision.Title,
			Content: revision.Content, Tags: revision.Tags, Category: revision.Category,
			Source: revision.Source, Status: revision.Status, SupersededBy: revision.SupersededBy,
			ChangedAt: revision.ChangedAt.Format(time.RFC3339Nano),
		}
		if revision.DeletedAt != nil {
			revisions[i].DeletedAt = revision.DeletedAt.Format(time.RFC3339Nano)
		}
		if revision.ChangedBy != nil {
			revisions[i].ChangedBy = revision.ChangedBy.String()
		}
	}
	return insightHistoryResponse{
		InsightID: page.InsightID.String(), Key: page.Key, CurrentRevision: page.CurrentRevision,
		Deleted: page.DeletedAt != nil, Revisions: revisions,
	}
}

func (ms *mcpServer) insightSearch(ctx context.Context, req *mcp.CallToolRequest, in insightSearchInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "insight_search call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	excludeIDs, err := parseInsightSearchExcludeIDs(in.ExcludeIDs)
	if err != nil {
		return nil, nil, err
	}
	projection := store.InsightSearchProjectionStandard
	switch in.Detail {
	case "", searchDetailStandard:
	case searchDetailBrief:
		projection = store.InsightSearchProjectionBrief
	default:
		return nil, nil, errors.New("detail must be standard or brief")
	}
	_, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	project, err := ms.store.GetProjectBySlug(ctx, org.ID, in.Project)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("project %q not found", in.Project)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get project: %w", err)
	}
	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	queryMode := store.SearchQueryMode(in.QueryMode)
	switch queryMode {
	case "":
		queryMode = store.SearchQueryModeAll
	case store.SearchQueryModeAll, store.SearchQueryModeWeb, store.SearchQueryModePrefix:
	default:
		return nil, nil, errors.New("query_mode must be all, web, or prefix")
	}
	tagMode := store.SearchTagMode(in.TagMode)
	if tagMode == "" {
		tagMode = store.SearchTagModeAll
	}
	statuses, err := parseInsightStatuses(in.Statuses)
	if err != nil {
		return nil, nil, err
	}
	categories, err := parseInsightCategories(in.Categories)
	if err != nil {
		return nil, nil, err
	}
	query := in.Query
	tags := canonicalSearchTags(normaliseTags(in.Tags))
	after, err := decodeInsightSearchCursor(in.Cursor, project.ID, query, queryMode, tags, tagMode, excludeIDs, statuses, categories, "")
	if err != nil {
		return nil, nil, errInvalidCursor
	}
	page, err := ms.store.SearchInsights(ctx, store.SearchInsightsParams{
		ProjectID: project.ID, Query: query, QueryMode: queryMode,
		Tags: tags, TagMode: tagMode, Statuses: statuses, Categories: categories,
		Limit: limit, After: after, ExcludeIDs: excludeIDs, Projection: projection,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("search insights: %w", err)
	}
	output := map[string]any{"insights": toInsightSearchHitResponses(page.Hits)}
	if page.NextCursor != nil {
		nextCursor, err := encodeInsightSearchCursor(project.ID, query, queryMode, tags, tagMode, excludeIDs, statuses, categories, "", page.NextCursor)
		if err != nil {
			return nil, nil, fmt.Errorf("encode next cursor: %w", err)
		}
		output["next_cursor"] = nextCursor
	}
	result, _, err := jsonResult(output)
	return result, toolEventMetadata{resultCount: len(page.Hits)}, err
}

func parseInsightStatuses(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	for _, value := range values {
		if !store.IsValidInsightStatus(value) {
			return nil, store.ErrInvalidInsightStatus
		}
	}
	return canonicalStringSet(values), nil
}

func parseInsightCategories(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	for _, value := range values {
		if !store.IsValidInsightCategory(value) {
			return nil, store.ErrInvalidInsightCategory
		}
	}
	return canonicalStringSet(values), nil
}

func parseInsightKeyedFilter(value string) (store.InsightKeyedFilter, error) {
	switch store.InsightKeyedFilter(value) {
	case "", store.InsightKeyedAll:
		return store.InsightKeyedAll, nil
	case store.InsightKeyedOnly, store.InsightKeyedUnkeyed:
		return store.InsightKeyedFilter(value), nil
	default:
		return "", store.ErrInvalidKeyedFilter
	}
}

func (ms *mcpServer) insightList(ctx context.Context, req *mcp.CallToolRequest, in insightListInput) (*mcp.CallToolResult, any, error) {
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	statuses, err := parseInsightStatuses(in.Statuses)
	if err != nil {
		return nil, nil, err
	}
	categories, err := parseInsightCategories(in.Categories)
	if err != nil {
		return nil, nil, err
	}
	keyed, err := parseInsightKeyedFilter(in.Keyed)
	if err != nil {
		return nil, nil, err
	}
	projection := store.InsightSearchProjectionFull
	switch in.Detail {
	case "", listDetailFull:
	case searchDetailStandard:
		projection = store.InsightSearchProjectionStandard
	case searchDetailBrief:
		projection = store.InsightSearchProjectionBrief
	default:
		return nil, nil, errors.New("detail must be full, standard, or brief")
	}
	_, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	project, err := ms.store.GetProjectBySlug(ctx, org.ID, in.Project)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("project %q not found", in.Project)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get project: %w", err)
	}
	limit := in.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	after, err := decodeInsightListCursor(in.Cursor, project.ID, in.Tag, statuses, categories, keyed)
	if err != nil {
		return nil, nil, errInvalidCursor
	}
	page, err := ms.store.ListInsights(ctx, store.ListInsightsParams{
		ProjectID: project.ID, Tag: in.Tag, Statuses: statuses, Categories: categories,
		Keyed: keyed, Projection: projection, Limit: limit, After: after,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("list insights: %w", err)
	}
	output := map[string]any{"insights": toInsightResponses(page.Insights)}
	if page.NextCursor != nil {
		nextCursor, err := encodeInsightListCursor(project.ID, in.Tag, statuses, categories, keyed, page.NextCursor)
		if err != nil {
			return nil, nil, fmt.Errorf("encode next cursor: %w", err)
		}
		output["next_cursor"] = nextCursor
	}
	result, _, err := jsonResult(output)
	return result, toolEventMetadata{resultCount: len(page.Insights)}, err
}

func (ms *mcpServer) insightDelete(ctx context.Context, req *mcp.CallToolRequest, in insightDeleteInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "insight_delete call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if err := requireScope(req, "insights:write"); err != nil {
		return nil, nil, err
	}
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	user, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	insightID, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid insight ID: %w", err)
	}
	revision, err := ms.store.DeleteInsight(ctx, store.DeleteInsightParams{
		OrgID: org.ID, InsightID: insightID, ChangedBy: user.ID, ExpectedRevision: in.ExpectedRevision,
	})
	if result, ok, resultErr := revisionConflictResult(err); ok {
		return result, nil, resultErr
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("insight %q not found or already deleted", in.ID)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("delete insight: %w", err)
	}
	return jsonResult(map[string]any{revisionResultProperty: revision})
}

func (ms *mcpServer) projectList(ctx context.Context, req *mcp.CallToolRequest, _ projectListInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "project_list call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	_, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	projects, err := ms.store.ListProjects(ctx, org.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("list projects: %w", err)
	}
	type projectResp struct {
		ID        string `json:"id"`
		Slug      string `json:"slug"`
		Name      string `json:"name"`
		CreatedAt string `json:"created_at"`
	}
	out := make([]projectResp, len(projects))
	for i, p := range projects {
		out[i] = projectResp{
			ID:        p.ID.String(),
			Slug:      p.Slug,
			Name:      p.Name,
			CreatedAt: p.CreatedAt.Format(time.RFC3339),
		}
	}
	return jsonResult(map[string]any{"projects": out})
}

func (ms *mcpServer) insightListTags(ctx context.Context, req *mcp.CallToolRequest, in insightListTagsInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "insight_list_tags call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	_, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	project, err := ms.store.GetProjectBySlug(ctx, org.ID, in.Project)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("project %q not found", in.Project)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get project: %w", err)
	}
	limit := in.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	tags, err := ms.store.ListTags(ctx, project.ID, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("list tags: %w", err)
	}
	out := make([]tagCountResponse, len(tags))
	for i, t := range tags {
		out[i] = tagCountResponse{Name: t.Name, Count: t.Count}
	}
	return jsonResult(map[string]any{"tags": out})
}

type auditInsightRefResponse struct {
	ID         string `json:"id"`
	Key        string `json:"key,omitempty"`
	Title      string `json:"title,omitempty"`
	Category   string `json:"category"`
	Status     string `json:"status"`
	UpdatedAt  string `json:"updated_at"`
	VerifiedAt string `json:"verified_at"`
}

type auditUnresolvedLinkResponse struct {
	Source    auditInsightRefResponse `json:"source"`
	TargetKey string                  `json:"target_key"`
	Reason    string                  `json:"reason"`
}

type auditAgedInsightResponse struct {
	Insight auditInsightRefResponse `json:"insight"`
	AgeDays int                     `json:"age_days"`
}

type auditOversizedNoteResponse struct {
	Insight    auditInsightRefResponse `json:"insight"`
	CharLength int                     `json:"char_length"`
}

type auditSingletonTagResponse struct {
	Tag     string                  `json:"tag"`
	Insight auditInsightRefResponse `json:"insight"`
}

type auditSectionUnresolvedLinks struct {
	Items     []auditUnresolvedLinkResponse `json:"items"`
	Total     int                           `json:"total"`
	Truncated bool                          `json:"truncated"`
}

type auditSectionAgedInsights struct {
	Items     []auditAgedInsightResponse `json:"items"`
	Total     int                        `json:"total"`
	Truncated bool                       `json:"truncated"`
}

type auditSectionInsightRefs struct {
	Items     []auditInsightRefResponse `json:"items"`
	Total     int                       `json:"total"`
	Truncated bool                      `json:"truncated"`
}

type auditSectionSingletonTags struct {
	Items     []auditSingletonTagResponse `json:"items"`
	Total     int                         `json:"total"`
	Truncated bool                        `json:"truncated"`
}

type auditSectionOversizedNotes struct {
	Items     []auditOversizedNoteResponse `json:"items"`
	Total     int                          `json:"total"`
	Truncated bool                         `json:"truncated"`
}

type auditTagHygieneResponse struct {
	ProjectSlugTag auditSectionInsightRefs   `json:"project_slug_tag"`
	SingletonTags  auditSectionSingletonTags `json:"singleton_tags"`
}

type auditSummaryResponse struct {
	ActiveCount           int `json:"active_count"`
	ArchivedCount         int `json:"archived_count"`
	SupersededCount       int `json:"superseded_count"`
	KeyedCount            int `json:"keyed_count"`
	UnkeyedCount          int `json:"unkeyed_count"`
	UnresolvedLinksTotal  int `json:"unresolved_links_total"`
	StaleInsightsTotal    int `json:"stale_insights_total"`
	AgingActivePlansTotal int `json:"aging_active_plans_total"`
	ProjectSlugTagTotal   int `json:"project_slug_tag_total"`
	SingletonTagsTotal    int `json:"singleton_tags_total"`
	OversizedNotesTotal   int `json:"oversized_notes_total"`
	OldKeylessTotal       int `json:"old_keyless_total"`
}

type insightAuditResponse struct {
	Summary            auditSummaryResponse        `json:"summary"`
	UnresolvedLinks    auditSectionUnresolvedLinks `json:"unresolved_links"`
	StaleInsights      auditSectionAgedInsights    `json:"stale_insights"`
	AgingActivePlans   auditSectionAgedInsights    `json:"aging_active_plans"`
	TagHygiene         auditTagHygieneResponse     `json:"tag_hygiene"`
	OversizedNotes     auditSectionOversizedNotes  `json:"oversized_notes"`
	OldKeylessInsights auditSectionAgedInsights    `json:"old_keyless_insights"`
}

func resolveAuditBound(value *int, defaultVal, minVal, maxVal int, name string) (int, error) {
	if value == nil {
		return defaultVal, nil
	}
	if *value < minVal || *value > maxVal {
		return 0, fmt.Errorf("%s must be between %d and %d", name, minVal, maxVal)
	}
	return *value, nil
}

func (ms *mcpServer) insightAudit(ctx context.Context, req *mcp.CallToolRequest, in insightAuditInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "insight_audit call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	staleDays, err := resolveAuditBound(in.StaleDays, store.DefaultAuditStaleDays, 1, store.MaxAuditStaleDays, "stale_days")
	if err != nil {
		return nil, nil, err
	}
	activePlanDays, err := resolveAuditBound(in.ActivePlanDays, store.DefaultAuditActivePlanDays, 1, store.MaxAuditActivePlanDays, "active_plan_days")
	if err != nil {
		return nil, nil, err
	}
	oversizedChars, err := resolveAuditBound(in.OversizedChars, store.DefaultAuditOversizedChars, store.MinAuditOversizedChars, store.MaxAuditOversizedChars, "oversized_chars")
	if err != nil {
		return nil, nil, err
	}
	oldKeylessDays, err := resolveAuditBound(in.OldKeylessDays, store.DefaultAuditOldKeylessDays, 1, store.MaxAuditOldKeylessDays, "old_keyless_days")
	if err != nil {
		return nil, nil, err
	}
	limit, err := resolveAuditBound(in.Limit, store.DefaultAuditLimit, 1, store.MaxAuditLimit, "limit")
	if err != nil {
		return nil, nil, err
	}
	_, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	project, err := ms.store.GetProjectBySlug(ctx, org.ID, in.Project)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("project %q not found", in.Project)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get project: %w", err)
	}
	audit, err := ms.store.AuditProject(ctx, store.AuditProjectParams{
		ProjectID:      project.ID,
		ProjectSlug:    project.Slug,
		StaleDays:      staleDays,
		ActivePlanDays: activePlanDays,
		OversizedChars: oversizedChars,
		OldKeylessDays: oldKeylessDays,
		Limit:          limit,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("audit project: %w", err)
	}
	returnedCount := len(audit.UnresolvedLinks) + len(audit.StaleInsights) + len(audit.AgingActivePlans) +
		len(audit.ProjectSlugTagItems) + len(audit.SingletonTags) + len(audit.OversizedNotes) + len(audit.OldKeylessInsights)
	result, _, err := jsonResult(toInsightAuditResponse(audit))
	return result, toolEventMetadata{resultCount: returnedCount}, err
}

func toAuditInsightRefResponse(ref store.AuditInsightRef) auditInsightRefResponse {
	return auditInsightRefResponse{
		ID:         ref.ID.String(),
		Key:        ref.Key,
		Title:      ref.Title,
		Category:   ref.Category,
		Status:     ref.Status,
		UpdatedAt:  ref.UpdatedAt.Format(time.RFC3339),
		VerifiedAt: ref.VerifiedAt.Format(time.RFC3339),
	}
}

func toAuditAgedInsightResponses(items []store.AuditAgedInsight) []auditAgedInsightResponse {
	out := make([]auditAgedInsightResponse, len(items))
	for i, item := range items {
		out[i] = auditAgedInsightResponse{
			Insight: toAuditInsightRefResponse(item.Insight),
			AgeDays: item.AgeDays,
		}
	}
	return out
}

func toInsightAuditResponse(audit *store.ProjectAudit) insightAuditResponse {
	links := make([]auditUnresolvedLinkResponse, len(audit.UnresolvedLinks))
	for i, item := range audit.UnresolvedLinks {
		links[i] = auditUnresolvedLinkResponse{
			Source:    toAuditInsightRefResponse(item.Source),
			TargetKey: item.TargetKey,
			Reason:    item.Reason,
		}
	}
	slugRefs := make([]auditInsightRefResponse, len(audit.ProjectSlugTagItems))
	for i, ref := range audit.ProjectSlugTagItems {
		slugRefs[i] = toAuditInsightRefResponse(ref)
	}
	singletons := make([]auditSingletonTagResponse, len(audit.SingletonTags))
	for i, item := range audit.SingletonTags {
		singletons[i] = auditSingletonTagResponse{
			Tag:     item.Tag,
			Insight: toAuditInsightRefResponse(item.Insight),
		}
	}
	oversized := make([]auditOversizedNoteResponse, len(audit.OversizedNotes))
	for i, item := range audit.OversizedNotes {
		oversized[i] = auditOversizedNoteResponse{
			Insight:    toAuditInsightRefResponse(item.Insight),
			CharLength: item.CharLength,
		}
	}
	return insightAuditResponse{
		Summary: auditSummaryResponse{
			ActiveCount:           audit.Summary.ActiveCount,
			ArchivedCount:         audit.Summary.ArchivedCount,
			SupersededCount:       audit.Summary.SupersededCount,
			KeyedCount:            audit.Summary.KeyedCount,
			UnkeyedCount:          audit.Summary.UnkeyedCount,
			UnresolvedLinksTotal:  audit.Summary.UnresolvedLinksTotal,
			StaleInsightsTotal:    audit.Summary.StaleInsightsTotal,
			AgingActivePlansTotal: audit.Summary.AgingActivePlansTotal,
			ProjectSlugTagTotal:   audit.Summary.ProjectSlugTagTotal,
			SingletonTagsTotal:    audit.Summary.SingletonTagsTotal,
			OversizedNotesTotal:   audit.Summary.OversizedNotesTotal,
			OldKeylessTotal:       audit.Summary.OldKeylessTotal,
		},
		UnresolvedLinks: auditSectionUnresolvedLinks{
			Items: links, Total: audit.Summary.UnresolvedLinksTotal, Truncated: audit.UnresolvedLinksTrunc,
		},
		StaleInsights: auditSectionAgedInsights{
			Items: toAuditAgedInsightResponses(audit.StaleInsights), Total: audit.Summary.StaleInsightsTotal, Truncated: audit.StaleInsightsTrunc,
		},
		AgingActivePlans: auditSectionAgedInsights{
			Items: toAuditAgedInsightResponses(audit.AgingActivePlans), Total: audit.Summary.AgingActivePlansTotal, Truncated: audit.AgingActivePlansTrunc,
		},
		TagHygiene: auditTagHygieneResponse{
			ProjectSlugTag: auditSectionInsightRefs{
				Items: slugRefs, Total: audit.Summary.ProjectSlugTagTotal, Truncated: audit.ProjectSlugTagTrunc,
			},
			SingletonTags: auditSectionSingletonTags{
				Items: singletons, Total: audit.Summary.SingletonTagsTotal, Truncated: audit.SingletonTagsTrunc,
			},
		},
		OversizedNotes: auditSectionOversizedNotes{
			Items: oversized, Total: audit.Summary.OversizedNotesTotal, Truncated: audit.OversizedNotesTrunc,
		},
		OldKeylessInsights: auditSectionAgedInsights{
			Items: toAuditAgedInsightResponses(audit.OldKeylessInsights), Total: audit.Summary.OldKeylessTotal, Truncated: audit.OldKeylessTrunc,
		},
	}
}

func (ms *mcpServer) insightUpdate(ctx context.Context, req *mcp.CallToolRequest, in insightUpdateInput) (*mcp.CallToolResult, any, error) {
	ms.logger(ctx).InfoContext(ctx, "insight_update call", slog.String("user_id", req.Extra.TokenInfo.UserID))
	if err := requireScope(req, "insights:write"); err != nil {
		return nil, nil, err
	}
	if ms.store == nil {
		return nil, nil, fmt.Errorf("database not configured")
	}
	user, org, err := ms.resolveUserAndOrg(ctx, req.Extra.TokenInfo.UserID)
	if err != nil {
		return nil, nil, err
	}
	insightID, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid insight ID: %w", err)
	}
	var tags []string
	if in.Tags != nil {
		tags = normaliseTags(in.Tags)
	}
	insight, err := ms.store.UpdateInsight(ctx, store.UpdateInsightParams{
		OrgID:            org.ID,
		InsightID:        insightID,
		Title:            in.Title,
		Content:          in.Content,
		Tags:             tags,
		Category:         in.Category,
		Status:           in.Status,
		SupersededBy:     in.SupersededBy,
		Verify:           in.Verify,
		ChangedBy:        user.ID,
		ExpectedRevision: in.ExpectedRevision,
	})
	if result, ok, resultErr := revisionConflictResult(err); ok {
		return result, nil, resultErr
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, fmt.Errorf("insight %q not found or already deleted", in.ID)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("update insight: %w", err)
	}
	response := toInsightResponse(insight)
	if insight.ContentChanged {
		warnings := toInsightLinkWarningResponses(insight.LinkWarnings)
		response.LinkWarnings = &warnings
	} else if superseding := supersedingWarnings(insight.LinkWarnings); len(superseding) > 0 {
		warnings := toInsightLinkWarningResponses(superseding)
		response.LinkWarnings = &warnings
	}
	return jsonResult(response)
}

func supersedingWarnings(warnings []store.InsightLinkWarning) []store.InsightLinkWarning {
	var out []store.InsightLinkWarning
	for _, w := range warnings {
		if w.Code == store.InsightWarningUnresolvedSuperseding || w.Code == store.InsightWarningInactiveSuperseding {
			out = append(out, w)
		}
	}
	return out
}

func requireScope(req *mcp.CallToolRequest, scope string) error {
	if !slices.Contains(req.Extra.TokenInfo.Scopes, scope) {
		return fmt.Errorf("token missing required scope %q", scope)
	}
	return nil
}

// resolveUserAndOrg looks up the user by UUID (from JWT sub) and their personal org.
func (ms *mcpServer) resolveUserAndOrg(ctx context.Context, userIDStr string) (*store.User, *store.Org, error) {
	ms.logger(ctx).InfoContext(ctx, "resolveUserAndOrg call", slog.String("user_id", userIDStr))
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid user ID in token: %w", err)
	}
	user, err := ms.store.GetUserByID(ctx, userID)
	if err != nil {
		return nil, nil, fmt.Errorf("user not found — please re-authenticate: %w", err)
	}
	org, err := ms.store.GetPersonalOrgByUserID(ctx, user.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("personal org not found — please re-authenticate: %w", err)
	}
	return user, org, nil
}

func toInsightResponse(f *store.Insight) insightResponse {
	return insightResponse{
		ID:           f.ID.String(),
		Key:          f.Key,
		Title:        f.Title,
		Content:      f.Content,
		Snippet:      f.Snippet,
		Tags:         f.Tags,
		Category:     f.Category,
		Source:       f.Source,
		Status:       f.Status,
		SupersededBy: f.SupersededBy,
		UpdatedAt:    f.UpdatedAt.Format(time.RFC3339),
		VerifiedAt:   f.VerifiedAt.Format(time.RFC3339),
		Revision:     f.Revision,
	}
}

func toInsightResponses(insights []*store.Insight) []insightResponse {
	out := make([]insightResponse, len(insights))
	for i, f := range insights {
		out[i] = toInsightResponse(f)
	}
	return out
}

func toInsightSearchHitResponses(hits []*store.InsightSearchHit) []insightSearchHitResponse {
	out := make([]insightSearchHitResponse, len(hits))
	for i, hit := range hits {
		insight := hit.Insight
		out[i] = insightSearchHitResponse{
			ID:           insight.ID.String(),
			Key:          insight.Key,
			Title:        insight.Title,
			Snippet:      hit.Snippet,
			Tags:         insight.Tags,
			Category:     insight.Category,
			Source:       insight.Source,
			Status:       insight.Status,
			SupersededBy: insight.SupersededBy,
			UpdatedAt:    insight.UpdatedAt.Format(time.RFC3339),
			VerifiedAt:   insight.VerifiedAt.Format(time.RFC3339),
			Revision:     insight.Revision,
		}
	}
	return out
}

func jsonResult(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal result: %w", err)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
	}, nil, nil
}

func revisionConflictResult(err error) (*mcp.CallToolResult, bool, error) {
	var conflict *store.RevisionConflictError
	if !errors.As(err, &conflict) {
		return nil, false, nil
	}
	result, marshalErr := codedToolErrorResult(map[string]any{
		toolErrorCodeProperty: "revision_conflict",
		"expected_revision":   conflict.Expected,
		"current_revision":    conflict.Current,
	})
	return result, true, marshalErr
}

func codedToolErrorResult(body map[string]any) (*mcp.CallToolResult, error) {
	result, _, err := jsonResult(body)
	if result != nil {
		result.IsError = true
	}
	return result, err
}

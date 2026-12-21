package wideevent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"

	"github.com/wolfeidau/starlogz/internal/ctxlog"
)

const (
	SchemaVersion         = 3
	maxClientIDBytes      = 2048
	maxEdgeRequestIDBytes = 128
	maxTelemetryBytes     = 512
	publishTimeout        = 400 * time.Millisecond
)

type Name string

const (
	OAuthAuthorizationCompleted             Name = "oauth.authorization.completed"
	OAuthAuthorizationConfirmationCompleted Name = "oauth.authorization_confirmation.completed"
	OAuthGitHubCallbackCompleted            Name = "oauth.github_callback.completed"
	OAuthTokenExchangeCompleted             Name = "oauth.token_exchange.completed" //nolint:gosec // Event name, not a credential.
	OAuthRefreshCompleted                   Name = "oauth.refresh.completed"
	UILoginCompleted                        Name = "ui.login.completed"
	UISessionCreated                        Name = "ui.session.created"
	UISessionRevoked                        Name = "ui.session.revoked"
	MCPToolCallCompleted                    Name = "mcp.tool_call.completed"
	OperatorWebSessionRevokeCompleted       Name = "operator.web_session_revoke.completed"
	OperatorOAuthGrantRevokeCompleted       Name = "operator.oauth_grant_revoke.completed"
)

const (
	AttributeTool              = "tool"
	AttributeResultCountBucket = "result_count_bucket"
	ToolWhoami                 = "whoami"
	ToolProjectEnsure          = "project_ensure"
	ToolProjectList            = "project_list"
	ToolInsightWrite           = "insight_write"
	ToolInsightGet             = "insight_get"
	ToolInsightHistory         = "insight_history"
	ToolInsightRestore         = "insight_restore"
	ToolInsightSearch          = "insight_search"
	ToolInsightList            = "insight_list"
	ToolInsightUpdate          = "insight_update"
	ToolInsightDelete          = "insight_delete"
	ToolInsightListTags        = "insight_list_tags"
	ToolInsightAudit           = "insight_audit"
)

const (
	ResultCountZero       = "0"
	ResultCountOneToTen   = "1-10"
	ResultCountElevenTo50 = "11-50"
	ResultCount51To100    = "51-100"
	ResultCount101To200   = "101-200"
	ResultCountOver200    = "201+"
)

type Outcome string

const (
	OutcomeSuccess Outcome = "success"
	OutcomeFailure Outcome = "failure"
)

const (
	ReasonCompleted        = "completed"
	ReasonInvalidRequest   = "invalid_request"
	ReasonUnauthorized     = "unauthorized"
	ReasonNotFound         = "not_found"
	ReasonMethodNotAllowed = "method_not_allowed"
	ReasonThrottled        = "throttled"
	ReasonUpstreamError    = "upstream_error"
	ReasonServerError      = "server_error"
	ReasonFailed           = "failed"
)

type Event struct {
	SchemaVersion  int               `json:"schema_version"`
	EventID        string            `json:"event_id"`
	EventName      Name              `json:"event_name"`
	OccurredAt     string            `json:"occurred_at"`
	Environment    string            `json:"environment"`
	ServiceVersion string            `json:"service_version"`
	RequestID      string            `json:"request_id,omitempty"`
	EdgeRequestID  string            `json:"edge_request_id,omitempty"`
	TraceID        string            `json:"trace_id,omitempty"`
	UserID         string            `json:"user_id,omitempty"`
	ClientID       string            `json:"client_id,omitempty"`
	Outcome        Outcome           `json:"outcome"`
	Reason         string            `json:"reason"`
	DurationMS     int64             `json:"duration_ms"`
	Attributes     map[string]string `json:"attributes,omitempty"`
	Telemetry      *Telemetry        `json:"telemetry,omitempty"`
}

type Telemetry struct {
	Context string `json:"context"`
}

type Identity struct {
	UserID   string
	ClientID string
}

type EventPublisher interface {
	Publish(context.Context, Event) error
}

type NoopPublisher struct{}

func (NoopPublisher) Publish(context.Context, Event) error { return nil }

type Emitter struct {
	publisher      EventPublisher
	environment    string
	serviceVersion string
	logger         *slog.Logger
}

func NewEmitter(publisher EventPublisher, environment, serviceVersion string, logger *slog.Logger) (*Emitter, error) {
	if publisher == nil {
		publisher = NoopPublisher{}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	emitter := &Emitter{
		publisher: publisher, environment: environment, serviceVersion: serviceVersion,
		logger: logger.With(slog.String("component", "wideevent")),
	}
	probe := Event{Environment: environment, ServiceVersion: serviceVersion}
	if err := validateDeploymentFields(probe); err != nil {
		return nil, err
	}
	return emitter, nil
}

func NewNoopEmitter() *Emitter {
	emitter, err := NewEmitter(NoopPublisher{}, "local", "devel", nil)
	if err != nil {
		panic(err)
	}
	return emitter
}

func (e *Emitter) Completion(ctx context.Context, name Name, outcome Outcome, reason string, started time.Time, attributes map[string]string) {
	e.completion(ctx, name, outcome, reason, started, attributes, Identity{}, nil)
}

func (e *Emitter) CompletionWithIdentity(ctx context.Context, name Name, outcome Outcome, reason string, started time.Time, attributes map[string]string, identity Identity) {
	e.completion(ctx, name, outcome, reason, started, attributes, identity, nil)
}

func (e *Emitter) CompletionWithIdentityAndTelemetry(ctx context.Context, name Name, outcome Outcome, reason string, started time.Time, attributes map[string]string, identity Identity, telemetry Telemetry) {
	e.completion(ctx, name, outcome, reason, started, attributes, identity, &telemetry)
}

func (e *Emitter) completion(ctx context.Context, name Name, outcome Outcome, reason string, started time.Time, attributes map[string]string, identity Identity, telemetry *Telemetry) {
	event := Event{
		SchemaVersion:  SchemaVersion,
		EventID:        uuid.New().String(),
		EventName:      name,
		OccurredAt:     time.Now().UTC().Format(time.RFC3339Nano),
		Environment:    e.environment,
		ServiceVersion: e.serviceVersion,
		RequestID:      ctxlog.RequestIDFrom(ctx),
		EdgeRequestID:  ctxlog.EdgeRequestIDFrom(ctx),
		UserID:         identity.UserID,
		ClientID:       identity.ClientID,
		Outcome:        outcome,
		Reason:         reason,
		DurationMS:     max(time.Since(started).Milliseconds(), 0),
		Attributes:     attributes,
		Telemetry:      telemetry,
	}
	if spanContext := trace.SpanContextFromContext(ctx); spanContext.IsValid() {
		event.TraceID = spanContext.TraceID().String()
	}
	if err := event.Validate(); err != nil {
		e.logger.WarnContext(ctx, "wide event rejected", slog.String("event_name", string(name)), slog.Any("error", err))
		return
	}

	publishCtx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	if err := e.publisher.Publish(publishCtx, event); err != nil {
		e.logger.WarnContext(ctx, "wide event publish failed", slog.String("event_name", string(name)), slog.Any("error", err))
	}
}

func (e *Emitter) HTTPHandler(name Name, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		started := time.Now()
		rw := &statusWriter{ResponseWriter: w}
		defer func(ctx context.Context) {
			if recovered := recover(); recovered != nil {
				e.Completion(ctx, name, OutcomeFailure, ReasonServerError, started, nil)
				panic(recovered)
			}
			outcome, reason := classifyStatus(rw.statusCode())
			e.Completion(ctx, name, outcome, reason, started, nil)
		}(ctx)
		next.ServeHTTP(rw, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func classifyStatus(status int) (Outcome, string) {
	if status < http.StatusBadRequest {
		return OutcomeSuccess, ReasonCompleted
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return OutcomeFailure, ReasonUnauthorized
	case http.StatusNotFound:
		return OutcomeFailure, ReasonNotFound
	case http.StatusMethodNotAllowed:
		return OutcomeFailure, ReasonMethodNotAllowed
	case http.StatusTooManyRequests:
		return OutcomeFailure, ReasonThrottled
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return OutcomeFailure, ReasonUpstreamError
	default:
		if status >= http.StatusInternalServerError {
			return OutcomeFailure, ReasonServerError
		}
		return OutcomeFailure, ReasonInvalidRequest
	}
}

var (
	deploymentValuePattern = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,128}$`)
	allowedNames           = map[Name]struct{}{
		OAuthAuthorizationCompleted: {}, OAuthGitHubCallbackCompleted: {},
		OAuthAuthorizationConfirmationCompleted: {},
		OAuthTokenExchangeCompleted:             {}, OAuthRefreshCompleted: {},
		UILoginCompleted: {}, UISessionCreated: {}, UISessionRevoked: {},
		MCPToolCallCompleted:              {},
		OperatorWebSessionRevokeCompleted: {}, OperatorOAuthGrantRevokeCompleted: {},
	}
	allowedReasons = map[string]struct{}{
		ReasonCompleted: {}, ReasonInvalidRequest: {}, ReasonUnauthorized: {},
		ReasonNotFound: {}, ReasonMethodNotAllowed: {}, ReasonThrottled: {},
		ReasonUpstreamError: {}, ReasonServerError: {}, ReasonFailed: {},
	}
	allowedTools = map[string]struct{}{
		ToolWhoami: {}, ToolProjectEnsure: {}, ToolProjectList: {},
		ToolInsightWrite: {}, ToolInsightGet: {}, ToolInsightHistory: {}, ToolInsightRestore: {}, ToolInsightSearch: {}, ToolInsightList: {},
		ToolInsightUpdate: {}, ToolInsightDelete: {}, ToolInsightListTags: {}, ToolInsightAudit: {},
	}
	allowedResultCountBuckets = map[string]struct{}{
		ResultCountZero: {}, ResultCountOneToTen: {}, ResultCountElevenTo50: {},
		ResultCount51To100: {}, ResultCount101To200: {}, ResultCountOver200: {},
	}
)

func (e Event) Validate() error {
	if e.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schema_version must be %d", SchemaVersion)
	}
	if _, err := uuid.Parse(e.EventID); err != nil {
		return fmt.Errorf("event_id must be a UUID: %w", err)
	}
	if _, ok := allowedNames[e.EventName]; !ok {
		return fmt.Errorf("unsupported event_name %q", e.EventName)
	}
	if _, err := time.Parse(time.RFC3339Nano, e.OccurredAt); err != nil {
		return fmt.Errorf("occurred_at must be RFC3339: %w", err)
	}
	if err := validateDeploymentFields(e); err != nil {
		return err
	}
	if e.RequestID != "" {
		if _, err := uuid.Parse(e.RequestID); err != nil {
			return fmt.Errorf("request_id must be a UUID: %w", err)
		}
	}
	if e.TraceID != "" {
		if _, err := trace.TraceIDFromHex(e.TraceID); err != nil {
			return fmt.Errorf("trace_id must be valid: %w", err)
		}
	}
	if err := validateEdgeRequestID(e.EdgeRequestID); err != nil {
		return err
	}
	if err := validateIdentity(e); err != nil {
		return err
	}
	if e.Outcome != OutcomeSuccess && e.Outcome != OutcomeFailure {
		return fmt.Errorf("unsupported outcome %q", e.Outcome)
	}
	if _, ok := allowedReasons[e.Reason]; !ok {
		return fmt.Errorf("unsupported reason %q", e.Reason)
	}
	if e.Outcome == OutcomeSuccess && e.Reason != ReasonCompleted {
		return fmt.Errorf("successful events must use reason %q", ReasonCompleted)
	}
	if e.Outcome == OutcomeFailure && e.Reason == ReasonCompleted {
		return fmt.Errorf("failed events must not use reason %q", ReasonCompleted)
	}
	if e.DurationMS < 0 {
		return fmt.Errorf("duration_ms must not be negative")
	}
	if err := validateTelemetry(e); err != nil {
		return err
	}
	return validateAttributes(e.EventName, e.Outcome, e.Attributes)
}

func validateTelemetry(e Event) error {
	if e.Telemetry == nil {
		if e.EventName == MCPToolCallCompleted && e.Outcome == OutcomeSuccess {
			return errors.New("telemetry is required for successful MCP tool events")
		}
		return nil
	}
	if e.EventName != MCPToolCallCompleted {
		return fmt.Errorf("telemetry is not allowed for %q", e.EventName)
	}
	if e.Telemetry.Context == "" {
		return errors.New("telemetry.context is required")
	}
	if err := validateOpaqueValue(e.Telemetry.Context, maxTelemetryBytes); err != nil {
		return fmt.Errorf("telemetry.context %w", err)
	}
	return nil
}

func validateEdgeRequestID(requestID string) error {
	if requestID == "" {
		return nil
	}
	if err := validateOpaqueValue(requestID, maxEdgeRequestIDBytes); err != nil {
		return fmt.Errorf("edge_request_id %w", err)
	}
	return nil
}

func validateIdentity(e Event) error {
	if e.EventName != MCPToolCallCompleted {
		if e.UserID != "" || e.ClientID != "" {
			return fmt.Errorf("identity fields are not allowed for %q", e.EventName)
		}
		return nil
	}
	if _, err := uuid.Parse(e.UserID); err != nil {
		return fmt.Errorf("user_id must be a UUID: %w", err)
	}
	if e.ClientID == "" {
		return nil
	}
	if err := validateOpaqueValue(e.ClientID, maxClientIDBytes); err != nil {
		return fmt.Errorf("client_id %w", err)
	}
	return nil
}

func validateOpaqueValue(value string, maxBytes int) error {
	if len(value) > maxBytes {
		return fmt.Errorf("must not exceed %d bytes", maxBytes)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("must be valid UTF-8")
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("must not contain control characters")
		}
	}
	return nil
}

func validateDeploymentFields(e Event) error {
	if !deploymentValuePattern.MatchString(e.Environment) {
		return fmt.Errorf("environment must be a bounded deployment identifier")
	}
	if !deploymentValuePattern.MatchString(e.ServiceVersion) {
		return fmt.Errorf("service_version must be a bounded deployment identifier")
	}
	return nil
}

func validateAttributes(name Name, outcome Outcome, attributes map[string]string) error {
	if len(attributes) == 0 {
		if name == MCPToolCallCompleted {
			return fmt.Errorf("tool attribute is required")
		}
		return nil
	}
	if name != MCPToolCallCompleted || len(attributes) > 2 {
		return fmt.Errorf("attributes are not allowed for %q", name)
	}
	tool, ok := attributes[AttributeTool]
	if !ok {
		return fmt.Errorf("only the tool attribute is allowed")
	}
	if _, ok := allowedTools[tool]; !ok {
		return fmt.Errorf("unsupported tool attribute %q", tool)
	}
	for key := range attributes {
		if key != AttributeTool && key != AttributeResultCountBucket {
			return fmt.Errorf("unsupported attribute %q", key)
		}
	}
	bucket, hasBucket := attributes[AttributeResultCountBucket]
	countedTool := tool == ToolInsightHistory || tool == ToolInsightSearch || tool == ToolInsightList || tool == ToolInsightAudit
	if outcome == OutcomeSuccess && countedTool && !hasBucket {
		return fmt.Errorf("result_count_bucket is required for successful %q events", tool)
	}
	if hasBucket && (outcome != OutcomeSuccess || !countedTool) {
		return fmt.Errorf("result_count_bucket is not allowed for this event")
	}
	if hasBucket {
		if _, ok := allowedResultCountBuckets[bucket]; !ok {
			return fmt.Errorf("unsupported result_count_bucket %q", bucket)
		}
	}
	return nil
}

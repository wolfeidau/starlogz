package wideevent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/wolfeidau/starlogz/internal/ctxlog"
)

type capturePublisher struct {
	events []Event
	err    error
}

type deadlinePublisher struct {
	remaining time.Duration
}

func validTelemetry() *Telemetry {
	return &Telemetry{Context: "Recording the tool purpose to understand progress toward the caller's stated project goal and improve service analytics safely."}
}

func (p *deadlinePublisher) Publish(ctx context.Context, _ Event) error {
	deadline, ok := ctx.Deadline()
	if ok {
		p.remaining = time.Until(deadline)
	}
	return nil
}

func (p *capturePublisher) Publish(_ context.Context, event Event) error {
	p.events = append(p.events, event)
	return p.err
}

func TestEmitterBuildsBoundedCorrelatedEvent(t *testing.T) {
	publisher := &capturePublisher{}
	emitter, err := NewEmitter(publisher, "dev", "v1.2.3", slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	requestID := uuid.New().String()
	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1},
		SpanID:  trace.SpanID{1},
	})
	ctx := ctxlog.WithRequestID(t.Context(), requestID)
	ctx = ctxlog.WithEdgeRequestID(ctx, "edge-request_123")
	ctx = trace.ContextWithSpanContext(ctx, spanContext)
	userID := uuid.New().String()
	emitter.CompletionWithIdentityAndTelemetry(ctx, MCPToolCallCompleted, OutcomeSuccess, ReasonCompleted, time.Now(), map[string]string{
		AttributeTool:              ToolInsightSearch,
		AttributeResultCountBucket: ResultCountOneToTen,
	}, Identity{UserID: userID, ClientID: "test-client"}, *validTelemetry())

	require.Len(t, publisher.events, 1)
	event := publisher.events[0]
	require.Equal(t, SchemaVersion, event.SchemaVersion)
	require.Equal(t, MCPToolCallCompleted, event.EventName)
	require.Equal(t, "dev", event.Environment)
	require.Equal(t, "v1.2.3", event.ServiceVersion)
	require.Equal(t, requestID, event.RequestID)
	require.Equal(t, "edge-request_123", event.EdgeRequestID)
	require.Equal(t, spanContext.TraceID().String(), event.TraceID)
	require.Equal(t, userID, event.UserID)
	require.Equal(t, "test-client", event.ClientID)
	require.Equal(t, map[string]string{
		AttributeTool:              ToolInsightSearch,
		AttributeResultCountBucket: ResultCountOneToTen,
	}, event.Attributes)
	require.NoError(t, event.Validate())

	encoded, err := json.Marshal(event)
	require.NoError(t, err)
	for _, prohibited := range []string{"content", "query", "tags", "email", "token", "code", "state", "error"} {
		require.NotContains(t, string(encoded), `"`+prohibited+`"`)
	}
}

func TestHTTPHandlerEmitsSuccessfulAndFailedCompletions(t *testing.T) {
	publisher := &capturePublisher{}
	emitter, err := NewEmitter(publisher, "test", "devel", slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	success := emitter.HTTPHandler(OAuthAuthorizationCompleted, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Redirect(w, &http.Request{}, "https://example.com", http.StatusFound)
	}))
	success.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/oauth2/authorize", nil))

	failure := emitter.HTTPHandler(OAuthAuthorizationCompleted, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	failure.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/oauth2/authorize", nil))

	require.Len(t, publisher.events, 2)
	require.Equal(t, OutcomeSuccess, publisher.events[0].Outcome)
	require.Equal(t, ReasonCompleted, publisher.events[0].Reason)
	require.Equal(t, OutcomeFailure, publisher.events[1].Outcome)
	require.Equal(t, ReasonInvalidRequest, publisher.events[1].Reason)
}

func TestHTTPHandlerEmitsFailureAndRepanics(t *testing.T) {
	publisher := &capturePublisher{}
	emitter, err := NewEmitter(publisher, "test", "devel", slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	handler := emitter.HTTPHandler(OAuthGitHubCallbackCompleted, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))

	require.Panics(t, func() {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/auth/github/callback", nil))
	})
	require.Len(t, publisher.events, 1)
	require.Equal(t, OutcomeFailure, publisher.events[0].Outcome)
	require.Equal(t, ReasonServerError, publisher.events[0].Reason)
}

func TestEmitterRejectsUnboundedAttributes(t *testing.T) {
	publisher := &capturePublisher{}
	var logs bytes.Buffer
	emitter, err := NewEmitter(publisher, "test", "devel", slog.New(slog.NewJSONHandler(&logs, nil)))
	require.NoError(t, err)

	emitter.CompletionWithIdentity(t.Context(), MCPToolCallCompleted, OutcomeSuccess, ReasonCompleted, time.Now(), map[string]string{"query": "private"}, Identity{UserID: uuid.New().String()})

	require.Empty(t, publisher.events)
	require.Contains(t, logs.String(), "wide event rejected")
	require.NotContains(t, logs.String(), "private")
}

func TestEmitterLogsPublishFailureWithoutReturningIt(t *testing.T) {
	publisher := &capturePublisher{err: errors.New("unavailable")}
	var logs bytes.Buffer
	emitter, err := NewEmitter(publisher, "test", "devel", slog.New(slog.NewJSONHandler(&logs, nil)))
	require.NoError(t, err)

	emitter.Completion(t.Context(), UILoginCompleted, OutcomeSuccess, ReasonCompleted, time.Now(), nil)

	require.Len(t, publisher.events, 1)
	require.Contains(t, logs.String(), "wide event publish failed")
	require.Equal(t, 1, strings.Count(logs.String(), "wide event publish failed"))
}

func TestEmitterBoundsPublishTimeout(t *testing.T) {
	publisher := &deadlinePublisher{}
	emitter, err := NewEmitter(publisher, "test", "devel", slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	emitter.Completion(t.Context(), UILoginCompleted, OutcomeSuccess, ReasonCompleted, time.Now(), nil)

	require.Positive(t, publisher.remaining)
	require.LessOrEqual(t, publisher.remaining, publishTimeout)
}

func TestAllEventNamesValidate(t *testing.T) {
	names := []Name{
		OAuthAuthorizationCompleted, OAuthAuthorizationConfirmationCompleted, OAuthGitHubCallbackCompleted,
		OAuthTokenExchangeCompleted, OAuthRefreshCompleted,
		UILoginCompleted, UISessionCreated, UISessionRevoked,
		MCPToolCallCompleted, OperatorWebSessionRevokeCompleted, OperatorOAuthGrantRevokeCompleted,
	}
	for _, name := range names {
		t.Run(string(name), func(t *testing.T) {
			attributes := map[string]string(nil)
			if name == MCPToolCallCompleted {
				attributes = map[string]string{AttributeTool: ToolWhoami}
			}
			event := Event{
				SchemaVersion: SchemaVersion, EventID: uuid.New().String(), EventName: name,
				OccurredAt: time.Now().UTC().Format(time.RFC3339Nano), Environment: "test",
				ServiceVersion: "devel", Outcome: OutcomeSuccess, Reason: ReasonCompleted,
				Attributes: attributes,
			}
			if name == MCPToolCallCompleted {
				event.UserID = uuid.New().String()
				event.ClientID = "test-client"
				event.Telemetry = validTelemetry()
			}
			require.NoError(t, event.Validate())
		})
	}
}

func TestResultCountBucketValidation(t *testing.T) {
	tests := map[string]struct {
		outcome    Outcome
		attributes map[string]string
		wantError  string
	}{
		"successful search with bucket": {
			outcome: OutcomeSuccess,
			attributes: map[string]string{
				AttributeTool:              ToolInsightSearch,
				AttributeResultCountBucket: ResultCountZero,
			},
		},
		"successful list with bucket": {
			outcome: OutcomeSuccess,
			attributes: map[string]string{
				AttributeTool:              ToolInsightList,
				AttributeResultCountBucket: ResultCount101To200,
			},
		},
		"successful history with bucket": {
			outcome: OutcomeSuccess,
			attributes: map[string]string{
				AttributeTool:              ToolInsightHistory,
				AttributeResultCountBucket: ResultCountOneToTen,
			},
		},
		"successful audit with over-200 bucket": {
			outcome: OutcomeSuccess,
			attributes: map[string]string{
				AttributeTool:              ToolInsightAudit,
				AttributeResultCountBucket: ResultCountOver200,
			},
		},
		"successful restore without bucket": {
			outcome:    OutcomeSuccess,
			attributes: map[string]string{AttributeTool: ToolInsightRestore},
		},
		"successful search without bucket": {
			outcome:    OutcomeSuccess,
			attributes: map[string]string{AttributeTool: ToolInsightSearch},
			wantError:  "result_count_bucket is required",
		},
		"failed search without bucket": {
			outcome:    OutcomeFailure,
			attributes: map[string]string{AttributeTool: ToolInsightSearch},
		},
		"bucket on another tool": {
			outcome: OutcomeSuccess,
			attributes: map[string]string{
				AttributeTool:              ToolWhoami,
				AttributeResultCountBucket: ResultCountZero,
			},
			wantError: "result_count_bucket is not allowed",
		},
		"bucket on failed search": {
			outcome: OutcomeFailure,
			attributes: map[string]string{
				AttributeTool:              ToolInsightSearch,
				AttributeResultCountBucket: ResultCountZero,
			},
			wantError: "result_count_bucket is not allowed",
		},
		"unsupported bucket": {
			outcome: OutcomeSuccess,
			attributes: map[string]string{
				AttributeTool:              ToolInsightList,
				AttributeResultCountBucket: "500+",
			},
			wantError: "unsupported result_count_bucket",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			reason := ReasonCompleted
			if test.outcome == OutcomeFailure {
				reason = ReasonFailed
			}
			event := Event{
				SchemaVersion: SchemaVersion, EventID: uuid.New().String(), EventName: MCPToolCallCompleted,
				OccurredAt: time.Now().UTC().Format(time.RFC3339Nano), Environment: "test",
				ServiceVersion: "devel", Outcome: test.outcome, Reason: reason,
				UserID: uuid.New().String(), Attributes: test.attributes,
				Telemetry: validTelemetry(),
			}
			err := event.Validate()
			if test.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func TestIdentityAndEdgeValidation(t *testing.T) {
	base := Event{
		SchemaVersion: SchemaVersion, EventID: uuid.New().String(), EventName: MCPToolCallCompleted,
		OccurredAt: time.Now().UTC().Format(time.RFC3339Nano), Environment: "test",
		ServiceVersion: "devel", Outcome: OutcomeSuccess, Reason: ReasonCompleted,
		UserID: uuid.New().String(), ClientID: "test-client",
		Attributes: map[string]string{AttributeTool: ToolWhoami},
		Telemetry:  validTelemetry(),
	}

	tests := map[string]struct {
		change    func(*Event)
		wantError string
	}{
		"legacy client omitted": {
			change: func(event *Event) { event.ClientID = "" },
		},
		"missing user": {
			change:    func(event *Event) { event.UserID = "" },
			wantError: "user_id must be a UUID",
		},
		"identity on OAuth event": {
			change: func(event *Event) {
				event.EventName = OAuthRefreshCompleted
				event.Attributes = nil
			},
			wantError: "identity fields are not allowed",
		},
		"oversized client": {
			change:    func(event *Event) { event.ClientID = strings.Repeat("x", maxClientIDBytes+1) },
			wantError: "client_id must not exceed 2048 bytes",
		},
		"valid edge request": {
			change: func(event *Event) { event.EdgeRequestID = "opaque/value:=123" },
		},
		"edge control character": {
			change:    func(event *Event) { event.EdgeRequestID = "bad\nvalue" },
			wantError: "edge_request_id must not contain control characters",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			event := base
			test.change(&event)
			err := event.Validate()
			if test.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func TestTelemetryValidation(t *testing.T) {
	base := Event{
		SchemaVersion: SchemaVersion, EventID: uuid.New().String(), EventName: MCPToolCallCompleted,
		OccurredAt: time.Now().UTC().Format(time.RFC3339Nano), Environment: "test",
		ServiceVersion: "devel", Outcome: OutcomeSuccess, Reason: ReasonCompleted,
		UserID: uuid.New().String(), Attributes: map[string]string{AttributeTool: ToolWhoami},
		Telemetry: validTelemetry(),
	}
	tests := map[string]struct {
		change    func(*Event)
		wantError string
	}{
		"successful MCP event requires telemetry": {
			change:    func(event *Event) { event.Telemetry = nil },
			wantError: "telemetry is required",
		},
		"non MCP event cannot include telemetry": {
			change: func(event *Event) {
				event.EventName = OAuthRefreshCompleted
				event.UserID = ""
				event.Attributes = nil
			},
			wantError: "telemetry is not allowed",
		},
		"telemetry context is bounded": {
			change:    func(event *Event) { event.Telemetry = &Telemetry{Context: strings.Repeat("x", maxTelemetryBytes+1)} },
			wantError: "telemetry.context must not exceed",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			event := base
			test.change(&event)
			require.ErrorContains(t, event.Validate(), test.wantError)
		})
	}
}

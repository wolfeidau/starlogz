package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// ErrNotFound is returned when a queried row does not exist.
var ErrNotFound = errors.New("not found")

// ErrInvalidTimeZone is returned when PostgreSQL does not recognise a requested time zone.
var ErrInvalidTimeZone = errors.New("invalid time zone")

// ErrInvalidExpectedRevision is returned for a precondition that cannot apply to the mutation.
var ErrInvalidExpectedRevision = errors.New("invalid expected revision")

var (
	ErrInvalidTargetRevision   = errors.New("invalid target revision")
	ErrInsightRevisionNotFound = errors.New("insight revision not found")
	ErrInsightKeyConflict      = errors.New("insight key conflict")
	ErrInvalidInsightCategory  = errors.New("invalid insight category")
	ErrInvalidInsightStatus    = errors.New("invalid insight status")
	ErrInvalidInsightTitle     = errors.New("invalid insight title")
	ErrInvalidSupersededBy     = errors.New("invalid superseded_by")
	ErrInvalidKeyedFilter      = errors.New("invalid keyed filter")
)

const (
	MaxInsightRevision                = 1<<31 - 1
	MaxInsightTitleChars              = 200
	MaxInsightSearchExcludeIDs        = 100
	MaxInsightSearchSnippetBytes      = 512
	MaxInsightSearchBriefSnippetBytes = 256

	InsightStatusActive     = "active"
	InsightStatusArchived   = "archived"
	InsightStatusSuperseded = "superseded"

	SnippetHighlightStart = "\x1e"
	SnippetHighlightStop  = "\x1f"

	DefaultAuditStaleDays      = 90
	MaxAuditStaleDays          = 3650
	DefaultAuditActivePlanDays = 14
	MaxAuditActivePlanDays     = 365
	DefaultAuditOversizedChars = 1500
	MinAuditOversizedChars     = 200
	MaxAuditOversizedChars     = 50000
	DefaultAuditOldKeylessDays = 30
	MaxAuditOldKeylessDays     = 3650
	DefaultAuditLimit          = 20
	MaxAuditLimit              = 100

	AuditLinkReasonMissingTarget         = "missing_target"
	AuditLinkReasonMissingSupersedingKey = "missing_superseding_key"
	AuditLinkReasonInactiveSuperseding   = "inactive_superseding_key"
)

func IsValidInsightCategory(category string) bool {
	switch category {
	case "fact", "decision", "insight", "preference", "context", "general", "plan", "analysis":
		return true
	default:
		return false
	}
}

func IsValidInsightStatus(status string) bool {
	switch status {
	case InsightStatusActive, InsightStatusArchived, InsightStatusSuperseded:
		return true
	default:
		return false
	}
}

type RevisionConflictError struct {
	Expected int
	Current  int
}

func (e *RevisionConflictError) Error() string {
	return "revision conflict"
}

// Store is the interface satisfied by the postgres.Store implementation.
type Store interface {
	Ping(ctx context.Context) error
	Migrate(ctx context.Context, logger *slog.Logger) error
	Close()

	UpsertUser(ctx context.Context, profile GitHubProfile) (*User, error)
	GetUserByGitHubID(ctx context.Context, githubID int64) (*User, error)
	GetUserByID(ctx context.Context, id uuid.UUID) (*User, error)
	CreateWebSession(ctx context.Context, session WebSession) (*WebSession, error)
	GetWebSessionByTokenHash(ctx context.Context, tokenHash []byte) (*WebSession, error)
	TouchWebSession(ctx context.Context, id uuid.UUID, lastSeenAt, idleExpiresAt time.Time) error
	RevokeWebSessionByTokenHash(ctx context.Context, tokenHash []byte) error
	RevokeWebSessionByID(ctx context.Context, id, actorUserID uuid.UUID) error

	GetPersonalOrgByUserID(ctx context.Context, userID uuid.UUID) (*Org, error)
	ListOrgs(ctx context.Context) ([]*Org, error)

	EnsureProject(ctx context.Context, orgID, createdBy uuid.UUID, slug, name string) (*Project, error)
	ListProjects(ctx context.Context, orgID uuid.UUID) ([]*Project, error)
	GetProjectBySlug(ctx context.Context, orgID uuid.UUID, slug string) (*Project, error)

	UpsertGrant(ctx context.Context, g Grant) error
	GetGrant(ctx context.Context, jti string) (*Grant, error)
	GetGrantByRefreshToken(ctx context.Context, token string) (*Grant, error)
	GetRetiredRefreshToken(ctx context.Context, tokenHash []byte) (*RetiredRefreshToken, error)
	RotateGrant(ctx context.Context, oldToken, oldJTI string, oldJWTExpiry time.Time, g Grant, retired *RetiredRefreshToken) (*Grant, error)
	DeleteGrant(ctx context.Context, jti string, retired *RetiredRefreshToken) error
	RevokeOAuthGrantByID(ctx context.Context, id, actorUserID uuid.UUID, retiredUntil time.Time) error

	StorePendingAuth(ctx context.Context, state string, p PendingAuth) error
	ConsumePendingAuth(ctx context.Context, state string) (*PendingAuth, error)
	StoreAuthorizationConfirmation(ctx context.Context, tokenHash []byte, c AuthorizationConfirmation) error
	CompleteAuthorizationConfirmation(ctx context.Context, tokenHash []byte, approve bool, code string) (*AuthorizationConfirmationResult, error)
	StoreAuthCode(ctx context.Context, code string, c AuthCode) error
	ConsumeAuthCode(ctx context.Context, code string) (*AuthCode, error)

	RevokeToken(ctx context.Context, jti string, expiresAt time.Time) error
	IsTokenRevoked(ctx context.Context, jti string) (bool, error)

	WriteInsight(ctx context.Context, p WriteInsightParams) (*Insight, error)
	GetInsight(ctx context.Context, p GetInsightParams) (*InsightDetail, error)
	UpdateInsight(ctx context.Context, p UpdateInsightParams) (*Insight, error)
	DeleteInsight(ctx context.Context, p DeleteInsightParams) (int, error)
	RestoreInsight(ctx context.Context, p RestoreInsightParams) (*Insight, error)
	ListInsightHistory(ctx context.Context, p ListInsightHistoryParams) (*InsightHistoryPage, error)
	SearchInsights(ctx context.Context, p SearchInsightsParams) (*InsightSearchPage, error)
	ListInsights(ctx context.Context, p ListInsightsParams) (*InsightPage, error)
	ListTags(ctx context.Context, projectID uuid.UUID, limit int) ([]TagCount, error)
	GetProjectDashboard(ctx context.Context, projectID uuid.UUID, loc *time.Location) (*ProjectDashboard, error)
	AuditProject(ctx context.Context, p AuditProjectParams) (*ProjectAudit, error)
	GetOperationsOverview(ctx context.Context, limit int) (*OperationsOverview, error)

	SaveClient(ctx context.Context, c OAuthClient) error
	UpsertClient(ctx context.Context, c OAuthClient) error
	GetClient(ctx context.Context, clientID string) (*OAuthClient, error)
	TouchClient(ctx context.Context, clientID string) error

	ListAuditLog(ctx context.Context, filter AuditLogFilter) ([]*AuditLogEntry, error)
}

// User is a GitHub-authenticated user stored in the database.
type User struct {
	ID               uuid.UUID
	GitHubID         int64
	Email            string
	Login            string
	DisplayName      string
	AvatarURL        string
	ProfileURL       string
	Bio              string
	ProfileUpdatedAt time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

type GitHubProfile struct {
	GitHubID    int64
	Email       string
	Login       string
	DisplayName string
	AvatarURL   string
	ProfileURL  string
	Bio         string
}

type WebSession struct {
	ID            uuid.UUID
	TokenHash     []byte
	UserID        uuid.UUID
	CreatedAt     time.Time
	LastSeenAt    time.Time
	IdleExpiresAt time.Time
	ExpiresAt     time.Time
	RevokedAt     time.Time
}

func HashSessionToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// Org is a tenant boundary; every project belongs to exactly one org.
type Org struct {
	ID        uuid.UUID
	Slug      string
	Name      string
	Kind      string // "personal" or "shared"
	CreatedAt time.Time
}

// Project is a named container for facts owned by an org.
type Project struct {
	ID        uuid.UUID
	OrgID     uuid.UUID
	CreatedBy uuid.UUID
	Slug      string
	Name      string
	CreatedAt time.Time
}

// Insight is a text assertion stored against a project.
type Insight struct {
	ID             uuid.UUID
	ProjectID      uuid.UUID
	Key            string // empty string when no key
	Title          string // empty string when no title
	Content        string
	Snippet        string // populated only for compact list projections
	Tags           []string
	Category       string
	Source         string
	Status         string
	SupersededBy   string
	CreatedBy      uuid.UUID
	CreatedAt      time.Time
	UpdatedAt      time.Time
	VerifiedAt     time.Time
	Revision       int
	ContentChanged bool
	LinkWarnings   []InsightLinkWarning
}

type InsightKeyedFilter string

const (
	InsightKeyedAll     InsightKeyedFilter = "all"
	InsightKeyedOnly    InsightKeyedFilter = "keyed"
	InsightKeyedUnkeyed InsightKeyedFilter = "unkeyed"
)

type ListInsightsParams struct {
	ProjectID  uuid.UUID
	Tag        string
	Statuses   []string // empty defaults to ["active"]
	Categories []string // empty matches all categories
	Keyed      InsightKeyedFilter
	Projection InsightSearchProjection
	Limit      int
	After      *InsightListCursor
}

type InsightListCursor struct {
	UpdatedAt time.Time
	ID        uuid.UUID
}

type InsightPage struct {
	Insights   []*Insight
	NextCursor *InsightListCursor
}

type InsightRevision struct {
	InsightID    uuid.UUID
	Revision     int
	Operation    string
	Key          string
	Title        string
	Content      string
	Tags         []string
	Category     string
	Source       string
	Status       string
	SupersededBy string
	DeletedAt    *time.Time
	ChangedBy    *uuid.UUID
	ChangedAt    time.Time
}

type ListInsightHistoryParams struct {
	ProjectID uuid.UUID
	InsightID uuid.UUID
	Limit     int
	After     *InsightHistoryCursor
}

type InsightHistoryCursor struct {
	Revision int
}

type InsightHistoryPage struct {
	InsightID       uuid.UUID
	Key             string
	CurrentRevision int
	DeletedAt       *time.Time
	Revisions       []*InsightRevision
	NextCursor      *InsightHistoryCursor
}

type SearchInsightsParams struct {
	ProjectID        uuid.UUID
	Query            string
	QueryMode        SearchQueryMode
	Tags             []string
	TagMode          SearchTagMode
	Statuses         []string           // empty defaults to ["active"]
	Categories       []string           // empty matches all categories
	Keyed            InsightKeyedFilter // empty or "all" matches both keyed and unkeyed
	Limit            int
	After            *InsightSearchCursor
	ExcludeIDs       []uuid.UUID
	Projection       InsightSearchProjection
	HighlightSnippet bool
}

type InsightSearchProjection uint8

const (
	InsightSearchProjectionFull InsightSearchProjection = iota
	InsightSearchProjectionStandard
	InsightSearchProjectionBrief
)

type InsightSearchCursor struct {
	Rank      float32
	UpdatedAt time.Time
	ID        uuid.UUID
}

type InsightSearchPage struct {
	Hits       []*InsightSearchHit
	NextCursor *InsightSearchCursor
}

type InsightSearchHit struct {
	Insight *Insight
	Snippet string
}

type InsightLinkWarning struct {
	Code      string
	TargetKey string
}

type GetInsightParams struct {
	ProjectID     uuid.UUID
	InsightID     uuid.UUID
	Key           string
	RelationLimit int
}

type InsightLinkReference struct {
	TargetKey string
	Resolved  bool
	ID        uuid.UUID
	Title     string
	Category  string
	Status    string
	UpdatedAt time.Time
}

type InsightBacklink struct {
	ID        uuid.UUID
	Key       string
	Title     string
	Category  string
	Status    string
	UpdatedAt time.Time
}

type InsightDetail struct {
	Insight            *Insight
	Links              []InsightLinkReference
	Backlinks          []InsightBacklink
	LinkCount          int
	BacklinkCount      int
	LinksTruncated     bool
	BacklinksTruncated bool
}

const (
	InsightLinkWarningUnresolved        = "unresolved_insight_link"
	InsightLinkWarningSelf              = "self_insight_link"
	InsightWarningUnresolvedSuperseding = "unresolved_superseding_key"
	InsightWarningInactiveSuperseding   = "inactive_superseding_key"
)

type SearchQueryMode string

const (
	SearchQueryModeAll    SearchQueryMode = "all"
	SearchQueryModeWeb    SearchQueryMode = "web"
	SearchQueryModePrefix SearchQueryMode = "prefix"
)

type SearchTagMode string

const (
	SearchTagModeAll SearchTagMode = "all"
	SearchTagModeAny SearchTagMode = "any"
)

// WriteInsightParams holds the inputs for Store.WriteInsight.
type WriteInsightParams struct {
	ProjectID    uuid.UUID
	Key          string // empty = no stable key
	Title        *string
	Content      string
	Tags         []string
	Category     string
	Source       string
	Status       string
	SupersededBy *string
	Verify       bool
	CreatedBy    uuid.UUID
	// ExpectedRevision distinguishes an omitted last-write-wins mutation from an explicit precondition.
	ExpectedRevision *int
}

// UpdateInsightParams holds the inputs for Store.UpdateInsight.
// Empty Content/Category/Status means no change. Nil Tags/Title/SupersededBy means no change.
type UpdateInsightParams struct {
	OrgID            uuid.UUID
	InsightID        uuid.UUID
	Title            *string
	Content          string
	Tags             []string
	Category         string
	Status           string
	SupersededBy     *string
	Verify           bool
	ChangedBy        uuid.UUID
	ExpectedRevision *int
}

type DeleteInsightParams struct {
	OrgID            uuid.UUID
	InsightID        uuid.UUID
	ChangedBy        uuid.UUID
	ExpectedRevision *int
}

type RestoreInsightParams struct {
	ProjectID        uuid.UUID
	InsightID        uuid.UUID
	TargetRevision   int
	ExpectedRevision int
	ChangedBy        uuid.UUID
}

// TagCount holds a tag name and its usage frequency within a project.
type TagCount struct {
	Name  string
	Count int
}

// CountBucket holds a named aggregate count.
type CountBucket struct {
	Name  string
	Count int
}

// ActivityBucket holds a single local day's insight revision count.
type ActivityBucket struct {
	Date  string
	Count int
}

// ProjectDashboard holds read-optimized aggregate data for the project dashboard.
type ProjectDashboard struct {
	TotalInsights   int
	ArchivedCount   int
	SupersededCount int
	CategoryCounts  []CountBucket
	SourceCounts    []CountBucket
	TopTags         []CountBucket
	RecentActivity  []ActivityBucket
	RecentInsights  []*Insight
}

type AuditProjectParams struct {
	ProjectID      uuid.UUID
	ProjectSlug    string
	StaleDays      int
	ActivePlanDays int
	OversizedChars int
	OldKeylessDays int
	Limit          int
}

type AuditInsightRef struct {
	ID         uuid.UUID
	Key        string
	Title      string
	Category   string
	Status     string
	UpdatedAt  time.Time
	VerifiedAt time.Time
}

type AuditUnresolvedLink struct {
	Source    AuditInsightRef
	TargetKey string
	Reason    string
}

type AuditAgedInsight struct {
	Insight AuditInsightRef
	AgeDays int
}

type AuditOversizedNote struct {
	Insight    AuditInsightRef
	CharLength int
}

type AuditSingletonTag struct {
	Tag     string
	Insight AuditInsightRef
}

type AuditProjectSummary struct {
	ActiveCount           int
	ArchivedCount         int
	SupersededCount       int
	KeyedCount            int
	UnkeyedCount          int
	UnresolvedLinksTotal  int
	StaleInsightsTotal    int
	AgingActivePlansTotal int
	ProjectSlugTagTotal   int
	SingletonTagsTotal    int
	OversizedNotesTotal   int
	OldKeylessTotal       int
}

type ProjectAudit struct {
	Summary               AuditProjectSummary
	UnresolvedLinks       []AuditUnresolvedLink
	UnresolvedLinksTrunc  bool
	StaleInsights         []AuditAgedInsight
	StaleInsightsTrunc    bool
	AgingActivePlans      []AuditAgedInsight
	AgingActivePlansTrunc bool
	ProjectSlugTagItems   []AuditInsightRef
	ProjectSlugTagTrunc   bool
	SingletonTags         []AuditSingletonTag
	SingletonTagsTrunc    bool
	OversizedNotes        []AuditOversizedNote
	OversizedNotesTrunc   bool
	OldKeylessInsights    []AuditAgedInsight
	OldKeylessTrunc       bool
}

// OperationsOverview contains credential-free service-wide operational data.
type OperationsOverview struct {
	ActiveWebSessions int
	ActiveOAuthGrants int
	RecentWebSessions []*WebSessionSummary
	RecentOAuthGrants []*OAuthGrantSummary
	RecentActions     []*OperatorActionSummary
}

type WebSessionSummary struct {
	ID            uuid.UUID
	UserID        uuid.UUID
	Login         string
	DisplayName   string
	CreatedAt     time.Time
	LastSeenAt    time.Time
	IdleExpiresAt time.Time
	ExpiresAt     time.Time
	RevokedAt     *time.Time
	Active        bool
}

type OAuthGrantSummary struct {
	ID                  uuid.UUID
	UserID              uuid.UUID
	Login               string
	DisplayName         string
	ClientID            string
	ClientName          string
	Scope               string
	JWTExpiresAt        time.Time
	RefreshTokenExpires time.Time
	UpdatedAt           time.Time
	Active              bool
}

type OperatorActionSummary struct {
	ID                uuid.UUID
	ActorUserID       uuid.UUID
	ActorLogin        string
	ActorDisplayName  string
	Action            string
	TargetID          uuid.UUID
	TargetUserID      uuid.UUID
	TargetLogin       string
	TargetDisplayName string
	TargetClientID    string
	CreatedAt         time.Time
}

const (
	OperatorActionWebSessionRevoke = "web_session.revoke"
	OperatorActionOAuthGrantRevoke = "oauth_grant.revoke"
)

// Grant holds a single authorization grant with the associated GitHub App tokens.
// Tokens are stored encrypted at rest; this struct carries plaintext values.
type Grant struct {
	JTI                string
	UserID             uuid.UUID
	OurRefreshToken    string
	ClientID           string
	Scope              string
	AccessToken        string
	RefreshToken       string
	AccessTokenExpiry  time.Time
	RefreshTokenExpiry time.Time
	JWTExpiry          time.Time
	UpdatedAt          time.Time
}

const (
	RetiredRefreshTokenReasonRotated              = "rotated"
	RetiredRefreshTokenReasonGitHubExpired        = "github_expired"
	RetiredRefreshTokenReasonGitHubInvalid        = "github_invalid"
	RetiredRefreshTokenReasonGitHubMissingRefresh = "github_missing_refresh" //nolint:gosec // reason label, not a credential
	RetiredRefreshTokenReasonGrantDeleted         = "grant_deleted"
	RetiredRefreshTokenReasonClientBindingMissing = "client_binding_missing"
	RetiredRefreshTokenReasonOperatorRevoked      = "operator_revoked"
)

// RetiredRefreshToken records hashed refresh tokens after rotation or teardown.
type RetiredRefreshToken struct {
	TokenHash      []byte
	Reason         string
	UserID         uuid.UUID
	ClientID       string
	OldJTI         string
	ReplacementJTI string
	GraceExpiresAt time.Time
	RetainedUntil  time.Time
	CreatedAt      time.Time
}

func HashRefreshToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// OAuthClient is a registered OAuth2 client stored in the database.
type OAuthClient struct {
	ClientID                string
	ClientName              string
	RedirectURIs            []string
	GrantTypes              []string
	ResponseTypes           []string
	TokenEndpointAuthMethod string
	Scope                   string
	IssuedAt                time.Time
	LastUsedAt              time.Time
	ExpiresAt               *time.Time
}

type OAuthClientKind string

const (
	OAuthClientKindRegistered OAuthClientKind = "registered"
	OAuthClientKindCIMD       OAuthClientKind = "cimd"
)

// PendingAuth holds client PKCE and redirect params across the GitHub OAuth2 redirect leg.
type PendingAuth struct {
	ClientID             string
	ClientName           string
	ClientKind           OAuthClientKind
	ClientLogoPNG        []byte
	RedirectURI          string
	Scope                string
	CodeChallenge        string
	ClientState          string
	RefreshAllowed       bool
	ConfirmationRequired bool
}

// AuthorizationConfirmation binds an authenticated identity to the client request awaiting consent.
// GitHub tokens are stored encrypted at rest; this struct carries plaintext values.
type AuthorizationConfirmation struct {
	AuthCode
	ClientName  string
	ClientState string
}

type AuthorizationConfirmationResult struct {
	RedirectURI string
	ClientState string
}

// AuditLogEntry is a single row from the audit_log table.
type AuditLogEntry struct {
	ID        int64
	TableName string
	Operation string // INSERT, UPDATE, DELETE
	OldData   []byte // raw JSONB; nil for INSERT
	NewData   []byte // raw JSONB; nil for DELETE
	ChangedAt time.Time
}

// AuditLogFilter controls which audit_log rows are returned by ListAuditLog.
// Zero values for string fields and a zero Since mean "no filter on that field".
type AuditLogFilter struct {
	TableName string    // optional
	Operation string    // optional: INSERT, UPDATE, DELETE
	Since     time.Time // optional: only entries after this time
	Limit     int       // 0 → default 100; capped at 500
}

// AuthCode holds identity and GitHub tokens between the GitHub callback and token exchange.
// Tokens are stored encrypted at rest; this struct carries plaintext values.
type AuthCode struct {
	Sub                string // internal user UUID (JWT sub)
	GitHubID           int64  // GitHub numeric ID (for logging)
	Email              string
	Scope              string
	CodeChallenge      string
	RedirectURI        string
	ClientID           string
	RefreshAllowed     bool
	AccessToken        string
	RefreshToken       string
	AccessTokenExpiry  time.Time
	RefreshTokenExpiry time.Time
}

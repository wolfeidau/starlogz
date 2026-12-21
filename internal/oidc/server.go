package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/v4/jwa"
	"github.com/lestrrat-go/jwx/v4/jwk"
	"github.com/lestrrat-go/jwx/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/wolfeidau/starlogz/internal/ctxlog"
	"github.com/wolfeidau/starlogz/internal/store"
	"github.com/wolfeidau/starlogz/internal/wideevent"
)

const (
	clientIDClaim         = "client_id"
	maxClientIDClaimBytes = 2048
)

// UserUpserter persists user identity on successful GitHub login.
// Implemented by store.Store via *postgres.Store.
type UserUpserter interface {
	UpsertUser(ctx context.Context, profile store.GitHubProfile) (*store.User, error)
}

// GrantStore persists authorization grants with associated GitHub App tokens.
// RotateGrant atomically swaps the grant row and records the old jti as revoked,
// so a failure of either step leaves both tokens valid (current state) rather
// than the new token live and the old one un-revoked.
type GrantStore interface {
	UpsertGrant(ctx context.Context, g store.Grant) error
	GetGrant(ctx context.Context, jti string) (*store.Grant, error)
	GetGrantByRefreshToken(ctx context.Context, token string) (*store.Grant, error)
	GetRetiredRefreshToken(ctx context.Context, tokenHash []byte) (*store.RetiredRefreshToken, error)
	RotateGrant(ctx context.Context, oldToken, oldJTI string, oldJWTExpiry time.Time, g store.Grant, retired *store.RetiredRefreshToken) (*store.Grant, error)
	DeleteGrant(ctx context.Context, jti string, retired *store.RetiredRefreshToken) error
}

// AuthStateStore persists transient OAuth2 authorization state.
type AuthStateStore interface {
	StorePendingAuth(ctx context.Context, state string, p store.PendingAuth) error
	ConsumePendingAuth(ctx context.Context, state string) (*store.PendingAuth, error)
	StoreAuthorizationConfirmation(ctx context.Context, tokenHash []byte, c store.AuthorizationConfirmation) error
	CompleteAuthorizationConfirmation(ctx context.Context, tokenHash []byte, approve bool, code string) (*store.AuthorizationConfirmationResult, error)
	StoreAuthCode(ctx context.Context, code string, c store.AuthCode) error
	ConsumeAuthCode(ctx context.Context, code string) (*store.AuthCode, error)
}

// RevocationStore persists revoked JWT IDs.
type RevocationStore interface {
	RevokeToken(ctx context.Context, jti string, expiresAt time.Time) error
	IsTokenRevoked(ctx context.Context, jti string) (bool, error)
}

// Config holds construction parameters for Server.
type Config struct {
	BaseURL                      string
	GitHubClientID               string
	GitHubClientSecret           string
	CIMDEnabled                  bool
	ClientIDMetadataResolver     ClientIDMetadataResolver
	Users                        UserUpserter    // optional; nil skips user persistence
	Clients                      ClientStore     // optional; nil skips DCR persistence
	Grants                       GrantStore      // optional; nil skips grant persistence
	AuthState                    AuthStateStore  // required
	Revocation                   RevocationStore // required
	RefreshTokenGracePeriod      *time.Duration  // optional; nil defaults to 30s, 0 disables grace retry
	RetiredRefreshTokenRetention *time.Duration  // optional; nil defaults to 24h
	Events                       *wideevent.Emitter
}

// Server is the OAuth2/OIDC authorization server for the MCP endpoint.
type Server struct {
	baseURL                      *url.URL
	privkey                      jwk.Key
	pubkey                       jwk.Key
	jwksJSON                     []byte
	cimdEnabled                  bool
	authMeta                     *oauthex.AuthServerMeta
	resMeta                      *oauthex.ProtectedResourceMetadata
	github                       gitHubConnector
	users                        UserUpserter
	clients                      ClientStore
	grants                       GrantStore
	clientIDMetadataResolver     ClientIDMetadataResolver
	authState                    AuthStateStore
	revocation                   RevocationStore
	refreshTokenGracePeriod      time.Duration
	retiredRefreshTokenRetention time.Duration
	logger                       *slog.Logger
	events                       *wideevent.Emitter
}

// NewServer constructs an OIDC Server from config and a loaded private key.
func NewServer(cfg Config, privkey jwk.Key) (*Server, error) {
	if cfg.AuthState == nil {
		return nil, fmt.Errorf("Config.AuthState is required")
	}
	if cfg.Revocation == nil {
		return nil, fmt.Errorf("Config.Revocation is required")
	}
	refreshTokenGracePeriod, retiredRefreshTokenRetention, err := resolveRefreshTokenDurations(cfg)
	if err != nil {
		return nil, fmt.Errorf("invalid refresh token config: %w", err)
	}

	base, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse base URL: %w", err)
	}

	pubkey, err := jwk.PublicKeyOf(privkey)
	if err != nil {
		return nil, fmt.Errorf("failed to derive public key: %w", err)
	}

	if err := jwk.AssignKeyID(pubkey); err != nil {
		return nil, fmt.Errorf("failed to assign key ID: %w", err)
	}

	if err := pubkey.Set(jwk.KeyUsageKey, "sig"); err != nil {
		return nil, fmt.Errorf("failed to set key usage: %w", err)
	}
	if err := pubkey.Set(jwk.AlgorithmKey, jwa.ES384()); err != nil {
		return nil, fmt.Errorf("failed to set key algorithm: %w", err)
	}

	kid, ok := pubkey.KeyID()
	if !ok {
		return nil, fmt.Errorf("key ID not set after assignment")
	}

	if err = privkey.Set(jwk.KeyIDKey, kid); err != nil {
		return nil, fmt.Errorf("failed to propagate key ID to private key: %w", err)
	}

	set := jwk.NewSet()
	if err = set.AddKey(pubkey); err != nil {
		return nil, fmt.Errorf("failed to build JWKS: %w", err)
	}

	jwksJSON, err := json.Marshal(set)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal JWKS: %w", err)
	}

	eventEmitter := cfg.Events
	if eventEmitter == nil {
		eventEmitter = wideevent.NewNoopEmitter()
	}

	clientIDMetadataResolver := cfg.ClientIDMetadataResolver
	if cfg.CIMDEnabled && clientIDMetadataResolver == nil {
		clientIDMetadataResolver = newHTTPClientIDMetadataResolver()
	}
	if !cfg.CIMDEnabled {
		clientIDMetadataResolver = nil
	}

	return &Server{
		baseURL:                      base,
		privkey:                      privkey,
		pubkey:                       pubkey,
		jwksJSON:                     jwksJSON,
		cimdEnabled:                  cfg.CIMDEnabled,
		authMeta:                     buildAuthServerMeta(base, cfg.CIMDEnabled),
		resMeta:                      buildProtectedResourceMeta(base),
		github:                       newGitHubConnector(cfg.GitHubClientID, cfg.GitHubClientSecret, base.JoinPath("/auth/github/callback").String()),
		users:                        cfg.Users,
		clients:                      cfg.Clients,
		grants:                       cfg.Grants,
		clientIDMetadataResolver:     clientIDMetadataResolver,
		authState:                    cfg.AuthState,
		revocation:                   cfg.Revocation,
		refreshTokenGracePeriod:      refreshTokenGracePeriod,
		retiredRefreshTokenRetention: retiredRefreshTokenRetention,
		logger:                       slog.Default().With(slog.String("component", "oidc")), //nolint:forbidigo // fallback when oidc.Config does not accept an injected logger
		events:                       eventEmitter,
	}, nil
}

func resolveRefreshTokenDurations(cfg Config) (time.Duration, time.Duration, error) {
	gracePeriod := durationOrDefault(cfg.RefreshTokenGracePeriod, DefaultRefreshTokenGracePeriod)
	if gracePeriod < 0 {
		return 0, 0, fmt.Errorf("refresh token grace period must be >= 0")
	}
	if gracePeriod > maxRefreshTokenGracePeriod {
		return 0, 0, fmt.Errorf("refresh token grace period must be <= %s", maxRefreshTokenGracePeriod)
	}

	retention := durationOrDefault(cfg.RetiredRefreshTokenRetention, DefaultRetiredRefreshTokenRetention)
	if retention <= 0 {
		return 0, 0, fmt.Errorf("retired refresh token retention must be > 0")
	}
	if retention < gracePeriod {
		return 0, 0, fmt.Errorf("retired refresh token retention must be >= refresh token grace period")
	}
	return gracePeriod, retention, nil
}

func durationOrDefault(v *time.Duration, def time.Duration) time.Duration {
	if v != nil {
		return *v
	}
	return def
}

// AuthServerMeta returns the pre-built OAuth2 authorization server metadata.
func (s *Server) AuthServerMeta() *oauthex.AuthServerMeta {
	return s.authMeta
}

// ProtectedResourceMeta returns the pre-built OAuth2 protected resource metadata.
func (s *Server) ProtectedResourceMeta() *oauthex.ProtectedResourceMetadata {
	return s.resMeta
}

// ResourceMetadataURL returns the URL of the protected resource metadata endpoint.
func (s *Server) ResourceMetadataURL() string {
	return s.baseURL.JoinPath("/.well-known/oauth-protected-resource").String()
}

// VerifyJWT validates a bearer token and returns auth info.
func (s *Server) VerifyJWT(ctx context.Context, tokenString string, _ *http.Request) (*auth.TokenInfo, error) {
	verifiedToken, err := jwt.ParseString(tokenString, jwt.WithKey(jwa.ES384(), s.pubkey))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", auth.ErrInvalidToken, err)
	}

	iss, ok := verifiedToken.Issuer()
	if !ok || iss != s.baseURL.String() {
		return nil, fmt.Errorf("%w: invalid issuer", auth.ErrInvalidToken)
	}

	aud, ok := verifiedToken.Audience()
	if !ok {
		return nil, fmt.Errorf("%w: missing aud claim", auth.ErrInvalidToken)
	}
	resourceURL := s.baseURL.JoinPath("/mcp").String()
	audValid := slices.Contains(aud, resourceURL)
	if !audValid {
		return nil, fmt.Errorf("%w: token audience does not include resource", auth.ErrInvalidToken)
	}

	jti, ok := verifiedToken.JwtID()
	if !ok || jti == "" {
		return nil, fmt.Errorf("%w: missing jti claim", auth.ErrInvalidToken)
	}

	ctx = ctxlog.WithLogger(ctx, ctxlog.LoggerFrom(ctx).With(slog.String("jti", jti)))

	revoked, err := s.revocation.IsTokenRevoked(ctx, jti)
	if err != nil {
		ctxlog.LoggerFrom(ctx).WarnContext(ctx, "token rejected: revocation check failed", slog.Any("error", err))
		return nil, fmt.Errorf("%w: revocation check failed: %w", auth.ErrInvalidToken, err)
	}
	if revoked {
		ctxlog.LoggerFrom(ctx).WarnContext(ctx, "token rejected: revoked")
		return nil, fmt.Errorf("%w: token has been revoked", auth.ErrInvalidToken)
	}

	scope, err := jwt.Get[string](verifiedToken, "scope")
	if err != nil {
		ctxlog.LoggerFrom(ctx).WarnContext(ctx, "token rejected: missing scope claim", slog.Any("error", err))
		return nil, fmt.Errorf("%w: invalid token claims", auth.ErrInvalidToken)
	}

	if scope == "" {
		ctxlog.LoggerFrom(ctx).WarnContext(ctx, "token rejected: empty scope claim")
		return nil, fmt.Errorf("%w: missing scope claim", auth.ErrInvalidToken)
	}

	expiresAt, ok := verifiedToken.Expiration()
	if !ok {
		ctxlog.LoggerFrom(ctx).WarnContext(ctx, "token rejected: missing expiration claim")
		return nil, fmt.Errorf("%w: missing expiration claim", auth.ErrInvalidToken)
	}

	sub, ok := verifiedToken.Subject()
	if !ok || sub == "" {
		ctxlog.LoggerFrom(ctx).WarnContext(ctx, "token rejected: missing sub claim")
		return nil, fmt.Errorf("%w: missing sub claim", auth.ErrInvalidToken)
	}

	var extra map[string]any
	clientID, err := jwt.Get[string](verifiedToken, clientIDClaim)
	if err == nil {
		if err := validateClientIDClaim(clientID); err != nil {
			ctxlog.LoggerFrom(ctx).WarnContext(ctx, "token rejected: invalid client_id claim")
			return nil, fmt.Errorf("%w: invalid client_id claim", auth.ErrInvalidToken)
		}
		extra = map[string]any{clientIDClaim: clientID}
	} else if !errors.Is(err, jwt.ClaimNotFoundError{}) {
		ctxlog.LoggerFrom(ctx).WarnContext(ctx, "token rejected: invalid client_id claim type")
		return nil, fmt.Errorf("%w: invalid client_id claim", auth.ErrInvalidToken)
	}

	ctxlog.LoggerFrom(ctx).DebugContext(ctx, "token verified")
	return &auth.TokenInfo{
		UserID:     sub,
		Scopes:     strings.Fields(scope),
		Expiration: expiresAt,
		Extra:      extra,
	}, nil
}

// IssueJWT signs and returns a new ES384 JWT. The caller owns expiration so the
// value matches what's recorded in the grant row and the revoked_tokens entry.
func (s *Server) IssueJWT(sub, clientID, scope, jti string, exp time.Time) (string, error) {
	if err := validateClientIDClaim(clientID); err != nil {
		return "", err
	}
	tok, err := jwt.NewBuilder().
		Issuer(s.baseURL.String()).
		Subject(sub).
		IssuedAt(time.Now()).
		Expiration(exp).
		Audience([]string{s.baseURL.JoinPath("/mcp").String()}).
		Claim("scope", scope).
		Claim("jti", jti).
		Claim(clientIDClaim, clientID).
		Build()
	if err != nil {
		return "", fmt.Errorf("build token: %w", err)
	}

	signed, err := jwt.Sign(tok, jwt.WithKey(jwa.ES384(), s.privkey))
	if err != nil {
		return "", fmt.Errorf("sign token: %w", err)
	}

	return string(signed), nil
}

func validateClientIDClaim(clientID string) error {
	if clientID == "" {
		return fmt.Errorf("client_id must not be empty")
	}
	if len(clientID) > maxClientIDClaimBytes {
		return fmt.Errorf("client_id must not exceed %d bytes", maxClientIDClaimBytes)
	}
	return nil
}

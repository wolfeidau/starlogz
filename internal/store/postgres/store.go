package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wolfeidau/starlogz/internal/ctxlog"
	"github.com/wolfeidau/starlogz/internal/insightlinks"
	"github.com/wolfeidau/starlogz/internal/store"
)

var _ store.Store = (*Store)(nil)

// dbtx is satisfied by both *pgxpool.Pool and pgx.Tx, letting query helpers
// run either directly against the pool or within an explicit transaction.
type dbtx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Store wraps a pgxpool and exposes domain-level query methods.
type Store struct {
	pool *pgxpool.Pool
	enc  *store.Encryptor
}

// New connects to PostgreSQL and returns a Store. Call Migrate before first use.
func New(ctx context.Context, dsn string, enc *store.Encryptor) (*Store, error) {
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}

	return &Store{pool: pool, enc: enc}, nil
}

// Close releases all pooled connections.
func (s *Store) Close() {
	s.pool.Close()
}

// Ping verifies the database connection is alive.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// Migrate runs all pending SQL migrations under an advisory lock.
func (s *Store) Migrate(ctx context.Context, logger *slog.Logger) error {
	return RunMigrations(ctx, s.pool, logger)
}

// CheckSchema verifies the database has every embedded migration applied without running any.
func (s *Store) CheckSchema(ctx context.Context, logger *slog.Logger) error {
	want, err := latestMigrationVersion(ctx, logger)
	if err != nil {
		return err
	}

	var have int
	err = s.pool.QueryRow(ctx, `SELECT COALESCE(max(version), 0) FROM schema_migrations`).Scan(&have)
	if err != nil {
		// schema_migrations doesn't exist yet — no migration has run
		if !strings.Contains(err.Error(), "does not exist") {
			return fmt.Errorf("query schema version: %w", err)
		}
		have = 0
	}
	if have < want {
		return fmt.Errorf("database schema version %d is behind required version %d; run starlogz-server migrate", have, want)
	}
	return nil
}

// UpsertUser creates or updates a user from GitHub identity. On first login a personal org
// is created and the user is added as owner. Returns the user row.
func (s *Store) UpsertUser(ctx context.Context, profile store.GitHubProfile) (*store.User, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var idStr string
	u := &store.User{}
	var created bool
	err = tx.QueryRow(ctx, `
		INSERT INTO users (github_id, email, login, display_name, avatar_url, profile_url, bio)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (github_id) DO UPDATE
		    SET email              = EXCLUDED.email,
		        login              = EXCLUDED.login,
		        display_name       = EXCLUDED.display_name,
		        avatar_url         = EXCLUDED.avatar_url,
		        profile_url        = EXCLUDED.profile_url,
		        bio                = EXCLUDED.bio,
		        profile_updated_at = now(),
		        updated_at         = now()
		RETURNING id, github_id, email, login, display_name, avatar_url, profile_url, bio,
		          profile_updated_at, created_at, updated_at,
		          (xmax = 0) AS created`,
		profile.GitHubID, profile.Email, profile.Login, profile.DisplayName,
		profile.AvatarURL, profile.ProfileURL, profile.Bio).
		Scan(&idStr, &u.GitHubID, &u.Email, &u.Login, &u.DisplayName, &u.AvatarURL,
			&u.ProfileURL, &u.Bio, &u.ProfileUpdatedAt, &u.CreatedAt, &u.UpdatedAt, &created)
	if err != nil {
		return nil, fmt.Errorf("upsert user: %w", err)
	}
	if u.ID, err = uuid.Parse(idStr); err != nil {
		return nil, fmt.Errorf("parse user id: %w", err)
	}

	if created {
		// Personal org slug is the GitHub login used as a display name only.
		// Uniqueness is not enforced for personal orgs — they are resolved via
		// user ID, never by slug lookup.
		var orgIDStr string
		err = tx.QueryRow(ctx, `
			INSERT INTO orgs (slug, name, kind)
			VALUES ($1, $2, 'personal')
			RETURNING id`,
			profile.Login, profile.Login).Scan(&orgIDStr)
		if err != nil {
			return nil, fmt.Errorf("insert personal org: %w", err)
		}

		orgID, parseErr := uuid.Parse(orgIDStr)
		if parseErr != nil {
			return nil, fmt.Errorf("parse org id: %w", parseErr)
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO org_members (org_id, user_id, role)
			VALUES ($1, $2, 'owner')`,
			orgID, u.ID)
		if err != nil {
			return nil, fmt.Errorf("insert org member: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return u, nil
}

// GetUserByGitHubID looks up a user by GitHub numeric ID.
// Returns ErrNotFound if no matching row exists.
func (s *Store) GetUserByGitHubID(ctx context.Context, githubID int64) (*store.User, error) {
	s.logger(ctx).DebugContext(ctx, "getting user by github id", slog.Int64("github_id", githubID))

	var idStr string
	u := &store.User{}
	err := s.pool.QueryRow(ctx, `
		SELECT id, github_id, email, login, display_name, avatar_url, profile_url, bio,
		       profile_updated_at, created_at, updated_at
		FROM users WHERE github_id = $1`,
		githubID).Scan(&idStr, &u.GitHubID, &u.Email, &u.Login, &u.DisplayName, &u.AvatarURL,
		&u.ProfileURL, &u.Bio, &u.ProfileUpdatedAt, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user: %w", err)
	}
	var parseErr error
	if u.ID, parseErr = uuid.Parse(idStr); parseErr != nil {
		return nil, fmt.Errorf("parse user id: %w", parseErr)
	}
	return u, nil
}

// GetUserByID looks up a user by internal UUID.
// Returns ErrNotFound if no matching row exists.
func (s *Store) GetUserByID(ctx context.Context, id uuid.UUID) (*store.User, error) {
	s.logger(ctx).DebugContext(ctx, "getting user by id", slog.String("id", id.String()))

	u := &store.User{}
	var idStr string
	err := s.pool.QueryRow(ctx, `
		SELECT id, github_id, email, login, display_name, avatar_url, profile_url, bio,
		       profile_updated_at, created_at, updated_at
		FROM users WHERE id = $1`,
		id).Scan(&idStr, &u.GitHubID, &u.Email, &u.Login, &u.DisplayName, &u.AvatarURL,
		&u.ProfileURL, &u.Bio, &u.ProfileUpdatedAt, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user by id: %w", err)
	}
	var parseErr error
	if u.ID, parseErr = uuid.Parse(idStr); parseErr != nil {
		return nil, fmt.Errorf("parse user id: %w", parseErr)
	}
	return u, nil
}

func (s *Store) CreateWebSession(ctx context.Context, session store.WebSession) (*store.WebSession, error) {
	var idStr, userIDStr string
	var lastSeenAt any
	if !session.LastSeenAt.IsZero() {
		lastSeenAt = session.LastSeenAt
	}
	err := s.pool.QueryRow(ctx, `
		WITH pruned AS (
			DELETE FROM web_sessions
			WHERE revoked_at IS NOT NULL OR idle_expires_at <= now() OR expires_at <= now()
		)
		INSERT INTO web_sessions (token_hash, user_id, last_seen_at, idle_expires_at, expires_at)
		VALUES ($1, $2, COALESCE($3, now()), $4, $5)
		RETURNING id, token_hash, user_id, created_at, last_seen_at, idle_expires_at, expires_at`,
		session.TokenHash, session.UserID, lastSeenAt, session.IdleExpiresAt, session.ExpiresAt).
		Scan(&idStr, &session.TokenHash, &userIDStr, &session.CreatedAt, &session.LastSeenAt,
			&session.IdleExpiresAt, &session.ExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("create web session: %w", err)
	}
	if session.ID, err = uuid.Parse(idStr); err != nil {
		return nil, fmt.Errorf("parse web session id: %w", err)
	}
	if session.UserID, err = uuid.Parse(userIDStr); err != nil {
		return nil, fmt.Errorf("parse web session user id: %w", err)
	}
	return &session, nil
}

func (s *Store) GetWebSessionByTokenHash(ctx context.Context, tokenHash []byte) (*store.WebSession, error) {
	var session store.WebSession
	var idStr, userIDStr string
	err := s.pool.QueryRow(ctx, `
		SELECT id, token_hash, user_id, created_at, last_seen_at, idle_expires_at, expires_at
		FROM web_sessions
		WHERE token_hash = $1 AND revoked_at IS NULL
		  AND idle_expires_at > now() AND expires_at > now()`, tokenHash).
		Scan(&idStr, &session.TokenHash, &userIDStr, &session.CreatedAt, &session.LastSeenAt,
			&session.IdleExpiresAt, &session.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get web session: %w", err)
	}
	if session.ID, err = uuid.Parse(idStr); err != nil {
		return nil, fmt.Errorf("parse web session id: %w", err)
	}
	if session.UserID, err = uuid.Parse(userIDStr); err != nil {
		return nil, fmt.Errorf("parse web session user id: %w", err)
	}
	return &session, nil
}

func (s *Store) TouchWebSession(ctx context.Context, id uuid.UUID, lastSeenAt, idleExpiresAt time.Time) error {
	ct, err := s.pool.Exec(ctx, `
		UPDATE web_sessions
		SET last_seen_at = $2, idle_expires_at = LEAST($3, expires_at)
		WHERE id = $1 AND revoked_at IS NULL
		  AND idle_expires_at > now() AND expires_at > now()`, id, lastSeenAt, idleExpiresAt)
	if err != nil {
		return fmt.Errorf("touch web session: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *Store) RevokeWebSessionByTokenHash(ctx context.Context, tokenHash []byte) error {
	ct, err := s.pool.Exec(ctx, `
		UPDATE web_sessions SET revoked_at = now()
		WHERE token_hash = $1 AND revoked_at IS NULL`, tokenHash)
	if err != nil {
		return fmt.Errorf("revoke web session: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *Store) RevokeWebSessionByID(ctx context.Context, id, actorUserID uuid.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin revoke web session: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var targetUserIDStr string
	var revokedAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT user_id, revoked_at
		FROM web_sessions
		WHERE id = $1
		FOR UPDATE`, id).Scan(&targetUserIDStr, &revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("get web session for revocation: %w", err)
	}
	targetUserID, err := uuid.Parse(targetUserIDStr)
	if err != nil {
		return fmt.Errorf("parse web session user id: %w", err)
	}
	if revokedAt != nil {
		return nil
	}

	if _, err := tx.Exec(ctx, `
		UPDATE web_sessions
		SET revoked_at = now()
		WHERE id = $1`, id); err != nil {
		return fmt.Errorf("revoke web session by id: %w", err)
	}
	if err := insertOperatorAction(ctx, tx, actorUserID, store.OperatorActionWebSessionRevoke, id, targetUserID, ""); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit web session revocation: %w", err)
	}
	return nil
}

// GetPersonalOrgByUserID returns the personal org for the given user.
// Returns ErrNotFound if the user has no personal org.
func (s *Store) GetPersonalOrgByUserID(ctx context.Context, userID uuid.UUID) (*store.Org, error) {
	s.logger(ctx).DebugContext(ctx, "getting personal org by user id", slog.String("user_id", userID.String()))

	o := &store.Org{}
	var idStr string
	err := s.pool.QueryRow(ctx, `
		SELECT o.id, o.slug, o.name, o.kind, o.created_at
		FROM orgs o
		JOIN org_members om ON om.org_id = o.id
		WHERE om.user_id = $1 AND o.kind = 'personal'`,
		userID).Scan(&idStr, &o.Slug, &o.Name, &o.Kind, &o.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get personal org: %w", err)
	}
	var parseErr error
	if o.ID, parseErr = uuid.Parse(idStr); parseErr != nil {
		return nil, fmt.Errorf("parse org id: %w", parseErr)
	}
	return o, nil
}

// ListOrgs returns every org, ordered by kind then name.
func (s *Store) ListOrgs(ctx context.Context) ([]*store.Org, error) {
	s.logger(ctx).DebugContext(ctx, "listing orgs")

	rows, err := s.pool.Query(ctx, `
		SELECT id, slug, name, kind, created_at
		FROM orgs
		ORDER BY kind, name`)
	if err != nil {
		return nil, fmt.Errorf("list orgs: %w", err)
	}
	defer rows.Close()
	var orgs []*store.Org
	for rows.Next() {
		o := &store.Org{}
		var idStr string
		if err := rows.Scan(&idStr, &o.Slug, &o.Name, &o.Kind, &o.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan org: %w", err)
		}
		var parseErr error
		if o.ID, parseErr = uuid.Parse(idStr); parseErr != nil {
			return nil, fmt.Errorf("parse org id: %w", parseErr)
		}
		orgs = append(orgs, o)
	}
	return orgs, rows.Err()
}

// EnsureProject creates the project if it does not exist and returns it.
// If it already exists the name is updated to match the provided value.
func (s *Store) EnsureProject(ctx context.Context, orgID, createdBy uuid.UUID, slug, name string) (*store.Project, error) {
	s.logger(ctx).DebugContext(ctx, "ensuring project", slog.String("org_id", orgID.String()), slog.String("created_by", createdBy.String()), slog.String("slug", slug), slog.String("name", name))
	return ensureProjectTx(ctx, s.pool, orgID, createdBy, slug, name)
}

func ensureProjectTx(ctx context.Context, db dbtx, orgID, createdBy uuid.UUID, slug, name string) (*store.Project, error) {
	p := &store.Project{}
	var idStr, orgIDStr, createdByStr string
	err := db.QueryRow(ctx, `
		INSERT INTO projects (org_id, created_by, slug, name)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (org_id, slug) DO UPDATE SET name = EXCLUDED.name
		RETURNING id, org_id, created_by, slug, name, created_at`,
		orgID, createdBy, slug, name).
		Scan(&idStr, &orgIDStr, &createdByStr, &p.Slug, &p.Name, &p.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("ensure project: %w", err)
	}
	var parseErr error
	if p.ID, parseErr = uuid.Parse(idStr); parseErr != nil {
		return nil, fmt.Errorf("parse project id: %w", parseErr)
	}
	if p.OrgID, parseErr = uuid.Parse(orgIDStr); parseErr != nil {
		return nil, fmt.Errorf("parse org id: %w", parseErr)
	}
	if p.CreatedBy, parseErr = uuid.Parse(createdByStr); parseErr != nil {
		return nil, fmt.Errorf("parse created_by: %w", parseErr)
	}
	return p, nil
}

// ListProjects returns all projects in the org, ordered by name.
func (s *Store) ListProjects(ctx context.Context, orgID uuid.UUID) ([]*store.Project, error) {
	s.logger(ctx).DebugContext(ctx, "listing projects", slog.String("org_id", orgID.String()))

	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, created_by, slug, name, created_at
		FROM projects WHERE org_id = $1
		ORDER BY name`,
		orgID)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()
	var projects []*store.Project
	for rows.Next() {
		p := &store.Project{}
		var idStr, orgIDStr, createdByStr string
		if err := rows.Scan(&idStr, &orgIDStr, &createdByStr, &p.Slug, &p.Name, &p.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan project: %w", err)
		}
		var parseErr error
		if p.ID, parseErr = uuid.Parse(idStr); parseErr != nil {
			return nil, fmt.Errorf("parse project id: %w", parseErr)
		}
		if p.OrgID, parseErr = uuid.Parse(orgIDStr); parseErr != nil {
			return nil, fmt.Errorf("parse org id: %w", parseErr)
		}
		if p.CreatedBy, parseErr = uuid.Parse(createdByStr); parseErr != nil {
			return nil, fmt.Errorf("parse created_by: %w", parseErr)
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

// GetProjectBySlug fetches a project by org and slug.
// Returns ErrNotFound if no matching row exists.
func (s *Store) GetProjectBySlug(ctx context.Context, orgID uuid.UUID, slug string) (*store.Project, error) {
	s.logger(ctx).DebugContext(ctx, "getting project by slug", slog.String("org_id", orgID.String()), slog.String("slug", slug))

	p := &store.Project{}
	var idStr, orgIDStr, createdByStr string
	err := s.pool.QueryRow(ctx, `
		SELECT id, org_id, created_by, slug, name, created_at
		FROM projects WHERE org_id = $1 AND slug = $2`,
		orgID, slug).Scan(&idStr, &orgIDStr, &createdByStr, &p.Slug, &p.Name, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get project: %w", err)
	}
	var parseErr error
	if p.ID, parseErr = uuid.Parse(idStr); parseErr != nil {
		return nil, fmt.Errorf("parse project id: %w", parseErr)
	}
	if p.OrgID, parseErr = uuid.Parse(orgIDStr); parseErr != nil {
		return nil, fmt.Errorf("parse org id: %w", parseErr)
	}
	if p.CreatedBy, parseErr = uuid.Parse(createdByStr); parseErr != nil {
		return nil, fmt.Errorf("parse created_by: %w", parseErr)
	}
	return p, nil
}

// UpsertGrant inserts or replaces a grant row and lazily prunes expired grants
// for the same GitHub user within the same transaction.
func (s *Store) UpsertGrant(ctx context.Context, g store.Grant) error {
	s.logger(ctx).DebugContext(ctx, "upserting grant")

	if s.enc == nil {
		return fmt.Errorf("encryption key not configured")
	}
	if g.OurRefreshToken == "" {
		return fmt.Errorf("our refresh token is required")
	}
	if g.RefreshToken == "" {
		return fmt.Errorf("GitHub refresh token is required")
	}
	encAccess, err := s.enc.Seal(g.AccessToken)
	if err != nil {
		return fmt.Errorf("encrypt access token: %w", err)
	}
	encRefresh, err := s.enc.Seal(g.RefreshToken)
	if err != nil {
		return fmt.Errorf("encrypt refresh token: %w", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var clientID *string
	if g.ClientID != "" {
		clientID = &g.ClientID
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO grants (jti, user_id, our_refresh_token, client_id, scope,
		                    access_token, refresh_token,
		                    access_token_expiry, refresh_token_expiry, jwt_expiry)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (jti) DO UPDATE
		    SET our_refresh_token     = EXCLUDED.our_refresh_token,
		        client_id             = EXCLUDED.client_id,
		        scope                 = EXCLUDED.scope,
		        access_token          = EXCLUDED.access_token,
		        refresh_token         = EXCLUDED.refresh_token,
		        access_token_expiry   = EXCLUDED.access_token_expiry,
		        refresh_token_expiry  = EXCLUDED.refresh_token_expiry,
		        jwt_expiry            = EXCLUDED.jwt_expiry,
		        updated_at            = now()`,
		g.JTI, g.UserID, g.OurRefreshToken, clientID, g.Scope, encAccess, encRefresh,
		g.AccessTokenExpiry, g.RefreshTokenExpiry, g.JWTExpiry,
	)
	if err != nil {
		return fmt.Errorf("insert grant: %w", err)
	}

	_, err = tx.Exec(ctx,
		`DELETE FROM grants WHERE user_id = $1 AND client_id IS NOT DISTINCT FROM $2 AND jwt_expiry < now() AND jti != $3`,
		g.UserID, clientID, g.JTI,
	)
	if err != nil {
		return fmt.Errorf("prune grants: %w", err)
	}

	return tx.Commit(ctx)
}

// GetGrant fetches and decrypts a grant by JWT ID.
func (s *Store) GetGrant(ctx context.Context, jti string) (*store.Grant, error) {
	s.logger(ctx).DebugContext(ctx, "getting grant by jti", slog.String("jti", jti))

	if s.enc == nil {
		return nil, fmt.Errorf("encryption key not configured")
	}
	return s.scanGrant(s.pool.QueryRow(ctx, `
		SELECT jti, user_id, our_refresh_token, COALESCE(client_id,''), scope,
		       access_token, refresh_token,
		       access_token_expiry, refresh_token_expiry, jwt_expiry, updated_at
		FROM grants WHERE jti = $1`, jti))
}

// GetGrantByRefreshToken fetches and decrypts a grant by our_refresh_token.
func (s *Store) GetGrantByRefreshToken(ctx context.Context, token string) (*store.Grant, error) {
	s.logger(ctx).DebugContext(ctx, "getting grant by refresh token")

	if s.enc == nil {
		return nil, fmt.Errorf("encryption key not configured")
	}
	return s.scanGrant(s.pool.QueryRow(ctx, `
		SELECT jti, user_id, our_refresh_token, COALESCE(client_id,''), scope,
		       access_token, refresh_token,
		       access_token_expiry, refresh_token_expiry, jwt_expiry, updated_at
		FROM grants WHERE our_refresh_token = $1`, token))
}

// GetRetiredRefreshToken returns retained metadata for a consumed or deleted refresh token.
func (s *Store) GetRetiredRefreshToken(ctx context.Context, tokenHash []byte) (*store.RetiredRefreshToken, error) {
	s.logger(ctx).DebugContext(ctx, "getting retired refresh token")

	return scanRetiredRefreshToken(s.pool.QueryRow(ctx, `
		SELECT token_hash, reason, user_id, COALESCE(client_id,''), COALESCE(old_jti,''),
		       COALESCE(replacement_jti,''), grace_expires_at, retained_until, created_at
		FROM retired_refresh_tokens
		WHERE token_hash = $1 AND retained_until > now()`, tokenHash))
}

func (s *Store) scanGrant(row pgx.Row) (*store.Grant, error) {
	var g store.Grant
	var userIDStr string
	var encAccess, encRefresh []byte
	err := row.Scan(&g.JTI, &userIDStr, &g.OurRefreshToken, &g.ClientID, &g.Scope,
		&encAccess, &encRefresh,
		&g.AccessTokenExpiry, &g.RefreshTokenExpiry, &g.JWTExpiry, &g.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scan grant: %w", err)
	}
	if g.UserID, err = uuid.Parse(userIDStr); err != nil {
		return nil, fmt.Errorf("parse user_id: %w", err)
	}

	var decErr error
	g.AccessToken, decErr = s.enc.Open(encAccess)
	if decErr != nil {
		return nil, fmt.Errorf("decrypt access token: %w", decErr)
	}
	g.RefreshToken, decErr = s.enc.Open(encRefresh)
	if decErr != nil {
		return nil, fmt.Errorf("decrypt refresh token: %w", decErr)
	}
	return &g, nil
}

func scanRetiredRefreshToken(row pgx.Row) (*store.RetiredRefreshToken, error) {
	var rt store.RetiredRefreshToken
	var userIDStr *string
	var graceExpiresAt *time.Time
	err := row.Scan(&rt.TokenHash, &rt.Reason, &userIDStr, &rt.ClientID, &rt.OldJTI,
		&rt.ReplacementJTI, &graceExpiresAt, &rt.RetainedUntil, &rt.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scan retired refresh token: %w", err)
	}
	if userIDStr != nil {
		parsed, parseErr := uuid.Parse(*userIDStr)
		if parseErr != nil {
			return nil, fmt.Errorf("parse retired token user_id: %w", parseErr)
		}
		rt.UserID = parsed
	}
	if graceExpiresAt != nil {
		rt.GraceExpiresAt = *graceExpiresAt
	}
	return &rt, nil
}

func (s *Store) insertRetiredRefreshTokenTx(ctx context.Context, tx pgx.Tx, rt *store.RetiredRefreshToken) error {
	if rt == nil {
		return nil
	}
	if len(rt.TokenHash) == 0 {
		return fmt.Errorf("retired refresh token hash is required")
	}
	if rt.Reason == "" {
		return fmt.Errorf("retired refresh token reason is required")
	}
	retainedUntil := rt.RetainedUntil
	if retainedUntil.IsZero() {
		retainedUntil = time.Now().Add(24 * time.Hour)
	}
	var userID any
	if rt.UserID != uuid.Nil {
		userID = rt.UserID
	}
	var clientID any
	if rt.ClientID != "" {
		clientID = rt.ClientID
	}
	var oldJTI any
	if rt.OldJTI != "" {
		oldJTI = rt.OldJTI
	}
	var replacementJTI any
	if rt.ReplacementJTI != "" {
		replacementJTI = rt.ReplacementJTI
	}
	var graceExpiresAt any
	if !rt.GraceExpiresAt.IsZero() {
		graceExpiresAt = rt.GraceExpiresAt
	}

	_, err := tx.Exec(ctx, `
		INSERT INTO retired_refresh_tokens
		    (token_hash, reason, user_id, client_id, old_jti, replacement_jti, grace_expires_at, retained_until)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (token_hash) DO UPDATE
		    SET reason           = EXCLUDED.reason,
		        user_id          = EXCLUDED.user_id,
		        client_id        = EXCLUDED.client_id,
		        old_jti          = EXCLUDED.old_jti,
		        replacement_jti  = EXCLUDED.replacement_jti,
		        grace_expires_at = EXCLUDED.grace_expires_at,
		        retained_until   = EXCLUDED.retained_until`,
		rt.TokenHash, rt.Reason, userID, clientID, oldJTI, replacementJTI, graceExpiresAt, retainedUntil)
	if err != nil {
		return fmt.Errorf("insert retired refresh token: %w", err)
	}

	_, err = tx.Exec(ctx, `DELETE FROM retired_refresh_tokens WHERE retained_until < now()`)
	if err != nil {
		return fmt.Errorf("prune retired refresh tokens: %w", err)
	}
	return nil
}

// RotateGrant atomically replaces a grant row identified by oldToken and records
// the old jti as revoked in the same transaction. Returns ErrNotFound if oldToken
// does not match any row (concurrent rotation race).
func (s *Store) RotateGrant(ctx context.Context, oldToken, oldJTI string, oldJWTExpiry time.Time, g store.Grant, retired *store.RetiredRefreshToken) (*store.Grant, error) {
	s.logger(ctx).DebugContext(ctx, "rotating grant",
		slog.String("old_jti", oldJTI),
		slog.Time("old_jwt_expiry", oldJWTExpiry),
		slog.String("new_jti", g.JTI),
		slog.String("client_id", g.ClientID),
	)

	if s.enc == nil {
		return nil, fmt.Errorf("encryption key not configured")
	}
	if g.OurRefreshToken == "" {
		return nil, fmt.Errorf("our refresh token is required")
	}
	if g.RefreshToken == "" {
		return nil, fmt.Errorf("GitHub refresh token is required")
	}
	encAccess, err := s.enc.Seal(g.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("encrypt access token: %w", err)
	}
	encRefresh, err := s.enc.Seal(g.RefreshToken)
	if err != nil {
		return nil, fmt.Errorf("encrypt refresh token: %w", err)
	}

	var clientID *string
	if g.ClientID != "" {
		clientID = &g.ClientID
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var updated store.Grant
	var updatedUserIDStr string
	var encA, encR []byte
	err = tx.QueryRow(ctx, `
		UPDATE grants
		SET jti                  = $2,
		    our_refresh_token    = $3,
		    client_id            = $4,
		    scope                = $5,
		    access_token         = $6,
		    refresh_token        = $7,
		    access_token_expiry  = $8,
		    refresh_token_expiry = $9,
		    jwt_expiry           = $10,
		    updated_at           = now()
		WHERE our_refresh_token = $1
		RETURNING jti, user_id, our_refresh_token, COALESCE(client_id,''), scope,
		          access_token, refresh_token,
		          access_token_expiry, refresh_token_expiry, jwt_expiry, updated_at`,
		oldToken, g.JTI, g.OurRefreshToken, clientID, g.Scope,
		encAccess, encRefresh, g.AccessTokenExpiry, g.RefreshTokenExpiry, g.JWTExpiry,
	).Scan(&updated.JTI, &updatedUserIDStr, &updated.OurRefreshToken, &updated.ClientID, &updated.Scope,
		&encA, &encR,
		&updated.AccessTokenExpiry, &updated.RefreshTokenExpiry, &updated.JWTExpiry, &updated.UpdatedAt)
	if err == nil {
		updated.UserID, err = uuid.Parse(updatedUserIDStr)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("rotate grant: %w", err)
	}

	if oldJTI != "" {
		_, err = tx.Exec(ctx, `
			INSERT INTO revoked_tokens (jti, expires_at)
			VALUES ($1, $2)
			ON CONFLICT (jti) DO NOTHING`,
			oldJTI, oldJWTExpiry)
		if err != nil {
			return nil, fmt.Errorf("revoke old jti: %w", err)
		}
	}

	if err := s.insertRetiredRefreshTokenTx(ctx, tx, retired); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit rotate grant: %w", err)
	}

	updated.AccessToken, err = s.enc.Open(encA)
	if err != nil {
		return nil, fmt.Errorf("decrypt access token: %w", err)
	}
	updated.RefreshToken, err = s.enc.Open(encR)
	if err != nil {
		return nil, fmt.Errorf("decrypt refresh token: %w", err)
	}
	return &updated, nil
}

// DeleteGrant removes a grant row by jti.
func (s *Store) DeleteGrant(ctx context.Context, jti string, retired *store.RetiredRefreshToken) error {
	s.logger(ctx).DebugContext(ctx, "deleting grant by jti", slog.String("jti", jti))

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	ct, err := tx.Exec(ctx, `DELETE FROM grants WHERE jti = $1`, jti)
	if err != nil {
		return fmt.Errorf("delete grant: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	if err := s.insertRetiredRefreshTokenTx(ctx, tx, retired); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) RevokeOAuthGrantByID(ctx context.Context, id, actorUserID uuid.UUID, retiredUntil time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin revoke OAuth grant: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var jti, refreshToken, clientID string
	var targetUserIDStr string
	var jwtExpiry time.Time
	err = tx.QueryRow(ctx, `
		SELECT jti, user_id, our_refresh_token, COALESCE(client_id, ''), jwt_expiry
		FROM grants
		WHERE id = $1
		FOR UPDATE`, id).Scan(&jti, &targetUserIDStr, &refreshToken, &clientID, &jwtExpiry)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("get OAuth grant for revocation: %w", err)
	}
	targetUserID, err := uuid.Parse(targetUserIDStr)
	if err != nil {
		return fmt.Errorf("parse OAuth grant user id: %w", err)
	}

	if jwtExpiry.After(time.Now()) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO revoked_tokens (jti, expires_at)
			VALUES ($1, $2)
			ON CONFLICT (jti) DO NOTHING`, jti, jwtExpiry); err != nil {
			return fmt.Errorf("revoke OAuth grant access token: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM grants WHERE id = $1`, id); err != nil {
		return fmt.Errorf("delete OAuth grant: %w", err)
	}
	if err := s.insertRetiredRefreshTokenTx(ctx, tx, &store.RetiredRefreshToken{
		TokenHash:     store.HashRefreshToken(refreshToken),
		Reason:        store.RetiredRefreshTokenReasonOperatorRevoked,
		UserID:        targetUserID,
		ClientID:      clientID,
		OldJTI:        jti,
		RetainedUntil: retiredUntil,
	}); err != nil {
		return err
	}
	if err := insertOperatorAction(ctx, tx, actorUserID, store.OperatorActionOAuthGrantRevoke, id, targetUserID, clientID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit OAuth grant revocation: %w", err)
	}
	return nil
}

func insertOperatorAction(ctx context.Context, tx pgx.Tx, actorUserID uuid.UUID, action string, targetID, targetUserID uuid.UUID, targetClientID string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO operator_actions
		    (actor_user_id, action, target_id, target_user_id, target_client_id)
		VALUES ($1, $2, $3, $4, $5)`,
		actorUserID, action, targetID, targetUserID, targetClientID)
	if err != nil {
		return fmt.Errorf("record operator action: %w", err)
	}
	return nil
}

// StorePendingAuth persists an authorization state with a 10-minute TTL.
// Lazily prunes all expired rows in the same transaction.
func (s *Store) StorePendingAuth(ctx context.Context, state string, p store.PendingAuth) error {
	s.logger(ctx).DebugContext(ctx, "storing pending auth")

	clientKind := p.ClientKind
	if clientKind == "" {
		clientKind = store.OAuthClientKindRegistered
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		INSERT INTO pending_auths
		    (state, client_id, client_name, client_kind, client_logo_png, redirect_uri, scope,
		     code_challenge, client_state, refresh_allowed, confirmation_required, expires_at)
		VALUES ($1, NULLIF($2,''), $3, $4, COALESCE($5, '\x'::bytea), $6, $7, $8,
		        NULLIF($9,''), $10, $11,
		        now() + interval '10 minutes')`,
		state, p.ClientID, p.ClientName, clientKind, p.ClientLogoPNG, p.RedirectURI, p.Scope,
		p.CodeChallenge, p.ClientState, p.RefreshAllowed, p.ConfirmationRequired)
	if err != nil {
		return fmt.Errorf("insert pending auth: %w", err)
	}

	_, err = tx.Exec(ctx, `DELETE FROM pending_auths WHERE expires_at < now()`)
	if err != nil {
		return fmt.Errorf("prune pending auths: %w", err)
	}

	return tx.Commit(ctx)
}

// ConsumePendingAuth atomically deletes and returns the pending auth for the given state.
// Returns ErrNotFound for unknown or expired states.
func (s *Store) ConsumePendingAuth(ctx context.Context, state string) (*store.PendingAuth, error) {
	s.logger(ctx).DebugContext(ctx, "consuming pending auth")

	p := &store.PendingAuth{}
	err := s.pool.QueryRow(ctx, `
		DELETE FROM pending_auths
		WHERE state = $1 AND expires_at > now()
		RETURNING COALESCE(client_id,''), client_name, client_kind, client_logo_png,
		          redirect_uri, scope, code_challenge, COALESCE(client_state,''), refresh_allowed,
		          confirmation_required`,
		state).Scan(&p.ClientID, &p.ClientName, &p.ClientKind, &p.ClientLogoPNG, &p.RedirectURI,
		&p.Scope, &p.CodeChallenge, &p.ClientState, &p.RefreshAllowed, &p.ConfirmationRequired)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("consume pending auth: %w", err)
	}
	return p, nil
}

// StoreAuthorizationConfirmation persists a post-GitHub confirmation with a 10-minute TTL.
func (s *Store) StoreAuthorizationConfirmation(ctx context.Context, tokenHash []byte, c store.AuthorizationConfirmation) error {
	if s.enc == nil {
		return fmt.Errorf("encryption key not configured")
	}

	encAccess, encRefresh, accessExpiry, refreshExpiry, err := s.encryptAuthCodeTokens(c.AuthCode)
	if err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		INSERT INTO authorization_confirmations
		    (token_hash, sub, github_id, email, scope, code_challenge, redirect_uri, client_id,
		     refresh_allowed, client_name, client_state, access_token, refresh_token,
		     access_token_expiry, refresh_token_expiry, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8,''), $9, $10, NULLIF($11,''), $12, $13,
		        $14, $15, now() + interval '10 minutes')`,
		tokenHash, c.Sub, c.GitHubID, c.Email, c.Scope, c.CodeChallenge, c.RedirectURI,
		c.ClientID, c.RefreshAllowed, c.ClientName, c.ClientState, encAccess, encRefresh, accessExpiry, refreshExpiry)
	if err != nil {
		return fmt.Errorf("insert authorization confirmation: %w", err)
	}
	if _, err = tx.Exec(ctx, `DELETE FROM authorization_confirmations WHERE expires_at < now()`); err != nil {
		return fmt.Errorf("prune authorization confirmations: %w", err)
	}
	return tx.Commit(ctx)
}

// CompleteAuthorizationConfirmation consumes a confirmation and, on approval, creates an auth code atomically.
func (s *Store) CompleteAuthorizationConfirmation(ctx context.Context, tokenHash []byte, approve bool, code string) (*store.AuthorizationConfirmationResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var c store.AuthCode
	var clientState string
	var clientID *string
	var encAccess, encRefresh []byte
	var accessExpiry, refreshExpiry *time.Time
	err = tx.QueryRow(ctx, `
		DELETE FROM authorization_confirmations
		WHERE token_hash = $1 AND expires_at > now()
		RETURNING sub, github_id, email, scope, code_challenge, redirect_uri,
		          client_id, refresh_allowed, COALESCE(client_state,''), access_token, refresh_token,
		          access_token_expiry, refresh_token_expiry`, tokenHash).
		Scan(&c.Sub, &c.GitHubID, &c.Email, &c.Scope, &c.CodeChallenge, &c.RedirectURI,
			&clientID, &c.RefreshAllowed, &clientState, &encAccess, &encRefresh, &accessExpiry, &refreshExpiry)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("consume authorization confirmation: %w", err)
	}
	if clientID != nil {
		c.ClientID = *clientID
	}

	if approve {
		_, err = tx.Exec(ctx, `
			INSERT INTO auth_codes
			    (code, sub, github_id, email, scope, code_challenge, redirect_uri, client_id,
			     refresh_allowed, access_token, refresh_token, access_token_expiry,
			     refresh_token_expiry, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8,''), $9, $10, $11, $12, $13,
			        now() + interval '5 minutes')`,
			code, c.Sub, c.GitHubID, c.Email, c.Scope, c.CodeChallenge, c.RedirectURI, c.ClientID,
			c.RefreshAllowed, encAccess, encRefresh, accessExpiry, refreshExpiry)
		if err != nil {
			return nil, fmt.Errorf("insert auth code: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit authorization confirmation: %w", err)
	}
	return &store.AuthorizationConfirmationResult{RedirectURI: c.RedirectURI, ClientState: clientState}, nil
}

// StoreAuthCode persists an authorization code with a 5-minute TTL.
// Lazily prunes all expired rows in the same transaction.
func (s *Store) StoreAuthCode(ctx context.Context, code string, c store.AuthCode) error {
	s.logger(ctx).DebugContext(ctx, "storing auth code")

	if s.enc == nil {
		return fmt.Errorf("encryption key not configured")
	}

	encAccess, encRefresh, accessExpiry, refreshExpiry, err := s.encryptAuthCodeTokens(c)
	if err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		INSERT INTO auth_codes
		    (code, sub, github_id, email, scope, code_challenge, redirect_uri, client_id,
		     refresh_allowed, access_token, refresh_token, access_token_expiry,
		     refresh_token_expiry, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8,''), $9, $10, $11, $12, $13,
		        now() + interval '5 minutes')`,
		code, c.Sub, c.GitHubID, c.Email, c.Scope, c.CodeChallenge, c.RedirectURI, c.ClientID,
		c.RefreshAllowed, encAccess, encRefresh, accessExpiry, refreshExpiry)
	if err != nil {
		return fmt.Errorf("insert auth code: %w", err)
	}

	_, err = tx.Exec(ctx, `DELETE FROM auth_codes WHERE expires_at < now()`)
	if err != nil {
		return fmt.Errorf("prune auth codes: %w", err)
	}

	return tx.Commit(ctx)
}

func (s *Store) encryptAuthCodeTokens(c store.AuthCode) ([]byte, []byte, *time.Time, *time.Time, error) {
	encAccess := []byte{}
	encRefresh := []byte{}
	var err error
	if c.AccessToken != "" {
		encAccess, err = s.enc.Seal(c.AccessToken)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("encrypt access token: %w", err)
		}
	}
	if c.RefreshToken != "" {
		encRefresh, err = s.enc.Seal(c.RefreshToken)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("encrypt refresh token: %w", err)
		}
	}
	var accessExpiry, refreshExpiry *time.Time
	if !c.AccessTokenExpiry.IsZero() {
		accessExpiry = &c.AccessTokenExpiry
	}
	if !c.RefreshTokenExpiry.IsZero() {
		refreshExpiry = &c.RefreshTokenExpiry
	}
	return encAccess, encRefresh, accessExpiry, refreshExpiry, nil
}

// ConsumeAuthCode atomically deletes and returns the auth code record.
// Returns ErrNotFound for unknown or expired codes.
func (s *Store) ConsumeAuthCode(ctx context.Context, code string) (*store.AuthCode, error) {
	s.logger(ctx).DebugContext(ctx, "consuming auth code")

	if s.enc == nil {
		return nil, fmt.Errorf("encryption key not configured")
	}

	c := &store.AuthCode{}
	var encAccess, encRefresh []byte
	var clientID *string
	var accessExpiry, refreshExpiry *time.Time

	err := s.pool.QueryRow(ctx, `
		DELETE FROM auth_codes
		WHERE code = $1 AND expires_at > now()
		RETURNING sub, github_id, email, scope, code_challenge, redirect_uri,
		          COALESCE(client_id,''), refresh_allowed, access_token, refresh_token,
		          access_token_expiry, refresh_token_expiry`,
		code).Scan(&c.Sub, &c.GitHubID, &c.Email, &c.Scope, &c.CodeChallenge, &c.RedirectURI,
		&clientID, &c.RefreshAllowed, &encAccess, &encRefresh, &accessExpiry, &refreshExpiry)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("consume auth code: %w", err)
	}
	if clientID != nil {
		c.ClientID = *clientID
	}
	if accessExpiry != nil {
		c.AccessTokenExpiry = *accessExpiry
	}
	if refreshExpiry != nil {
		c.RefreshTokenExpiry = *refreshExpiry
	}

	if len(encAccess) > 0 {
		c.AccessToken, err = s.enc.Open(encAccess)
		if err != nil {
			return nil, fmt.Errorf("decrypt access token: %w", err)
		}
	}
	if len(encRefresh) > 0 {
		c.RefreshToken, err = s.enc.Open(encRefresh)
		if err != nil {
			return nil, fmt.Errorf("decrypt refresh token: %w", err)
		}
	}
	return c, nil
}

// RevokeToken inserts a jti into the revoked_tokens table.
// Idempotent on duplicate jti. Lazily prunes expired rows.
func (s *Store) RevokeToken(ctx context.Context, jti string, expiresAt time.Time) error {
	s.logger(ctx).DebugContext(ctx, "revoking token", slog.Time("expires_at", expiresAt))

	_, err := s.pool.Exec(ctx, `
		WITH ins AS (
		    INSERT INTO revoked_tokens (jti, expires_at)
		    VALUES ($1, $2)
		    ON CONFLICT (jti) DO NOTHING
		)
		DELETE FROM revoked_tokens WHERE expires_at < now()`,
		jti, expiresAt)
	if err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	return nil
}

// IsTokenRevoked returns true if the jti is present and not yet expired.
func (s *Store) IsTokenRevoked(ctx context.Context, jti string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM revoked_tokens WHERE jti = $1 AND expires_at > now())`,
		jti).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check revocation: %w", err)
	}
	s.logger(ctx).DebugContext(ctx, "token revocation check", slog.Bool("revoked", exists))
	return exists, nil
}

// WriteInsight creates or updates an insight. If Key is set and a live insight with that key exists in the
// project it is updated in place; otherwise a new row is inserted.
func (s *Store) WriteInsight(ctx context.Context, p store.WriteInsightParams) (*store.Insight, error) {
	s.logger(ctx).DebugContext(ctx, "writing insight", slog.String("project_id", p.ProjectID.String()), slog.String("key", p.Key), slog.String("category", p.Category), slog.String("source", p.Source), slog.String("created_by", p.CreatedBy.String()))
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	insight, err := writeInsightTx(ctx, tx, p)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}
	return insight, nil
}

// GetInsight returns one live insight and its immediate project-local relationships.
func (s *Store) GetInsight(ctx context.Context, p store.GetInsightParams) (*store.InsightDetail, error) {
	// Counts and bounded rows must come from one snapshot under concurrent writes.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin get insight tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var row pgx.Row
	if p.InsightID != uuid.Nil {
		row = tx.QueryRow(ctx, `
			SELECT `+insightColumns+`
			FROM insights
			WHERE project_id = $1 AND id = $2 AND deleted_at IS NULL`,
			p.ProjectID, p.InsightID)
	} else {
		row = tx.QueryRow(ctx, `
			SELECT `+insightColumns+`
			FROM insights
			WHERE project_id = $1 AND key = $2 AND deleted_at IS NULL`,
			p.ProjectID, p.Key)
	}
	insight, err := scanInsight(row)
	if err != nil {
		return nil, err
	}

	detail := &store.InsightDetail{Insight: insight}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM insight_links WHERE source_insight_id = $1`, insight.ID).Scan(&detail.LinkCount); err != nil {
		return nil, fmt.Errorf("count insight links: %w", err)
	}
	linkRows, err := tx.Query(ctx, `
		SELECT links.target_key, COALESCE(target.id::text, ''), COALESCE(target.title, ''),
		       COALESCE(target.category, ''), COALESCE(target.status, ''), target.updated_at
		FROM insight_links links
		LEFT JOIN insights target
		  ON target.project_id = $2
		 AND target.key = links.target_key
		 AND target.deleted_at IS NULL
		WHERE links.source_insight_id = $1
		ORDER BY links.target_key COLLATE "C" ASC
		LIMIT $3`, insight.ID, p.ProjectID, p.RelationLimit)
	if err != nil {
		return nil, fmt.Errorf("query insight links: %w", err)
	}
	defer linkRows.Close()
	for linkRows.Next() {
		var link store.InsightLinkReference
		var id string
		var updatedAt *time.Time
		if err := linkRows.Scan(&link.TargetKey, &id, &link.Title, &link.Category, &link.Status, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan insight link: %w", err)
		}
		if id != "" {
			link.ID, err = uuid.Parse(id)
			if err != nil {
				return nil, fmt.Errorf("parse insight link ID: %w", err)
			}
			link.Resolved = true
			link.UpdatedAt = *updatedAt
		}
		detail.Links = append(detail.Links, link)
	}
	if err := linkRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate insight links: %w", err)
	}
	detail.LinksTruncated = detail.LinkCount > len(detail.Links)

	// Keyless insights cannot be link targets, so they cannot have backlinks.
	if insight.Key != "" {
		if err := tx.QueryRow(ctx, `
			SELECT count(*)
			FROM insight_links links
			JOIN insights source ON source.id = links.source_insight_id
			WHERE links.target_key = $1
			  AND source.project_id = $2
			  AND source.deleted_at IS NULL`, insight.Key, p.ProjectID).Scan(&detail.BacklinkCount); err != nil {
			return nil, fmt.Errorf("count insight backlinks: %w", err)
		}
		backlinkRows, err := tx.Query(ctx, `
			SELECT source.id, COALESCE(source.key, ''), COALESCE(source.title, ''),
			       source.category, source.status, source.updated_at
			FROM insight_links links
			JOIN insights source ON source.id = links.source_insight_id
			WHERE links.target_key = $1
			  AND source.project_id = $2
			  AND source.deleted_at IS NULL
			ORDER BY source.updated_at DESC, source.id DESC
			LIMIT $3`, insight.Key, p.ProjectID, p.RelationLimit)
		if err != nil {
			return nil, fmt.Errorf("query insight backlinks: %w", err)
		}
		defer backlinkRows.Close()
		for backlinkRows.Next() {
			var backlink store.InsightBacklink
			if err := backlinkRows.Scan(&backlink.ID, &backlink.Key, &backlink.Title, &backlink.Category, &backlink.Status, &backlink.UpdatedAt); err != nil {
				return nil, fmt.Errorf("scan insight backlink: %w", err)
			}
			detail.Backlinks = append(detail.Backlinks, backlink)
		}
		if err := backlinkRows.Err(); err != nil {
			return nil, fmt.Errorf("iterate insight backlinks: %w", err)
		}
		detail.BacklinksTruncated = detail.BacklinkCount > len(detail.Backlinks)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit get insight tx: %w", err)
	}
	return detail, nil
}

func writeInsightTx(ctx context.Context, db dbtx, p store.WriteInsightParams) (*store.Insight, error) {
	if p.ExpectedRevision != nil && (*p.ExpectedRevision < 0 || *p.ExpectedRevision > store.MaxInsightRevision) {
		return nil, store.ErrInvalidExpectedRevision
	}
	if p.Key == "" {
		if p.ExpectedRevision != nil && *p.ExpectedRevision > 0 {
			return nil, store.ErrInvalidExpectedRevision
		}
		return createInsightTx(ctx, db, p)
	}

	current, err := getInsightByKeyForUpdateTx(ctx, db, p.ProjectID, p.Key)
	if err == nil {
		return updateInsightByKeyTx(ctx, db, current, p)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if p.ExpectedRevision != nil && *p.ExpectedRevision > 0 {
		return nil, &store.RevisionConflictError{Expected: *p.ExpectedRevision, Current: 0}
	}

	insight, err := createInsightTx(ctx, db, p)
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		return insight, err
	}

	current, err = getInsightByKeyForUpdateTx(ctx, db, p.ProjectID, p.Key)
	if err != nil {
		return nil, err
	}
	return updateInsightByKeyTx(ctx, db, current, p)
}

func syncInsightContentTx(ctx context.Context, db dbtx, insight *store.Insight) (*store.Insight, error) {
	targets := insightlinks.Targets(insight.Content)
	stored := targets[:0]
	for _, target := range targets {
		if target == insight.Key && insight.Key != "" {
			insight.LinkWarnings = append(insight.LinkWarnings, store.InsightLinkWarning{
				Code:      store.InsightLinkWarningSelf,
				TargetKey: target,
			})
			continue
		}
		stored = append(stored, target)
	}

	if err := syncInsightLinksTx(ctx, db, insight.ID, stored); err != nil {
		return nil, err
	}
	if len(stored) == 0 {
		return insight, nil
	}
	unresolved, err := unresolvedInsightLinksTx(ctx, db, insight.ID, insight.ProjectID)
	if err != nil {
		return nil, err
	}
	for _, target := range unresolved {
		insight.LinkWarnings = append(insight.LinkWarnings, store.InsightLinkWarning{
			Code:      store.InsightLinkWarningUnresolved,
			TargetKey: target,
		})
	}
	sortInsightWarnings(insight.LinkWarnings)
	return insight, nil
}

func sortInsightWarnings(warnings []store.InsightLinkWarning) {
	sort.Slice(warnings, func(i, j int) bool {
		if warnings[i].TargetKey == warnings[j].TargetKey {
			return warnings[i].Code < warnings[j].Code
		}
		return warnings[i].TargetKey < warnings[j].TargetKey
	})
}

func appendSupersedingWarningTx(ctx context.Context, db dbtx, insight *store.Insight) error {
	if insight.Status != store.InsightStatusSuperseded || insight.SupersededBy == "" {
		return nil
	}
	var targetStatus string
	err := db.QueryRow(ctx, `
		SELECT status
		FROM insights
		WHERE project_id = $1 AND key = $2 AND deleted_at IS NULL`,
		insight.ProjectID, insight.SupersededBy).Scan(&targetStatus)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		insight.LinkWarnings = append(insight.LinkWarnings, store.InsightLinkWarning{
			Code:      store.InsightWarningUnresolvedSuperseding,
			TargetKey: insight.SupersededBy,
		})
	case err != nil:
		return fmt.Errorf("check superseding insight key: %w", err)
	case targetStatus != store.InsightStatusActive:
		insight.LinkWarnings = append(insight.LinkWarnings, store.InsightLinkWarning{
			Code:      store.InsightWarningInactiveSuperseding,
			TargetKey: insight.SupersededBy,
		})
	default:
		return nil
	}
	sortInsightWarnings(insight.LinkWarnings)
	return nil
}

func normalizeInsightTitle(raw string) (string, error) {
	trimmed := strings.Trim(raw, " \t\r\n")
	if utf8.RuneCountInString(trimmed) > store.MaxInsightTitleChars {
		return "", store.ErrInvalidInsightTitle
	}
	return trimmed, nil
}

func resolveInsightLifecycle(key, currentStatus, currentSupersededBy, reqStatus string, reqSupersededBy *string) (string, string, error) {
	status := currentStatus
	if reqStatus != "" {
		if !store.IsValidInsightStatus(reqStatus) {
			return "", "", store.ErrInvalidInsightStatus
		}
		status = reqStatus
	}
	var supersededBy string
	if reqSupersededBy != nil {
		trimmed := strings.Trim(*reqSupersededBy, " \t\r\n")
		if trimmed != "" {
			if status != store.InsightStatusSuperseded {
				return "", "", store.ErrInvalidSupersededBy
			}
			if key != "" && trimmed == key {
				return "", "", store.ErrInvalidSupersededBy
			}
		}
		supersededBy = trimmed
	} else if status == store.InsightStatusSuperseded {
		supersededBy = currentSupersededBy
	}
	return status, supersededBy, nil
}

func effectiveInsightStatuses(statuses []string) ([]string, error) {
	if len(statuses) == 0 {
		return []string{store.InsightStatusActive}, nil
	}
	out := make([]string, 0, len(statuses))
	for _, s := range statuses {
		if !store.IsValidInsightStatus(s) {
			return nil, store.ErrInvalidInsightStatus
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

func validateInsightCategories(categories []string) ([]string, error) {
	if len(categories) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(categories))
	for _, c := range categories {
		if !store.IsValidInsightCategory(c) {
			return nil, store.ErrInvalidInsightCategory
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out, nil
}

func syncInsightLinksTx(ctx context.Context, db dbtx, sourceID uuid.UUID, targets []string) error {
	_, err := db.Exec(ctx, `
		WITH desired AS (
		    SELECT unnest($2::text[]) AS target_key
		), deleted AS (
		    DELETE FROM insight_links
		    WHERE source_insight_id = $1
		      AND NOT EXISTS (
		          SELECT 1 FROM desired WHERE desired.target_key = insight_links.target_key
		      )
		)
		INSERT INTO insight_links (source_insight_id, target_key)
		SELECT $1, target_key FROM desired
		ON CONFLICT (source_insight_id, target_key) DO NOTHING`,
		sourceID, targets)
	if err != nil {
		return fmt.Errorf("sync insight links: %w", err)
	}
	return nil
}

func unresolvedInsightLinksTx(ctx context.Context, db dbtx, sourceID, projectID uuid.UUID) ([]string, error) {
	rows, err := db.Query(ctx, `
		SELECT links.target_key
		FROM insight_links links
		WHERE links.source_insight_id = $1
		  AND NOT EXISTS (
		      SELECT 1
		      FROM insights target
		      WHERE target.project_id = $2
		        AND target.key = links.target_key
		        AND target.deleted_at IS NULL
		  )
		ORDER BY links.target_key COLLATE "C" ASC`,
		sourceID, projectID)
	if err != nil {
		return nil, fmt.Errorf("query unresolved insight links: %w", err)
	}
	defer rows.Close()

	var targets []string
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			return nil, fmt.Errorf("scan unresolved insight link: %w", err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unresolved insight links: %w", err)
	}
	return targets, nil
}

const insightColumns = `id, project_id, COALESCE(key, '') AS key, COALESCE(title, '') AS title, content, tags, category, source, status, COALESCE(superseded_by, '') AS superseded_by, created_by, created_at, updated_at, verified_at, revision`

func getInsightByKeyForUpdateTx(ctx context.Context, db dbtx, projectID uuid.UUID, key string) (*store.Insight, error) {
	return scanInsight(db.QueryRow(ctx, `
		SELECT `+insightColumns+`
		FROM insights
		WHERE project_id = $1 AND key = $2 AND deleted_at IS NULL
		FOR UPDATE`, projectID, key))
}

func updateInsightByKeyTx(ctx context.Context, db dbtx, current *store.Insight, p store.WriteInsightParams) (*store.Insight, error) {
	tags := p.Tags
	if tags == nil {
		tags = []string{}
	}
	category := p.Category
	if category == "" {
		category = "general"
	}
	if !store.IsValidInsightCategory(category) {
		return nil, store.ErrInvalidInsightCategory
	}
	source := p.Source
	if source == "" {
		source = "user"
	}
	title := current.Title
	if p.Title != nil {
		var err error
		title, err = normalizeInsightTitle(*p.Title)
		if err != nil {
			return nil, err
		}
	}
	status, supersededBy, err := resolveInsightLifecycle(current.Key, current.Status, current.SupersededBy, p.Status, p.SupersededBy)
	if err != nil {
		return nil, err
	}
	if err := checkExpectedRevision(p.ExpectedRevision, current.Revision); err != nil {
		return nil, err
	}
	contentChanged := current.Content != p.Content
	metadataChanged := current.Title != title || !slices.Equal(current.Tags, tags) ||
		current.Category != category || current.Source != source ||
		current.Status != status || current.SupersededBy != supersededBy
	if !contentChanged && !metadataChanged {
		insight := current
		if p.Verify {
			insight, err = touchInsightVerifiedAtTx(ctx, db, current.ID, current.Revision)
			if err != nil {
				return nil, err
			}
		}
		insight, err = syncInsightContentTx(ctx, db, insight)
		if err != nil {
			return nil, err
		}
		if err := appendSupersedingWarningTx(ctx, db, insight); err != nil {
			return nil, err
		}
		return insight, nil
	}
	updateVerified := contentChanged || p.Verify
	row := db.QueryRow(ctx, `
		UPDATE insights
		SET title = NULLIF($3, ''), content = $4, tags = $5, category = $6, source = $7,
		    status = $8, superseded_by = NULLIF($9, ''),
		    updated_at = now(),
		    verified_at = CASE WHEN $10 THEN now() ELSE verified_at END,
		    revision = revision + 1
		WHERE id = $1 AND revision = $2 AND deleted_at IS NULL
		RETURNING `+insightColumns,
		current.ID, current.Revision, title, p.Content, tags, category, source, status, supersededBy, updateVerified)
	insight, err := scanInsight(row)
	if err != nil {
		return nil, err
	}
	insight.ContentChanged = contentChanged
	insight, err = syncInsightContentTx(ctx, db, insight)
	if err != nil {
		return nil, err
	}
	if err := appendSupersedingWarningTx(ctx, db, insight); err != nil {
		return nil, err
	}
	if err := insertInsightRevisionTx(ctx, db, insight.ID, "update", p.CreatedBy); err != nil {
		return nil, err
	}
	return insight, nil
}

func touchInsightVerifiedAtTx(ctx context.Context, db dbtx, id uuid.UUID, revision int) (*store.Insight, error) {
	return scanInsight(db.QueryRow(ctx, `
		UPDATE insights
		SET verified_at = now()
		WHERE id = $1 AND revision = $2 AND deleted_at IS NULL
		RETURNING `+insightColumns,
		id, revision))
}

func createInsightTx(ctx context.Context, db dbtx, p store.WriteInsightParams) (*store.Insight, error) {
	tags := p.Tags
	if tags == nil {
		tags = []string{}
	}
	category := p.Category
	if category == "" {
		category = "general"
	}
	if !store.IsValidInsightCategory(category) {
		return nil, store.ErrInvalidInsightCategory
	}
	source := p.Source
	if source == "" {
		source = "user"
	}
	var title string
	if p.Title != nil {
		var err error
		title, err = normalizeInsightTitle(*p.Title)
		if err != nil {
			return nil, err
		}
	}
	status, supersededBy, err := resolveInsightLifecycle(p.Key, store.InsightStatusActive, "", p.Status, p.SupersededBy)
	if err != nil {
		return nil, err
	}
	row := db.QueryRow(ctx, `
		INSERT INTO insights (project_id, key, title, content, tags, category, source, status, superseded_by, created_by)
		VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), $4, $5, $6, $7, $8, NULLIF($9, ''), $10)
		ON CONFLICT (project_id, key) WHERE key IS NOT NULL AND deleted_at IS NULL DO NOTHING
		RETURNING `+insightColumns,
		p.ProjectID, p.Key, title, p.Content, tags, category, source, status, supersededBy, p.CreatedBy)
	insight, err := scanInsight(row)
	if err != nil {
		return nil, err
	}
	insight, err = syncInsightContentTx(ctx, db, insight)
	if err != nil {
		return nil, err
	}
	if err := appendSupersedingWarningTx(ctx, db, insight); err != nil {
		return nil, err
	}
	if err := insertInsightRevisionTx(ctx, db, insight.ID, "create", p.CreatedBy); err != nil {
		return nil, err
	}
	return insight, nil
}

func insertInsightRevisionTx(ctx context.Context, db dbtx, insightID uuid.UUID, operation string, changedBy uuid.UUID) error {
	var actor any
	if changedBy != uuid.Nil {
		actor = changedBy
	}
	_, err := db.Exec(ctx, `
		INSERT INTO insight_revisions (
			insight_id, revision, operation, key, title, content, tags, category, source, status, superseded_by, deleted_at, changed_by
		)
		SELECT id, revision, $2, key, title, content, tags, category, source, status, superseded_by, deleted_at, $3
		FROM insights
		WHERE id = $1`, insightID, operation, actor)
	if err != nil {
		return fmt.Errorf("insert insight revision: %w", err)
	}
	return nil
}

func checkExpectedRevision(expected *int, current int) error {
	if expected != nil && *expected != current {
		return &store.RevisionConflictError{Expected: *expected, Current: current}
	}
	return nil
}

func (s *Store) ListInsightHistory(ctx context.Context, p store.ListInsightHistoryParams) (*store.InsightHistoryPage, error) {
	s.logger(ctx).DebugContext(ctx, "listing insight history", slog.String("project_id", p.ProjectID.String()), slog.String("insight_id", p.InsightID.String()), slog.Int("limit", p.Limit), slog.Bool("after_cursor", p.After != nil))

	if p.Limit <= 0 {
		return &store.InsightHistoryPage{}, nil
	}

	query := `
		SELECT insight.id::text, COALESCE(insight.key, ''), insight.revision, insight.deleted_at,
		       history.revision, history.operation, COALESCE(history.key, ''), COALESCE(history.title, ''),
		       history.content, history.tags, history.category, history.source,
		       history.status, COALESCE(history.superseded_by, ''), history.deleted_at,
		       COALESCE(history.changed_by::text, ''), history.changed_at
		FROM insights insight
		JOIN insight_revisions history ON history.insight_id = insight.id
		WHERE insight.project_id = $1 AND insight.id = $2`
	args := []any{p.ProjectID, p.InsightID}
	if p.After != nil {
		args = append(args, p.After.Revision)
		query += fmt.Sprintf(" AND history.revision < $%d", len(args))
	}
	args = append(args, p.Limit+1)
	query += fmt.Sprintf(" ORDER BY history.revision DESC LIMIT $%d", len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list insight history: %w", err)
	}
	defer rows.Close()

	page := &store.InsightHistoryPage{}
	for rows.Next() {
		var insightID, changedBy string
		var deletedAt *time.Time
		revision := &store.InsightRevision{}
		if err := rows.Scan(
			&insightID, &page.Key, &page.CurrentRevision, &page.DeletedAt,
			&revision.Revision, &revision.Operation, &revision.Key, &revision.Title,
			&revision.Content, &revision.Tags, &revision.Category, &revision.Source,
			&revision.Status, &revision.SupersededBy, &deletedAt,
			&changedBy, &revision.ChangedAt,
		); err != nil {
			return nil, fmt.Errorf("scan insight history: %w", err)
		}
		if page.InsightID == uuid.Nil {
			page.InsightID, err = uuid.Parse(insightID)
			if err != nil {
				return nil, fmt.Errorf("parse insight id: %w", err)
			}
		}
		revision.InsightID = page.InsightID
		revision.DeletedAt = deletedAt
		if changedBy != "" {
			actor, err := uuid.Parse(changedBy)
			if err != nil {
				return nil, fmt.Errorf("parse insight revision actor: %w", err)
			}
			revision.ChangedBy = &actor
		}
		page.Revisions = append(page.Revisions, revision)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate insight history: %w", err)
	}
	if len(page.Revisions) == 0 {
		var insightID string
		err := s.pool.QueryRow(ctx, `
			SELECT id::text, COALESCE(key, ''), revision, deleted_at
			FROM insights
			WHERE project_id = $1 AND id = $2`, p.ProjectID, p.InsightID).Scan(
			&insightID, &page.Key, &page.CurrentRevision, &page.DeletedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, store.ErrNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("get insight history target: %w", err)
		}
		page.InsightID, err = uuid.Parse(insightID)
		if err != nil {
			return nil, fmt.Errorf("parse insight id: %w", err)
		}
		return page, nil
	}
	if len(page.Revisions) > p.Limit {
		page.Revisions = page.Revisions[:p.Limit]
		page.NextCursor = &store.InsightHistoryCursor{Revision: page.Revisions[len(page.Revisions)-1].Revision}
	}
	return page, nil
}

// SearchInsights runs a full-text search over live insights in a project.
func (s *Store) SearchInsights(ctx context.Context, p store.SearchInsightsParams) (*store.InsightSearchPage, error) {
	s.logger(ctx).DebugContext(ctx, "searching insights", slog.String("project_id", p.ProjectID.String()), slog.Int("query_length", len(p.Query)), slog.String("query_mode", string(p.QueryMode)), slog.Int("tag_count", len(p.Tags)), slog.String("tag_mode", string(p.TagMode)), slog.Int("limit", p.Limit), slog.Bool("after_cursor", p.After != nil), slog.Int("exclude_count", len(p.ExcludeIDs)), slog.Int("projection", int(p.Projection)))

	statuses, err := effectiveInsightStatuses(p.Statuses)
	if err != nil {
		return nil, err
	}
	categories, err := validateInsightCategories(p.Categories)
	if err != nil {
		return nil, err
	}
	switch p.Keyed {
	case "", store.InsightKeyedAll, store.InsightKeyedOnly, store.InsightKeyedUnkeyed:
	default:
		return nil, store.ErrInvalidKeyedFilter
	}
	if p.Limit <= 0 {
		return &store.InsightSearchPage{}, nil
	}
	sqlMode, queryText, ok := prepareSearchQuery(p.Query, p.QueryMode)
	if !ok {
		return &store.InsightSearchPage{}, nil
	}

	query := `
		WITH search_query AS (
			SELECT CASE
				WHEN $3 = 'web' THEN websearch_to_tsquery('english', $2)
				WHEN $3 = 'tsquery' THEN to_tsquery('english', $2)
				ELSE plainto_tsquery('english', $2)
			END AS query
		), ranked AS MATERIALIZED (
		SELECT ` + insightColumns + `, ranking.rank
		FROM insights
		CROSS JOIN search_query
		CROSS JOIN LATERAL (SELECT ts_rank(search_vector, search_query.query, 1) AS rank) ranking
		WHERE project_id = $1
		  AND deleted_at IS NULL
		  AND status = ANY($6::text[])
		  AND search_vector @@ search_query.query
		  AND (COALESCE(cardinality($4::text[]), 0) = 0 OR CASE
			WHEN $5 = 'any' THEN tags && $4
			ELSE tags @> $4
		  END)`
	args := []any{p.ProjectID, queryText, sqlMode, p.Tags, p.TagMode, statuses}
	if len(categories) > 0 {
		args = append(args, categories)
		query += fmt.Sprintf(" AND category = ANY($%d::text[])", len(args))
	}
	switch p.Keyed {
	case store.InsightKeyedOnly:
		query += " AND key IS NOT NULL"
	case store.InsightKeyedUnkeyed:
		query += " AND key IS NULL"
	case store.InsightKeyedAll:
	}
	if len(p.ExcludeIDs) > 0 {
		args = append(args, p.ExcludeIDs)
		query += fmt.Sprintf(" AND NOT (id = ANY($%d::uuid[]))", len(args))
	}
	if p.After != nil {
		args = append(args, p.After.Rank, p.After.UpdatedAt, p.After.ID)
		query += fmt.Sprintf(" AND (ranking.rank, updated_at, id) < ($%d::real, $%d, $%d)", len(args)-2, len(args)-1, len(args))
	}
	args = append(args, p.Limit+1)
	query += fmt.Sprintf(" ORDER BY ranking.rank DESC, updated_at DESC, id DESC LIMIT $%d\n)", len(args))
	compact := p.Projection != store.InsightSearchProjectionFull
	includeSnippet := compact || p.HighlightSnippet
	snippetMaxBytes := store.MaxInsightSearchSnippetBytes
	headlineOptions := `MaxFragments=1, MaxWords=40, MinWords=15, StartSel="", StopSel=""`
	if p.Projection == store.InsightSearchProjectionBrief {
		snippetMaxBytes = store.MaxInsightSearchBriefSnippetBytes
		headlineOptions = `MaxFragments=1, MaxWords=20, MinWords=8, StartSel="", StopSel=""`
	} else if p.HighlightSnippet {
		headlineOptions = "MaxFragments=1, MaxWords=40, MinWords=15, StartSel=" + store.SnippetHighlightStart + ", StopSel=" + store.SnippetHighlightStop
	}
	args = append(args, compact)
	compactParam := len(args)
	args = append(args, includeSnippet)
	includeSnippetParam := len(args)
	args = append(args, headlineOptions)
	headlineOptionsParam := len(args)
	snippetSource := "content"
	if p.HighlightSnippet {
		snippetSource = "translate(content, chr(30) || chr(31), '')"
	}
	query += fmt.Sprintf(`
		SELECT id, project_id, key, title,
			CASE WHEN $%d THEN '' ELSE content END,
			tags, category, source, status, superseded_by,
			created_by, created_at, updated_at, verified_at, revision,
			CASE WHEN $%d THEN ts_headline('english', %s, search_query.query, $%d) ELSE '' END,
			rank
		FROM ranked
		CROSS JOIN search_query
		ORDER BY rank DESC, updated_at DESC, id DESC`, compactParam, includeSnippetParam, snippetSource, headlineOptionsParam)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search insights: %w", err)
	}
	defer rows.Close()

	type rankedInsight struct {
		hit  *store.InsightSearchHit
		rank float32
	}
	var ranked []rankedInsight
	for rows.Next() {
		var idStr, projectIDStr, createdByStr string
		item := rankedInsight{hit: &store.InsightSearchHit{Insight: &store.Insight{}}}
		f := item.hit.Insight
		if err := rows.Scan(&idStr, &projectIDStr, &f.Key, &f.Title, &f.Content, &f.Tags, &f.Category, &f.Source, &f.Status, &f.SupersededBy, &createdByStr, &f.CreatedAt, &f.UpdatedAt, &f.VerifiedAt, &f.Revision, &item.hit.Snippet, &item.rank); err != nil {
			return nil, fmt.Errorf("scan insight search result: %w", err)
		}
		item.hit.Snippet = truncateUTF8(item.hit.Snippet, snippetMaxBytes)
		if f.ID, err = uuid.Parse(idStr); err != nil {
			return nil, fmt.Errorf("parse insight id: %w", err)
		}
		if f.ProjectID, err = uuid.Parse(projectIDStr); err != nil {
			return nil, fmt.Errorf("parse project id: %w", err)
		}
		if f.CreatedBy, err = uuid.Parse(createdByStr); err != nil {
			return nil, fmt.Errorf("parse created_by: %w", err)
		}
		ranked = append(ranked, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate insight search results: %w", err)
	}

	page := &store.InsightSearchPage{}
	if len(ranked) > p.Limit {
		ranked = ranked[:p.Limit]
		last := ranked[len(ranked)-1]
		page.NextCursor = &store.InsightSearchCursor{Rank: last.rank, UpdatedAt: last.hit.Insight.UpdatedAt, ID: last.hit.Insight.ID}
	}
	page.Hits = make([]*store.InsightSearchHit, len(ranked))
	for i := range ranked {
		page.Hits[i] = ranked[i].hit
	}
	return page, nil
}

func prepareSearchQuery(raw string, mode store.SearchQueryMode) (sqlMode, queryText string, ok bool) {
	switch mode {
	case store.SearchQueryModeWeb:
		return "web", raw, true
	case store.SearchQueryModePrefix:
		if hasWebSearchSyntax(raw) {
			return "web", raw, true
		}
		tokens := extractSearchTokens(raw)
		if len(tokens) == 0 {
			return "", "", false
		}
		tokens[len(tokens)-1] += ":*"
		return "tsquery", strings.Join(tokens, " & "), true
	default:
		return "all", raw, true
	}
}

func hasWebSearchSyntax(raw string) bool {
	if strings.ContainsRune(raw, '"') {
		return true
	}
	for field := range strings.FieldsSeq(raw) {
		if field == "OR" {
			return true
		}
		if len(field) > 1 && field[0] == '-' {
			return true
		}
	}
	return false
}

func extractSearchTokens(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func truncateUTF8(value string, maxBytes int) string {
	if len(value) <= maxBytes {
		return value
	}
	const marker = "…"
	end := maxBytes - len(marker)
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + marker
}

func leadingSnippet(content string, maxWords, maxBytes int) string {
	words := strings.Fields(content)
	if len(words) == 0 {
		return ""
	}
	truncated := len(words) > maxWords
	if truncated {
		words = words[:maxWords]
	}
	text := strings.Join(words, " ")
	if truncated && len(text)+len("…") <= maxBytes {
		return text + "…"
	}
	return truncateUTF8(text, maxBytes)
}

func (s *Store) ListInsights(ctx context.Context, p store.ListInsightsParams) (*store.InsightPage, error) {
	s.logger(ctx).DebugContext(ctx, "listing insights", slog.String("project_id", p.ProjectID.String()), slog.Bool("tag_filter", p.Tag != ""), slog.Int("limit", p.Limit), slog.Bool("after_cursor", p.After != nil))

	statuses, err := effectiveInsightStatuses(p.Statuses)
	if err != nil {
		return nil, err
	}
	categories, err := validateInsightCategories(p.Categories)
	if err != nil {
		return nil, err
	}
	switch p.Keyed {
	case "", store.InsightKeyedAll, store.InsightKeyedOnly, store.InsightKeyedUnkeyed:
	default:
		return nil, store.ErrInvalidKeyedFilter
	}
	if p.Limit <= 0 {
		return &store.InsightPage{}, nil
	}

	query := `
		SELECT ` + insightColumns + `
		FROM insights
		WHERE project_id = $1 AND deleted_at IS NULL AND status = ANY($2::text[])`
	args := []any{p.ProjectID, statuses}
	if p.Tag != "" {
		args = append(args, p.Tag)
		query += fmt.Sprintf(" AND tags @> ARRAY[$%d::text]", len(args))
	}
	if len(categories) > 0 {
		args = append(args, categories)
		query += fmt.Sprintf(" AND category = ANY($%d::text[])", len(args))
	}
	switch p.Keyed {
	case store.InsightKeyedOnly:
		query += " AND key IS NOT NULL"
	case store.InsightKeyedUnkeyed:
		query += " AND key IS NULL"
	case store.InsightKeyedAll:
	}
	if p.After != nil {
		args = append(args, p.After.UpdatedAt, p.After.ID)
		query += fmt.Sprintf(" AND (updated_at, id) < ($%d, $%d)", len(args)-1, len(args))
	}
	args = append(args, p.Limit+1)
	query += fmt.Sprintf(" ORDER BY updated_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list insights: %w", err)
	}
	defer rows.Close()

	insights, err := scanInsights(rows)
	if err != nil {
		return nil, err
	}
	page := &store.InsightPage{Insights: insights}
	if len(page.Insights) > p.Limit {
		page.Insights = page.Insights[:p.Limit]
		last := page.Insights[len(page.Insights)-1]
		page.NextCursor = &store.InsightListCursor{UpdatedAt: last.UpdatedAt, ID: last.ID}
	}
	if p.Projection != store.InsightSearchProjectionFull {
		maxWords, maxBytes := 40, store.MaxInsightSearchSnippetBytes
		if p.Projection == store.InsightSearchProjectionBrief {
			maxWords, maxBytes = 20, store.MaxInsightSearchBriefSnippetBytes
		}
		for _, item := range page.Insights {
			item.Snippet = leadingSnippet(item.Content, maxWords, maxBytes)
			item.Content = ""
		}
	}
	return page, nil
}

// ListTags returns tags for active insights in a project ordered by usage frequency.
func (s *Store) ListTags(ctx context.Context, projectID uuid.UUID, limit int) ([]store.TagCount, error) {
	s.logger(ctx).DebugContext(ctx, "listing tags", slog.String("project_id", projectID.String()), slog.Int("limit", limit))

	rows, err := s.pool.Query(ctx, `
		SELECT unnest(tags) AS tag, count(*) AS cnt
		FROM insights
		WHERE project_id = $1 AND deleted_at IS NULL AND status = 'active'
		GROUP BY tag
		ORDER BY cnt DESC
		LIMIT $2`,
		projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("list tags: %w", err)
	}
	defer rows.Close()
	var tags []store.TagCount
	for rows.Next() {
		var tc store.TagCount
		if err := rows.Scan(&tc.Name, &tc.Count); err != nil {
			return nil, fmt.Errorf("scan tag: %w", err)
		}
		tags = append(tags, tc)
	}
	return tags, rows.Err()
}

// GetProjectDashboard returns aggregate read models for the project dashboard.
func (s *Store) GetProjectDashboard(ctx context.Context, projectID uuid.UUID, loc *time.Location) (*store.ProjectDashboard, error) {
	s.logger(ctx).DebugContext(ctx, "loading project dashboard", slog.String("project_id", projectID.String()))

	out := &store.ProjectDashboard{}
	if err := s.pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE status = 'active'),
			count(*) FILTER (WHERE status = 'archived'),
			count(*) FILTER (WHERE status = 'superseded')
		FROM insights
		WHERE project_id = $1 AND deleted_at IS NULL`,
		projectID).Scan(&out.TotalInsights, &out.ArchivedCount, &out.SupersededCount); err != nil {
		return nil, fmt.Errorf("count insights: %w", err)
	}

	var err error
	out.CategoryCounts, err = s.countBuckets(ctx, `
		SELECT category, count(*)
		FROM insights
		WHERE project_id = $1 AND deleted_at IS NULL AND status = 'active'
		GROUP BY category
		ORDER BY count(*) DESC, category`, projectID)
	if err != nil {
		return nil, fmt.Errorf("category counts: %w", err)
	}

	out.SourceCounts, err = s.countBuckets(ctx, `
		SELECT source, count(*)
		FROM insights
		WHERE project_id = $1 AND deleted_at IS NULL AND status = 'active'
		GROUP BY source
		ORDER BY count(*) DESC, source`, projectID)
	if err != nil {
		return nil, fmt.Errorf("source counts: %w", err)
	}

	out.TopTags, err = s.countBuckets(ctx, `
		SELECT unnest(tags) AS tag, count(*) AS cnt
		FROM insights
		WHERE project_id = $1 AND deleted_at IS NULL AND status = 'active'
		GROUP BY tag
		ORDER BY cnt DESC, tag
		LIMIT 12`, projectID)
	if err != nil {
		return nil, fmt.Errorf("top tags: %w", err)
	}

	out.RecentActivity, err = s.activityBuckets(ctx, projectID, loc)
	if err != nil {
		return nil, fmt.Errorf("recent activity: %w", err)
	}

	recent, err := s.ListInsights(ctx, store.ListInsightsParams{ProjectID: projectID, Limit: 12})
	if err != nil {
		return nil, fmt.Errorf("recent insights: %w", err)
	}
	out.RecentInsights = recent.Insights

	return out, nil
}

func (s *Store) GetOperationsOverview(ctx context.Context, limit int) (*store.OperationsOverview, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	out := &store.OperationsOverview{}
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM web_sessions
		WHERE revoked_at IS NULL AND idle_expires_at > now() AND expires_at > now()`,
	).Scan(&out.ActiveWebSessions); err != nil {
		return nil, fmt.Errorf("count active web sessions: %w", err)
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM grants
		WHERE refresh_token_expiry > now()`,
	).Scan(&out.ActiveOAuthGrants); err != nil {
		return nil, fmt.Errorf("count active OAuth grants: %w", err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT ws.id, ws.user_id, u.login, u.display_name, ws.created_at, ws.last_seen_at,
		       ws.idle_expires_at, ws.expires_at, ws.revoked_at,
		       ws.revoked_at IS NULL AND ws.idle_expires_at > now() AND ws.expires_at > now()
		FROM web_sessions ws
		JOIN users u ON u.id = ws.user_id
		ORDER BY ws.last_seen_at DESC, ws.id DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list recent web sessions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		summary := &store.WebSessionSummary{}
		var idStr, userIDStr string
		if err := rows.Scan(
			&idStr, &userIDStr, &summary.Login, &summary.DisplayName, &summary.CreatedAt,
			&summary.LastSeenAt, &summary.IdleExpiresAt, &summary.ExpiresAt,
			&summary.RevokedAt, &summary.Active,
		); err != nil {
			return nil, fmt.Errorf("scan web session summary: %w", err)
		}
		if summary.ID, err = uuid.Parse(idStr); err != nil {
			return nil, fmt.Errorf("parse web session summary id: %w", err)
		}
		if summary.UserID, err = uuid.Parse(userIDStr); err != nil {
			return nil, fmt.Errorf("parse web session summary user id: %w", err)
		}
		out.RecentWebSessions = append(out.RecentWebSessions, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list recent web sessions: %w", err)
	}
	rows.Close()

	rows, err = s.pool.Query(ctx, `
		SELECT g.id, g.user_id, u.login, u.display_name, COALESCE(g.client_id, ''),
		       COALESCE(c.client_name, ''), g.scope, g.jwt_expiry, g.refresh_token_expiry,
		       g.updated_at,
		       g.refresh_token_expiry > now()
		FROM grants g
		JOIN users u ON u.id = g.user_id
		LEFT JOIN oauth_clients c ON c.client_id = g.client_id
		ORDER BY g.updated_at DESC, g.jti DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list recent OAuth grants: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		summary := &store.OAuthGrantSummary{}
		var idStr, userIDStr string
		if err := rows.Scan(
			&idStr, &userIDStr, &summary.Login, &summary.DisplayName, &summary.ClientID,
			&summary.ClientName, &summary.Scope, &summary.JWTExpiresAt,
			&summary.RefreshTokenExpires, &summary.UpdatedAt, &summary.Active,
		); err != nil {
			return nil, fmt.Errorf("scan OAuth grant summary: %w", err)
		}
		if summary.ID, err = uuid.Parse(idStr); err != nil {
			return nil, fmt.Errorf("parse OAuth grant summary id: %w", err)
		}
		if summary.UserID, err = uuid.Parse(userIDStr); err != nil {
			return nil, fmt.Errorf("parse OAuth grant summary user id: %w", err)
		}
		out.RecentOAuthGrants = append(out.RecentOAuthGrants, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list recent OAuth grants: %w", err)
	}
	rows.Close()

	rows, err = s.pool.Query(ctx, `
		SELECT oa.id, oa.actor_user_id, COALESCE(actor.login, ''), COALESCE(actor.display_name, ''),
		       oa.action, oa.target_id, oa.target_user_id,
		       COALESCE(target.login, ''), COALESCE(target.display_name, ''),
		       oa.target_client_id, oa.created_at
		FROM operator_actions oa
		LEFT JOIN users actor ON actor.id = oa.actor_user_id
		LEFT JOIN users target ON target.id = oa.target_user_id
		ORDER BY oa.created_at DESC, oa.id DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list recent operator actions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		summary := &store.OperatorActionSummary{}
		var idStr, actorUserIDStr, targetIDStr, targetUserIDStr string
		if err := rows.Scan(
			&idStr, &actorUserIDStr, &summary.ActorLogin, &summary.ActorDisplayName,
			&summary.Action, &targetIDStr, &targetUserIDStr,
			&summary.TargetLogin, &summary.TargetDisplayName,
			&summary.TargetClientID, &summary.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan operator action summary: %w", err)
		}
		if summary.ID, err = uuid.Parse(idStr); err != nil {
			return nil, fmt.Errorf("parse operator action id: %w", err)
		}
		if summary.ActorUserID, err = uuid.Parse(actorUserIDStr); err != nil {
			return nil, fmt.Errorf("parse operator action actor user id: %w", err)
		}
		if summary.TargetID, err = uuid.Parse(targetIDStr); err != nil {
			return nil, fmt.Errorf("parse operator action target id: %w", err)
		}
		if summary.TargetUserID, err = uuid.Parse(targetUserIDStr); err != nil {
			return nil, fmt.Errorf("parse operator action target user id: %w", err)
		}
		out.RecentActions = append(out.RecentActions, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list recent operator actions: %w", err)
	}
	return out, nil
}

func (s *Store) countBuckets(ctx context.Context, query string, projectID uuid.UUID) ([]store.CountBucket, error) {
	rows, err := s.pool.Query(ctx, query, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.CountBucket
	for rows.Next() {
		var b store.CountBucket
		if err := rows.Scan(&b.Name, &b.Count); err != nil {
			return nil, fmt.Errorf("scan count bucket: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) activityBuckets(ctx context.Context, projectID uuid.UUID, loc *time.Location) ([]store.ActivityBucket, error) {
	// Window start is the Sunday 52 weeks before this week's Sunday, in the caller's zone.
	rows, err := s.pool.Query(ctx, `
		WITH w AS (
		  SELECT (now() AT TIME ZONE $2::text)::date - extract(dow FROM (now() AT TIME ZONE $2::text))::int - 364 AS start
		)
		SELECT to_char((r.changed_at AT TIME ZONE $2::text)::date, 'YYYY-MM-DD') AS day, count(*)::int
		FROM insight_revisions r
		JOIN insights i ON i.id = r.insight_id
		CROSS JOIN w
		WHERE i.project_id = $1
		  AND r.changed_at >= (w.start::timestamp AT TIME ZONE $2::text)
		GROUP BY 1
		ORDER BY 1`,
		projectID, loc.String())
	if err != nil {
		return nil, mapTimeZoneError(err)
	}
	defer rows.Close()

	var out []store.ActivityBucket
	for rows.Next() {
		var b store.ActivityBucket
		if err := rows.Scan(&b.Date, &b.Count); err != nil {
			return nil, fmt.Errorf("scan activity bucket: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, mapTimeZoneError(err)
	}
	return out, nil
}

func mapTimeZoneError(err error) error {
	var pgErr *pgconn.PgError
	// 22023 invalid_parameter_value: raised for unrecognised time zone names.
	if errors.As(err, &pgErr) && pgErr.Code == "22023" {
		return store.ErrInvalidTimeZone
	}
	return err
}

// UpdateInsight patches content and/or tags on an existing live insight, scoped to orgID.
func (s *Store) UpdateInsight(ctx context.Context, p store.UpdateInsightParams) (*store.Insight, error) {
	s.logger(ctx).DebugContext(ctx, "updating insight", slog.String("insight_id", p.InsightID.String()), slog.Int("tag_count", len(p.Tags)), slog.String("org_id", p.OrgID.String()))
	if p.ExpectedRevision != nil && (*p.ExpectedRevision <= 0 || *p.ExpectedRevision > store.MaxInsightRevision) {
		return nil, store.ErrInvalidExpectedRevision
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	current, err := getInsightForUpdateTx(ctx, tx, p.OrgID, p.InsightID)
	if err != nil {
		return nil, err
	}
	if err := checkExpectedRevision(p.ExpectedRevision, current.Revision); err != nil {
		return nil, err
	}
	content := current.Content
	if p.Content != "" {
		content = p.Content
	}
	tags := current.Tags
	if p.Tags != nil {
		tags = p.Tags
	}
	title := current.Title
	if p.Title != nil {
		title, err = normalizeInsightTitle(*p.Title)
		if err != nil {
			return nil, err
		}
	}
	category := current.Category
	if p.Category != "" {
		if !store.IsValidInsightCategory(p.Category) {
			return nil, store.ErrInvalidInsightCategory
		}
		category = p.Category
	}
	status, supersededBy, err := resolveInsightLifecycle(current.Key, current.Status, current.SupersededBy, p.Status, p.SupersededBy)
	if err != nil {
		return nil, err
	}
	contentChanged := content != current.Content
	metadataChanged := title != current.Title || !slices.Equal(tags, current.Tags) ||
		category != current.Category || status != current.Status || supersededBy != current.SupersededBy
	supersedingChanged := status != current.Status || supersededBy != current.SupersededBy
	if !contentChanged && !metadataChanged {
		insight := current
		if p.Verify {
			insight, err = touchInsightVerifiedAtTx(ctx, tx, current.ID, current.Revision)
			if err != nil {
				return nil, err
			}
		}
		if p.Content != "" {
			insight, err = syncInsightContentTx(ctx, tx, insight)
			if err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit no-op update tx: %w", err)
		}
		return insight, nil
	}

	updateVerified := contentChanged || p.Verify
	insight, err := scanInsight(tx.QueryRow(ctx, `
		UPDATE insights
		SET title = NULLIF($3, ''), content = $4, tags = $5, category = $6,
		    status = $7, superseded_by = NULLIF($8, ''),
		    updated_at = now(),
		    verified_at = CASE WHEN $9 THEN now() ELSE verified_at END,
		    revision = revision + 1
		WHERE id = $1 AND revision = $2 AND deleted_at IS NULL
		RETURNING `+insightColumns,
		current.ID, current.Revision, title, content, tags, category, status, supersededBy, updateVerified))
	if err != nil {
		return nil, err
	}
	if p.Content != "" {
		insight.ContentChanged = contentChanged
		insight, err = syncInsightContentTx(ctx, tx, insight)
		if err != nil {
			return nil, err
		}
	}
	if supersedingChanged || p.Content != "" {
		if err := appendSupersedingWarningTx(ctx, tx, insight); err != nil {
			return nil, err
		}
	}
	if err := insertInsightRevisionTx(ctx, tx, insight.ID, "update", p.ChangedBy); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}
	return insight, nil
}

func getInsightForUpdateTx(ctx context.Context, db dbtx, orgID, insightID uuid.UUID) (*store.Insight, error) {
	return scanInsight(db.QueryRow(ctx, `
		SELECT `+insightColumns+`
		FROM insights
		WHERE id = $1 AND deleted_at IS NULL
		  AND project_id IN (SELECT id FROM projects WHERE org_id = $2)
		FOR UPDATE`, insightID, orgID))
}

// DeleteInsight soft-deletes an insight and returns its resulting revision.
func (s *Store) DeleteInsight(ctx context.Context, p store.DeleteInsightParams) (int, error) {
	s.logger(ctx).DebugContext(ctx, "deleting insight", slog.String("insight_id", p.InsightID.String()), slog.String("org_id", p.OrgID.String()))
	if p.ExpectedRevision != nil && (*p.ExpectedRevision <= 0 || *p.ExpectedRevision > store.MaxInsightRevision) {
		return 0, store.ErrInvalidExpectedRevision
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	current, err := getInsightForUpdateTx(ctx, tx, p.OrgID, p.InsightID)
	if err != nil {
		return 0, err
	}
	if err := checkExpectedRevision(p.ExpectedRevision, current.Revision); err != nil {
		return 0, err
	}
	var revision int
	err = tx.QueryRow(ctx, `
		UPDATE insights
		SET deleted_at = now(), updated_at = now(), revision = revision + 1
		WHERE id = $1 AND revision = $2 AND deleted_at IS NULL
		RETURNING revision`, current.ID, current.Revision).Scan(&revision)
	if err != nil {
		return 0, fmt.Errorf("delete insight: %w", err)
	}
	if err := insertInsightRevisionTx(ctx, tx, current.ID, "delete", p.ChangedBy); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit delete insight tx: %w", err)
	}
	return revision, nil
}

func (s *Store) RestoreInsight(ctx context.Context, p store.RestoreInsightParams) (*store.Insight, error) {
	s.logger(ctx).DebugContext(ctx, "restoring insight", slog.String("insight_id", p.InsightID.String()), slog.String("project_id", p.ProjectID.String()))
	if p.TargetRevision <= 0 || p.TargetRevision > store.MaxInsightRevision {
		return nil, store.ErrInvalidTargetRevision
	}
	if p.ExpectedRevision <= 0 || p.ExpectedRevision > store.MaxInsightRevision {
		return nil, store.ErrInvalidExpectedRevision
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin restore insight tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	current, deleted, err := getInsightForRestoreTx(ctx, tx, p.ProjectID, p.InsightID)
	if err != nil {
		return nil, err
	}
	if err := checkExpectedRevision(&p.ExpectedRevision, current.Revision); err != nil {
		return nil, err
	}

	target := &store.InsightRevision{InsightID: current.ID, Revision: p.TargetRevision}
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(key, ''), COALESCE(title, ''), content, tags, category, source, status, COALESCE(superseded_by, '')
		FROM insight_revisions
		WHERE insight_id = $1 AND revision = $2`, current.ID, p.TargetRevision).Scan(
		&target.Key, &target.Title, &target.Content, &target.Tags, &target.Category, &target.Source, &target.Status, &target.SupersededBy,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrInsightRevisionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get restore target: %w", err)
	}

	if !deleted && current.Key == target.Key && current.Title == target.Title && current.Content == target.Content &&
		slices.Equal(current.Tags, target.Tags) && current.Category == target.Category && current.Source == target.Source &&
		current.Status == target.Status && current.SupersededBy == target.SupersededBy {
		current, err = syncInsightContentTx(ctx, tx, current)
		if err != nil {
			return nil, err
		}
		if err := appendSupersedingWarningTx(ctx, tx, current); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit no-op restore insight tx: %w", err)
		}
		return current, nil
	}

	insight, err := scanInsight(tx.QueryRow(ctx, `
		UPDATE insights
		SET key = NULLIF($3, ''), title = NULLIF($4, ''), content = $5, tags = $6, category = $7, source = $8,
		    status = $9, superseded_by = NULLIF($10, ''),
		    deleted_at = NULL, updated_at = now(), verified_at = now(), revision = revision + 1
		WHERE id = $1 AND revision = $2
		RETURNING `+insightColumns,
		current.ID, current.Revision, target.Key, target.Title, target.Content, target.Tags, target.Category, target.Source, target.Status, target.SupersededBy))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "insights_project_key_live" {
			return nil, store.ErrInsightKeyConflict
		}
		return nil, err
	}
	insight.ContentChanged = insight.Content != current.Content
	insight, err = syncInsightContentTx(ctx, tx, insight)
	if err != nil {
		return nil, err
	}
	if err := appendSupersedingWarningTx(ctx, tx, insight); err != nil {
		return nil, err
	}
	if err := insertInsightRevisionTx(ctx, tx, insight.ID, "restore", p.ChangedBy); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit restore insight tx: %w", err)
	}
	return insight, nil
}

func getInsightForRestoreTx(ctx context.Context, db dbtx, projectID, insightID uuid.UUID) (*store.Insight, bool, error) {
	var deleted bool
	insight, err := scanInsightFields(db.QueryRow(ctx, `
		SELECT `+insightColumns+`, deleted_at IS NOT NULL
		FROM insights
		WHERE id = $1 AND project_id = $2
		FOR UPDATE`, insightID, projectID), &deleted)
	return insight, deleted, err
}

func scanInsight(row pgx.Row) (*store.Insight, error) {
	return scanInsightFields(row)
}

func scanInsightFields(row pgx.Row, extra ...any) (*store.Insight, error) {
	var idStr, projectIDStr, createdByStr string
	f := &store.Insight{}
	targets := []any{&idStr, &projectIDStr, &f.Key, &f.Title, &f.Content, &f.Tags, &f.Category, &f.Source, &f.Status, &f.SupersededBy, &createdByStr, &f.CreatedAt, &f.UpdatedAt, &f.VerifiedAt, &f.Revision}
	targets = append(targets, extra...)
	err := row.Scan(targets...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scan insight: %w", err)
	}
	var parseErr error
	if f.ID, parseErr = uuid.Parse(idStr); parseErr != nil {
		return nil, fmt.Errorf("parse insight id: %w", parseErr)
	}
	if f.ProjectID, parseErr = uuid.Parse(projectIDStr); parseErr != nil {
		return nil, fmt.Errorf("parse project id: %w", parseErr)
	}
	if f.CreatedBy, parseErr = uuid.Parse(createdByStr); parseErr != nil {
		return nil, fmt.Errorf("parse created_by: %w", parseErr)
	}
	return f, nil
}

func scanInsights(rows pgx.Rows) ([]*store.Insight, error) {
	var insights []*store.Insight
	for rows.Next() {
		var idStr, projectIDStr, createdByStr string
		f := &store.Insight{}
		if err := rows.Scan(&idStr, &projectIDStr, &f.Key, &f.Title, &f.Content, &f.Tags, &f.Category, &f.Source, &f.Status, &f.SupersededBy, &createdByStr, &f.CreatedAt, &f.UpdatedAt, &f.VerifiedAt, &f.Revision); err != nil {
			return nil, fmt.Errorf("scan insight: %w", err)
		}
		var parseErr error
		if f.ID, parseErr = uuid.Parse(idStr); parseErr != nil {
			return nil, fmt.Errorf("parse insight id: %w", parseErr)
		}
		if f.ProjectID, parseErr = uuid.Parse(projectIDStr); parseErr != nil {
			return nil, fmt.Errorf("parse project id: %w", parseErr)
		}
		if f.CreatedBy, parseErr = uuid.Parse(createdByStr); parseErr != nil {
			return nil, fmt.Errorf("parse created_by: %w", parseErr)
		}
		insights = append(insights, f)
	}
	return insights, rows.Err()
}

// SaveClient persists a new OAuth2 client registration.
func (s *Store) GetClient(ctx context.Context, clientID string) (*store.OAuthClient, error) {
	var c store.OAuthClient
	err := s.pool.QueryRow(ctx, `
		SELECT client_id, client_name, redirect_uris, grant_types, response_types,
		       token_endpoint_auth_method, scope, issued_at, last_used_at, expires_at
		FROM oauth_clients
		WHERE client_id = $1 AND (expires_at IS NULL OR expires_at > now())`,
		clientID).Scan(
		&c.ClientID, &c.ClientName, &c.RedirectURIs, &c.GrantTypes, &c.ResponseTypes,
		&c.TokenEndpointAuthMethod, &c.Scope, &c.IssuedAt, &c.LastUsedAt, &c.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth client: %w", err)
	}
	return &c, nil
}

func (s *Store) SaveClient(ctx context.Context, c store.OAuthClient) error {
	s.logger(ctx).DebugContext(ctx, "saving oauth client", slog.String("client_id", c.ClientID), slog.Int("redirect_uri_count", len(c.RedirectURIs)), slog.Int("grant_type_count", len(c.GrantTypes)), slog.Int("response_type_count", len(c.ResponseTypes)), slog.String("token_endpoint_auth_method", c.TokenEndpointAuthMethod), slog.Time("issued_at", c.IssuedAt), slog.Any("expires_at", c.ExpiresAt))

	lastUsedAt := c.LastUsedAt
	if lastUsedAt.IsZero() {
		lastUsedAt = c.IssuedAt
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO oauth_clients
			(client_id, client_name, redirect_uris, grant_types, response_types,
			 token_endpoint_auth_method, scope, issued_at, last_used_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		c.ClientID, c.ClientName, c.RedirectURIs, c.GrantTypes, c.ResponseTypes,
		c.TokenEndpointAuthMethod, c.Scope, c.IssuedAt, lastUsedAt, c.ExpiresAt)
	if err != nil {
		return fmt.Errorf("save oauth client: %w", err)
	}
	return nil
}

// UpsertClient refreshes first-party metadata without changing recorded activity.
func (s *Store) UpsertClient(ctx context.Context, c store.OAuthClient) error {
	s.logger(ctx).DebugContext(ctx, "upserting oauth client", slog.String("client_id", c.ClientID), slog.Int("redirect_uri_count", len(c.RedirectURIs)), slog.Any("expires_at", c.ExpiresAt))

	_, err := s.pool.Exec(ctx, `
		INSERT INTO oauth_clients
			(client_id, client_name, redirect_uris, grant_types, response_types,
			 token_endpoint_auth_method, scope, issued_at, last_used_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (client_id) DO UPDATE SET
			client_name = EXCLUDED.client_name,
			redirect_uris = EXCLUDED.redirect_uris,
			grant_types = EXCLUDED.grant_types,
			response_types = EXCLUDED.response_types,
			token_endpoint_auth_method = EXCLUDED.token_endpoint_auth_method,
			scope = EXCLUDED.scope,
			expires_at = EXCLUDED.expires_at`,
		c.ClientID, c.ClientName, c.RedirectURIs, c.GrantTypes, c.ResponseTypes,
		c.TokenEndpointAuthMethod, c.Scope, c.IssuedAt, c.IssuedAt, c.ExpiresAt)
	if err != nil {
		return fmt.Errorf("upsert oauth client: %w", err)
	}
	return nil
}

// TouchClient records recent use without writing more than once per day.
func (s *Store) TouchClient(ctx context.Context, clientID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE oauth_clients
		SET last_used_at = now()
		WHERE client_id = $1
		  AND last_used_at < now() - interval '24 hours'`, clientID)
	if err != nil {
		return fmt.Errorf("touch oauth client: %w", err)
	}
	return nil
}

// ListAuditLog returns audit_log entries newest-first, with optional filtering by table,
// operation, and a minimum timestamp.
func (s *Store) ListAuditLog(ctx context.Context, filter store.AuditLogFilter) ([]*store.AuditLogEntry, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	q := strings.Builder{}
	q.WriteString(`SELECT id, table_name, operation, old_data, new_data, changed_at FROM audit_log WHERE TRUE`)
	args := []any{}
	n := 1

	if filter.TableName != "" {
		fmt.Fprintf(&q, ` AND table_name = $%d`, n)
		args = append(args, filter.TableName)
		n++
	}
	if filter.Operation != "" {
		fmt.Fprintf(&q, ` AND operation = $%d`, n)
		args = append(args, filter.Operation)
		n++
	}
	if !filter.Since.IsZero() {
		fmt.Fprintf(&q, ` AND changed_at > $%d`, n)
		args = append(args, filter.Since)
		n++
	}
	fmt.Fprintf(&q, ` ORDER BY changed_at DESC LIMIT $%d`, n)
	args = append(args, limit)

	rows, err := s.pool.Query(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list audit log: %w", err)
	}
	defer rows.Close()

	var entries []*store.AuditLogEntry
	for rows.Next() {
		e := &store.AuditLogEntry{}
		if err := rows.Scan(&e.ID, &e.TableName, &e.Operation, &e.OldData, &e.NewData, &e.ChangedAt); err != nil {
			return nil, fmt.Errorf("scan audit log: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (s *Store) logger(ctx context.Context) *slog.Logger {
	return ctxlog.LoggerFrom(ctx).With(slog.String("component", "store"))
}

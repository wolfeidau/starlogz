# AGENTS.md — starlogz

Remote MCP server that lets developers and agents store and retrieve persistent
insights about projects. GitHub-backed OAuth2 with DCR authenticates MCP clients;
the dashboard uses opaque database-backed sessions. PostgreSQL is the backing
store.

Specifications and implemented decision records live in `spec/`. Read
`spec/README.md` and check each document's lifecycle status before using it.
Current contracts define behavior that code and tests must preserve;
implemented decisions retain historical rationale, not implementation detail.
Read `spec/auth.md` before changing the OAuth2 flow or adding related endpoints.

---

## Layout

```
cmd/starlogz-server/              binary entry point, signal handling, logger init
internal/commands/                kong command structs (HTTPCmd, LambdaCmd, KeyGenCmd)
internal/middleware/              HTTP middleware (access log, CORS)
internal/lambdahttp/              API Gateway HTTP API (payload v2) event ↔ net/http adapter for the Lambda runtime
internal/oidc/                    OAuth2/OIDC server — JWKS, discovery, DCR, JWT verify, logout
internal/server/                  HTTP mux, MCP tool handlers, health endpoint
internal/server/ui/dist/          generated dashboard assets embedded in the server binary (placeholder fallback in internal/server/ui/placeholder/)
internal/store/                   store interface + types (Insight, WriteInsightParams, …)
internal/store/postgres/          PostgreSQL implementation + migration runner
internal/store/postgres/migrations/  embedded SQL migration files (1–34)
internal/telemetry/               OTel init (traces + metrics via OTLP gRPC)
spec/                             current contracts and implemented decision records
web/                              React dashboard source (`web/src/`), tests, and generated TypeScript Connect clients (`web/src/gen/`)
```


## Data model

The core entity is `Insight` (`internal/store/store.go`):

| Field      | Type     | Notes                                                           |
|------------|----------|-----------------------------------------------------------------|
| `id`       | UUID     | Primary key (uuidv7)                                            |
| `project_id` | UUID   | FK → projects                                                   |
| `key`      | text     | Optional stable identifier; unique per project among non-deleted rows across all statuses. Omit for append-only log entries; supply a key to upsert (each write overwrites the previous value in-place). |
| `title`    | text     | Optional display title (max 200 chars), indexed at FTS weight A alongside separator-tokenized `key`. |
| `content`  | text     | The insight body (FTS weight C). |
| `tags`     | text[]   | GIN-indexed for filtering (FTS weight B). |
| `category` | text     | Required on write: `fact`, `decision`, `insight`, `preference`, `context`, `general`, `plan`, `analysis` |
| `source`   | text     | Required on write: `user`, `repo`, `agent`, `command`                    |
| `status`   | text     | Lifecycle state: `active` (default), `archived`, `superseded`. |
| `superseded_by` | text | Optional target key in the same project (valid only when `status=superseded`). |
| `created_by` | UUID   | FK → users                                                      |
| `created_at` | timestamptz | |
| `updated_at` | timestamptz | |
| `verified_at` | timestamptz | Freshness timestamp; updated on create/content change/restore/verify, excluded from `insight_revisions`. |
| `revision` | integer | Positive optimistic-concurrency value; starts at 1 and increments on accepted state changes. |
| `deleted_at` | timestamptz | NULL = live; set on soft-delete                             |

`insight_revisions` stores immutable full snapshots keyed by
`(insight_id, revision)`. Current-state list and search remain backed by
`insights`.

---

## MCP tools

All tools require `insights:read`. Write tools also require `insights:write`.

| Tool               | Scope         | Description |
|--------------------|---------------|-------------|
| `whoami`           | any           | Returns user ID and token scopes |
| `project_ensure`   | `insights:read`  | Creates a project if missing; returns it either way |
| `project_list`     | `insights:read`  | Lists projects in the caller's personal org |
| `insight_write`    | `insights:write` | Writes an insight; auto-creates project. Requires `category` (including `plan` and `analysis`) and `source`. Accepts optional `key`, `title`, `status`, `superseded_by`, `verify`, and `expected_revision`; returns revision, status, `verified_at`, and link/supersession warnings. |
| `insight_get`      | `insights:read`  | Gets one non-deleted insight by ID or key with bounded outgoing links and backlinks (including resolved target/source `title` and `status`). |
| `insight_history`  | `insights:read`  | Lists immutable revisions for an insight by ID, including soft-deleted insights, with opaque cursor continuation. |
| `insight_restore`  | `insights:write` | Restores an earlier snapshot (including `title`, `status`, and `superseded_by`) as a new live revision and refreshes `verified_at`. Requires `expected_revision`; returns revision and link/supersession warnings. |
| `insight_search`   | `insights:read`  | Weighted, length-normalized full-text search over non-deleted insights by `rank DESC, updated_at DESC, id DESC`. Defaults to `status=active`; supports `statuses`, `categories`, `tags`, `tag_mode=all\|any`, `query_mode=all\|web\|prefix`, `detail=standard\|brief`, `exclude_ids` (up to 100 UUIDs), and opaque cursor continuation. |
| `insight_list`     | `insights:read`  | Lists non-deleted insights by `updated_at DESC, id DESC`. Defaults to `status=active`; supports `tag`, `statuses`, `categories`, `keyed=all\|keyed\|unkeyed`, `detail=full\|standard\|brief`, and opaque cursor continuation. |
| `insight_update`   | `insights:write` | Updates `content`, `tags`, `title`, `category`, `status`, `superseded_by`, and/or marks verified (`verify=true` without creating a revision when no other fields change). Accepts optional `expected_revision`; content changes return all warnings, unchanged-content updates return only supersession warnings when applicable. |
| `insight_delete`   | `insights:write` | Soft-deletes an insight. Accepts optional `expected_revision` and returns the deletion revision. |
| `insight_list_tags`| `insights:read`  | Returns tags for `active` insights ordered by usage frequency. |
| `insight_audit`    | `insights:read`  | Returns deterministic, bounded, content-free project hygiene findings (unresolved links/supersessions, stale active items, aging active plans, tag hygiene, oversized non-artifact notes, old keyless entries). |

Tools advertise titles and annotations: read-only tools set `readOnlyHint`, only `insight_delete` is destructive, and none are open-world. The server sends usage instructions on initialize.

---

## Key dependencies

| Package | Purpose |
|---------|---------|
| `github.com/alecthomas/kong` | CLI parsing |
| `github.com/modelcontextprotocol/go-sdk` | MCP server + OAuth2 middleware |
| `github.com/lestrrat-go/jwx/v4` | JWT sign/verify, JWKS, JWK key management |
| `github.com/google/uuid` | `jti` and `client_id` generation |
| `github.com/jackc/pgx/v5` | PostgreSQL driver (pgxpool) |
| `github.com/lmittmann/tint` | Coloured slog handler for interactive terminals |
| `github.com/testcontainers/testcontainers-go` | Real Postgres containers for integration tests |
| `github.com/yuin/goldmark` | CommonMark parsing and insight-link AST extension |
| `github.com/microcosm-cc/bluemonday` | Allowlist sanitization for server-rendered insight HTML |
| `go.opentelemetry.io/otel` | Traces and metrics via OTLP gRPC |

---

## Build and test

Run project commands through `mise exec --` so the repository's configured tool versions are used. `internal/server/web.go` embeds `internal/server/ui/` via `//go:embed pages/index.html all:ui`: when `internal/server/ui/dist/manifest.json` is present it serves the code-split, content-hashed dashboard bundle (`{script, styles}`); on a fresh clone without built assets it falls back to the committed `internal/server/ui/placeholder/index.html` so Go builds, tests, and linters run without Bun. `mise run web:build` (`web/build.ts`) wipes `internal/server/ui/dist/` and writes the hashed assets and `manifest.json` (gitignored, never committed). Hashed files are served immutable; the HTML shell and manifest are `no-cache`. Any check comparing deployed dashboard JS/CSS must compare the manifest's hashed file names.

```bash
# Preview affected targets, validate manifests, or run local checks via gonk (same task graph as Buildkite CI)
mise exec -- gonk validate --strict
mise exec -- gonk plan --explain
mise exec -- gonk run
mise exec -- gonk run --mise --all

# Install UI dependencies and generate embedded dashboard assets
(cd web && mise exec -- bun install --frozen-lockfile)
mise run web:build

# Build
mise exec -- go build ./...

# Run all tests (store tests spin up a real PostgreSQL container via testcontainers-go)
mise exec -- go test -race -count=1 ./...

# Consistency checks (go mod tidy, Buf API stubs, web layout/typecheck/lint)
mise run check

# Generate a signing key (once)
mise exec -- go run ./cmd/starlogz-server keygen --output key.jwk

# Run database migrations only (then exit)
mise exec -- go run ./cmd/starlogz-server migrate

# Start the server
mise exec -- go run ./cmd/starlogz-server http --jwk-path key.jwk

# Start the server with coloured debug logging (development mode)
mise exec -- go run ./cmd/starlogz-server --development http --jwk-path key.jwk

# Query the local Postgres instance (runs psql inside the docker compose container)
bin/psql
```

Docker must be running for store integration tests.

CI deploys dev from the `starlogz-deploy` Buildkite pipeline, triggered by `main` builds; see `infra/README.md`. `bin/deploy` is non-interactive under `CI=true` and refuses plans that touch anything but the Lambda function.

Deploy Lambda changes with `mise --cd .buildkite/deploy exec -- ../../bin/deploy`; Terraform consumes the artifact uploaded by that script and does not build or upload application code itself. Lambda runs `starlogz-server lambda` (native runtime API, no web adapter layer); use `http` for local and self-hosted listeners.

Generated protobuf clients under `api/starlogz/v1/` and `web/src/gen/` are checked in as exact
generator output. Do not format or lint them. After changing a proto or generator
dependency, run `mise run gen:api` and commit the result.
`mise run check:api` and `mise run check:web` regenerate the clients and fail if
tracked or untracked output differs from the index. Deploys require a clean
working tree and run these checks before packaging.

Key env vars:

| Var | Default | Description |
|-----|---------|-------------|
| `HTTP_LISTEN_ADDR` | `localhost:8088` | TCP listen address |
| `LOG_LEVEL` | `INFO` in production; `DEBUG` with `--development` | Application log level. Accepts `slog.Level` text values (`DEBUG`, `INFO`, `WARN`, `ERROR`) with optional `+N` or `-N` offsets. |
| `SERVER_URL` | `http://localhost:8088` | Public base URL (used in discovery docs) |
| `GITHUB_CLIENT_ID` | _(required)_ | GitHub App client ID |
| `GITHUB_CLIENT_SECRET` | _(required)_ | GitHub App client secret |
| `DATABASE_URL` | _(required)_ | PostgreSQL connection string (pgx DSN) |
| `TOKEN_ENCRYPTION_KEY` | _(required)_ | Base64-encoded 32-byte key for encrypting stored GitHub tokens (`openssl rand -base64 32`) |
| `TOKEN_ENCRYPTION_KEY_PREVIOUS` | _(optional)_ | Previous encryption key; decrypt-only fallback during key rotation |
| `JWK_CONTENT` | _(unset)_ | JSON web key content; alternative to `--jwk-path` (exactly one required) |
| `MIGRATE_ON_START` | `true` | Run migrations on http start; Terraform sets `false` so Lambda only verifies the schema version and migrations run from `bin/deploy` |
| `SSM_SECRETS_PATH` | _(unset = disabled)_ | SSM path whose parameters are loaded into env vars at startup (basename upper-cased); existing env vars win |
| `REFRESH_TOKEN_GRACE_PERIOD` | `30s` | How long a rotated refresh token remains accepted for retry; `0s` to disable |
| `RETIRED_REFRESH_TOKEN_RETENTION` | `24h` | How long hashed retired refresh tokens are retained for refresh diagnostics |
| `UI_SESSION_IDLE_TTL` | `168h` | How long an inactive dashboard session remains valid |
| `UI_SESSION_TTL` | `720h` | Maximum lifetime of a dashboard session |
| `EVENT_BUS_NAME` | _(unset = disabled)_ | EventBridge bus for privacy-safe core-flow events |
| `ENVIRONMENT` | `local` | Deployment environment included in wide events |
| `SENTRY_DSN` | _(unset = disabled)_ | Sentry DSN; enables error reporting and structured log capture |
| `SENTRY_ENVIRONMENT` | — | Sentry environment tag (e.g. `production`) |
| `CIMD_ENABLED` | `false` by default in app code; `true` in Terraform deploys | Enables OAuth Client ID Metadata Document support; set `false` to disable CIMD quickly without code rollback |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | _(unset = disabled)_ | OTLP collector endpoint |
| `OTEL_EXPORTER_OTLP_HEADERS` | — | e.g. Honeycomb API key |

Telemetry is opt-in: if `OTEL_EXPORTER_OTLP_ENDPOINT` is not set, no exporters are created and no connection is attempted. Sentry is likewise opt-in: omitting `SENTRY_DSN` disables it entirely.

---

## Code conventions

### PostgreSQL migrations

Migrations run transactionally by default. An index added to an existing
populated table uses `CREATE INDEX CONCURRENTLY` and starts its migration file
with `-- starlogz:concurrent-index <index_name>`. The runner executes that
migration outside a transaction, repairs an invalid prior build, and records
the schema version after PostgreSQL reports the index valid. The file contains
one concurrent index statement and does not insert into `schema_migrations`.

### Errors

Return errors up the stack; log only at the top level (the command `Run` function or the HTTP handler boundary). Never log an error and then return it — it will be logged twice.

Always wrap with context using `%w`:

```go
return fmt.Errorf("failed to parse base URL: %w", err)
```

Do not add error handling for impossible cases. Trust the compiler and internal invariants.

### Logging

Use `slog` throughout. Pass the logger via `Globals.Logger` rather than calling `slog.Default()` in business logic. Reserve `slog.Default()` for package-level handlers (middleware, telemetry) where dependency injection is impractical.

Use `InfoContext` / `ErrorContext` inside HTTP handlers so trace IDs propagate automatically.

```go
logger.InfoContext(r.Context(), "access", slog.String("method", r.Method), ...)
```

### Contexts

Pass `context.Context` as the first argument to every function that does I/O, makes external calls, or should respect cancellation. Do not store contexts in structs. Use the context for both cancellation and OTel trace propagation.

### Package names

Lowercase, single word, descriptive of the domain — not the layer. Examples: `oidc`, `middleware`, `telemetry`, `tokens`, `commands`. Avoid generic names like `util`, `helpers`, `common`.

### Comments

Only comment the **why**, never the **what**. No docstrings for obvious functions. A one-line comment is the maximum.

### Connect handlers

Client-facing codes (`InvalidArgument`, `NotFound`, `PermissionDenied`, `FailedPrecondition`) carry a descriptive message. Internal errors use `connect.NewError(connect.CodeInternal, "internal error").WithCause(err)` so the cause never reaches the wire; `uiErrorLogInterceptor` logs them.

### HTTP handlers

Every handler checks its method explicitly and returns 405 for wrong-method requests before doing any work. Stub endpoints return 501 with a JSON body, not 404.

Middleware chain order: `otelhttp → AccessLog → mux`

### OAuth2 / OIDC

OAuth2/OIDC protocol logic lives in `internal/oidc/`. Dashboard client and opaque web-session handling lives in `internal/server/ui_auth.go`. Do not add OAuth2 logic to `internal/commands/http.go`.

Tokens are ES384-signed JWTs. Every issued token must include a `jti` (UUID v4). `VerifyJWT` checks the `jti` through the persistent `RevocationStore` before accepting a token.

The first-party dashboard OAuth client registers the `authorization_code` grant only. It exchanges the code for an access token, then creates an opaque database-backed web session; it does not retain an OAuth refresh grant.

### Web layout

`web/src` is grouped by layer and route feature, with tests next to their modules:

- `src/gen/` holds generated Connect and Protobuf TypeScript clients (`web/buf.gen.yaml`). Do not edit or lint it.
- `src/lib/` holds pure TypeScript helpers with no React components or CSS. It imports only `src/gen/` and `src/lib/`.
- `src/ui/` holds shared components, hooks, and chrome styles. It imports only `src/gen/`, `src/lib/`, and `src/ui/`.
- `src/routes/` holds isolated route features (`insights/`, `insight_detail/`, `overview/`, `hygiene/`, `operations/`). Route folders import `src/gen/`, `src/lib/`, `src/ui/`, and their own subtree, never sibling route folders (route tests may import `src/router.tsx`).
- `src/shell/` and `src/router.tsx` wire the app shell and routes; `src/main.tsx` mounts the application.

`mise run check:web:layout` (`web/scripts/check-layout.sh`) enforces these boundaries, and `mise run check:web` and `gonk` run it. `web/tsconfig.json` excludes tests and sets `"types": []` so browser code cannot rely on Bun globals; `web/tsconfig.test.json` adds `"types": ["bun"]` for tests and `web/build.ts`.

---

## Testing

### Automated (httptest)

Use `net/http/httptest` for all deterministic endpoints. Tests go in `internal/oidc/` and `internal/middleware/` alongside the code they test. No mocking of the OIDC server — construct a real `oidc.Server` with a generated test key.

```go
privkey, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
// wrap with jwk, pass to oidc.NewServer(...)
```

Use `github.com/stretchr/testify/require` for assertions. Prefer `require` over `assert` so test functions fail fast on the first unmet condition.

```go
require.NoError(t, err)
require.Equal(t, http.StatusCreated, resp.StatusCode)
```

Do not mock the database. Tests that touch Postgres use a real database via
`testcontainers-go` (postgres module). Each test gets its own cloned database
from a migrated template via `newTestStore(t)` in
`internal/store/postgres/store_test.go`.

Dashboard tests run under `bun test` with happy-dom. Do not wrap an element
assertion in `waitFor`, such as
`waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())`: every failed
attempt makes Bun serialize the happy-dom element graph, which can use
gigabytes and get the CI job SIGKILLed (exit 137). Use
`waitForElementToBeRemoved` when removal is asynchronous, or a synchronous
`expect` when the element is already gone.

### End-to-end (MCP Inspector)

Use the MCP Inspector (`npx @modelcontextprotocol/inspector`) to validate the full OAuth2 + MCP flow interactively. This is the primary tool for validating the browser-interactive GitHub OAuth2 leg. Point it at `http://localhost:8088/mcp`.

---

## Git conventions

Branch names: `feat_<short_description>`, `fix_<short_description>`.
Commits: conventional commits style (`feat:`, `fix:`, `chore:`, `docs:`).
Merges: `gh pr merge <n> --squash`. Never pass `--delete-branch`; GitHub auto-deletes head branches and retargets stacked PRs, while gh's own deletion closes them.

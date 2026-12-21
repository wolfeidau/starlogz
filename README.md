# starlogz

An MCP server that gives developers and AI agents a persistent, searchable insights store scoped to their projects. Agents can write what they discover ("the prod database lives on postgres-01.internal"), search before making decisions, and delete stale information, all over a standard MCP connection secured by OAuth2.

## The problem

AI agents working on a codebase have no memory between sessions. Every run re-discovers the same facts from scratch: which hosts run which services, which flags are deprecated, which team owns which module. starlogz gives those facts a home outside the agent context window, addressable by project slug and searchable by keyword or tag.

Human developers benefit too: notes written once stay available to every agent and collaborator working on the same project.

## How it works

1. An MCP client (Claude Code, Cursor, any compliant host) connects to `https://your-server/mcp`.
2. The client authenticates via OAuth2 — the full browser-based flow is handled automatically using Dynamic Client Registration (RFC 7591).
3. The issued JWT carries scopes (`insights:read`, `insights:write`) that gate every tool call.
4. Insights are stored in PostgreSQL with full-text search, soft-delete, and optional stable keys for upsert semantics.

## MCP tools

All tools require `insights:read`. Write tools require `insights:write`.

| Tool | Scope | Description |
|------|-------|-------------|
| `whoami` | `insights:read` | Returns your user ID and token scopes. Useful for verifying authentication. |
| `project_ensure` | `insights:read` | Creates a project if it does not exist; returns it either way. Use when you want a custom display name. |
| `insight_write` | `insights:write` | Writes an insight to a project. Auto-creates the project if it does not exist. Provide a `key` for upsert semantics. Requires `category` and `source`; accepts optional `expected_revision`. |
| `insight_get` | `insights:read` | Retrieves one insight by ID or key with bounded outgoing links and backlinks. |
| `insight_history` | `insights:read` | Lists immutable revisions for an insight by ID, including soft-deleted insights, with opaque cursor continuation. |
| `insight_restore` | `insights:write` | Restores an earlier snapshot as a new live revision. Requires `expected_revision`. |
| `insight_search` | `insights:read` | Full-text search over live insights using PostgreSQL `tsvector`. Returns standard or brief bounded snippets in deterministic relevance order, supports caller-carried ID exclusions and optional opaque cursor continuation, and uses `insight_get` for full content. |
| `insight_list` | `insights:read` | Lists live insights by most recent update. Optional tag filter and opaque cursor continuation. |
| `insight_update` | `insights:write` | Updates content and/or tags of an existing insight. Accepts optional `expected_revision`. |
| `insight_delete` | `insights:write` | Soft-deletes an insight by ID and returns its resulting revision. Accepts optional `expected_revision`. |
| `insight_list_tags` | `insights:read` | Returns tags for a project ordered by usage frequency. |

## Quickstart

### Prerequisites

- Go 1.27+
- Docker (for local Postgres)
- A [GitHub App](https://github.com/settings/apps) (not an OAuth App) with the callback URL set to `http://localhost:8088/auth/github/callback` and **Expire user authorization tokens** enabled

### Install a release binary

```sh
curl -fsSL https://raw.githubusercontent.com/wolfeidau/starlogz/main/install.sh | sh
```

This downloads the latest release for your OS and architecture, verifies the SHA-256 checksum (plus GitHub Release attestation when `gh` is authenticated and keyless SLSA v1 provenance when `cosign` is installed), and installs `starlogz-server` to `~/.local/bin`.

To pin a version or install prefix:

```sh
curl -fsSL https://raw.githubusercontent.com/wolfeidau/starlogz/main/install.sh | sh -s -- --version v0.8.0 --prefix ~/.local
```

Or run a local copy directly:

```sh
./install.sh --prefix ~/.local
```

### Run locally

```bash
# Start Postgres
docker compose up -d postgres

# Generate a signing key (once)
go run ./cmd/starlogz-server keygen --output key.jwk

# Start the server
go run ./cmd/starlogz-server http --jwk-path key.jwk
```

The server listens on `http://localhost:8088`. Point an MCP client at `http://localhost:8088/mcp`.

The `bin/start-dev` script wraps this: it generates `key.jwk` if missing, then runs the server and tails logs to `logs/server.log`.

```bash
./bin/start-dev
```

### Connect with MCP Inspector

```bash
npx @modelcontextprotocol/inspector
```

Point it at `http://localhost:8088/mcp`. The inspector walks through the full OAuth2 browser flow.

### Use Starlogz with Codex

Starlogz is used during its own development as persistent project memory for OpenAI Codex. Invoke the optional `$compound-knowledge` skill when a task needs prior decisions, conventions, architecture, known pitfalls, off-repo plans or analyses, preferences, or a project hygiene audit. It can perform multiple focused brief searches without returning previously surfaced insight IDs, retrieves full records selectively, verifies them against the current repository, transitions obsolete entries via `archived`/`superseded` or `verify=true`, audits hygiene with `insight_audit`, and improves the knowledge base before adding at most one concise reusable result.

Install the repository marketplace and plugin:

```bash
codex plugin marketplace add wolfeidau/starlogz
codex plugin add starlogz-codex@starlogz
```

Configure the plugin to use your Starlogz deployment:

```bash
codex mcp add starlogz --url https://your-starlogz.example/mcp
```

The plugin is an explicit opt-in Codex workflow, not a runtime dependency of the Starlogz server. Routine Git, status, and small-edit requests do not invoke it. Repository instructions, specifications, and source remain authoritative when stored memory is stale.

### Use Starlogz with Claude Code

Starlogz is also used during its own development as persistent project memory for Claude Code, via the same `compound-knowledge` skill packaged as a Claude Code plugin. It performs duplicate-free progressive recall with brief discovery results, verifies selected records against the current repository, supports off-repo `plan`/`analysis` lifecycle transitions and `insight_audit` hygiene loops, and improves the knowledge base before adding at most one new result.

Install the repository marketplace and plugin:

```bash
/plugin marketplace add wolfeidau/starlogz
/plugin install starlogz-claude@starlogz
```

Configure the plugin to use your Starlogz deployment:

```bash
claude mcp add --transport http starlogz https://your-starlogz.example/mcp
```

The plugin is an optional Claude Code workflow, not a runtime dependency of the Starlogz server. Repository instructions, specifications, and source remain authoritative when stored memory is stale.

### Use Starlogz with Antigravity

The same `compound-knowledge` skill (`v0.4.0`) is packaged as a native Antigravity plugin under `plugins/starlogz-antigravity/`.

Install it globally so `compound-knowledge` is available across all projects:

```bash
cp -R plugins/starlogz-antigravity ~/.gemini/config/plugins/starlogz
```

Configure your Starlogz deployment (`https://your-starlogz.example/mcp`, Streamable HTTP) in Antigravity's MCP Servers settings (or `~/.gemini/config/mcp_config.json`).

The plugin is an optional Antigravity workflow, not a runtime dependency of the Starlogz server. Repository instructions, specifications, and source remain authoritative when stored memory is stale.

## Configuration

All configuration is via environment variables.

| Variable | Default | Required | Description |
|----------|---------|----------|-------------|
| `HTTP_LISTEN_ADDR` | `localhost:8088` | No | TCP listen address |
| `SERVER_URL` | `http://localhost:8088` | No | Public base URL, used in OAuth2 discovery documents |
| `GITHUB_CLIENT_ID` | (none) | Yes | GitHub app client ID |
| `GITHUB_CLIENT_SECRET` | (none) | Yes | GitHub app client secret |
| `DATABASE_URL` | (none) | Yes | PostgreSQL connection string (pgx DSN) |
| `REFRESH_TOKEN_GRACE_PERIOD` | `30s` | No | How long a rotated refresh token remains accepted for retry. Set to `0s` to disable grace retries. Values above `60s` are rejected. |
| `RETIRED_REFRESH_TOKEN_RETENTION` | `24h` | No | How long hashed retired refresh tokens are retained for refresh diagnostics. Must be at least the grace period. |
| `UI_SESSION_IDLE_TTL` | `168h` | No | How long an inactive dashboard session remains valid. |
| `UI_SESSION_TTL` | `720h` | No | Maximum lifetime of a dashboard session. Must be at least the idle lifetime. |
| `OPERATOR_GITHUB_IDS` | (none) | No | Comma-separated GitHub numeric IDs allowed to access service-wide operations. An empty value disables operator access. |
| `EVENT_BUS_NAME` | (none) | No | EventBridge bus for privacy-safe core-flow events. Omit to use the no-op publisher. |
| `OPERATIONS_LOG_GROUP_NAME` | (none) | No | CloudWatch wide-event log group queried for operator-only 24-hour aggregates. Omit to disable operational telemetry. |
| `ENVIRONMENT` | `local` | No | Deployment environment included in wide events. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | (none) | No | OTLP collector endpoint. Omit to disable telemetry entirely. |
| `OTEL_EXPORTER_OTLP_HEADERS` | (none) | No | e.g. `x-honeycomb-team=<key>` |
| `SENTRY_DSN` | (none) | No | Sentry DSN. Omit to disable Sentry error reporting. |
| `SENTRY_ENVIRONMENT` | (none) | No | Sentry environment tag, e.g. `production`, `staging`. |
| `CIMD_ENABLED` | `false` locally; `true` in Terraform deploys | No | Enables OAuth Client ID Metadata Document support. Set to `false` to disable CIMD quickly without code rollback. |
| `SSM_SECRETS_PATH` | (none) | No | SSM Parameter Store path whose parameters are loaded into environment variables at startup (parameter basename upper-cased). Existing environment variables win. Omit to disable. |
| `JWK_CONTENT` | (none) | One of `--jwk-path` or `JWK_CONTENT` | JSON web key content used to sign auth tokens; alternative to `--jwk-path`. |
| `TOKEN_ENCRYPTION_KEY_PREVIOUS` | (none) | No | Previous base64-encoded 32-byte token encryption key, used only for decryption during key rotation. |

## Observability events

When `EVENT_BUS_NAME` is configured, the server publishes one bounded, privacy-safe completion event for each core OAuth, UI session, and MCP tool flow. The event names, attributes, failure semantics, and CloudWatch query examples are documented in [spec/events.md](spec/events.md).

## Deploy to AWS

The server runs as an AWS Lambda function fronted by API Gateway HTTP API, as a native Go Lambda (`starlogz-server lambda`) with an in-process API Gateway v2 to `net/http` adapter. Infrastructure is managed by Terraform.

### Prerequisites

- [goreleaser](https://goreleaser.com) — builds the Lambda binary
- AWS CLI — authenticated to the target account
- Terraform >= 1.10
- A [PlanetScale Postgres database cluster](https://planetscale.com/postgres)
- `infra/terraform/terraform.tfvars` populated with the non-secret settings (see `variables.tf`; the file is gitignored). Secrets live in SSM, see [Secrets](#secrets)
- An existing S3 bucket for Terraform state, with its name stored in an SSM parameter

### Terraform state

State is stored in S3 with S3-native locking (`use_lockfile`). The bucket is not managed by this configuration. Initialise with `bin/tf-init` instead of `terraform init`. It reads the bucket name from the SSM parameter `/config/dev/master/terraform_bucket` (override with `TF_STATE_BUCKET_PARAM`) and passes it as `-backend-config`. Extra arguments are forwarded to `terraform init`. `bin/deploy` runs it before every plan.

### Secrets

Secrets are SSM SecureString parameters (standard tier, AWS managed `aws/ssm` key) under `/config/{env}/{branch}/starlogz/`. They never appear in `terraform.tfvars`, Terraform state, or Lambda configuration. The Lambda receives only `SSM_SECRETS_PATH` and loads every parameter under it at cold start, exporting each as an environment variable named by the upper-cased parameter name.

| Parameter | Environment variable | Notes |
|-----------|----------------------|-------|
| `database_url` | `DATABASE_URL` | Append `?pool_max_conns=2` to cap per-instance connections |
| `github_client_secret` | `GITHUB_CLIENT_SECRET` | |
| `token_encryption_key` | `TOKEN_ENCRYPTION_KEY` | `openssl rand -base64 32` |
| `token_encryption_key_previous` | `TOKEN_ENCRYPTION_KEY_PREVIOUS` | Only during rotation; decrypt-only |
| `jwk_content` | `JWK_CONTENT` | Output of `starlogz-server keygen` |
| `sentry_dsn` | `SENTRY_DSN` | Optional |

Create them before the first deploy:

```bash
read -rs VALUE && aws ssm put-parameter --name /config/dev/main/starlogz/database_url \
  --type SecureString --tier Standard --value "$VALUE" && unset VALUE
```

#### Rotating a secret

1. For `token_encryption_key` only, first copy the current value to `token_encryption_key_previous`.
2. Run `put-parameter --overwrite` with the new value.
3. Bump `secrets_revision` in `terraform.tfvars` and run `bin/deploy` so new Lambda instances load it.
4. For the encryption key, delete `token_encryption_key_previous` once old grants have expired. GitHub tokens encrypted with the old key become undecryptable after that, and users must reconnect GitHub.

Rotating `jwk_content` invalidates outstanding access tokens (15-minute lifetime); clients recover by refreshing.

### First deploy

Create the [secrets](#secrets) first. The deployment S3 bucket is created by Terraform, so bootstrap in two steps:

```bash
# 0. Initialise the state backend
./bin/tf-init

# 1. Create the S3 bucket only
terraform -chdir=infra/terraform apply -target=aws_s3_bucket.deploy

# 2. Build, package, and upload the function
./bin/deploy

# 3. Apply the rest (update function_s3_key and function_version in terraform.tfvars first)
terraform -chdir=infra/terraform plan -out output.tfplan
terraform -chdir=infra/terraform apply "output.tfplan"
```

Terraform publishes prod at `https://starlogz.{domain}` and non-prod
environments at `https://starlogz-{env}.{domain}`. Configure the GitHub App
with the upstream callback URL printed by Terraform:

```bash
terraform -chdir=infra/terraform output github_oauth_callback_url
```

The first-party browser UI uses this same service host as its own OAuth
redirect URI:

```bash
terraform -chdir=infra/terraform output ui_oauth_callback_url
```

### Subsequent deploys

```bash
./bin/deploy          # deploys to dev
./bin/deploy prod     # deploys to a different env
```

The script builds with goreleaser, reads the version from `dist/metadata.json`, packages the zip, and prompts for confirmation before each of the four destructive steps: S3 upload, terraform plan, database migration, and terraform apply. `function_s3_key` and `function_version` are passed as `-var` flags so `terraform.tfvars` does not need to be edited between deploys.

Terraform now deploys with `cimd_enabled = true` by default. To disable it for a rollback or incident response, apply with `-var 'cimd_enabled=false'` or set that value in `terraform.tfvars`.

### Importing existing resources

If AWS auto-created resources before Terraform managed them (e.g. the Lambda log group), import them before applying:

```bash
terraform -chdir=infra/terraform import aws_cloudwatch_log_group.lambda /aws/lambda/starlogz-dev
```

## Commands

```
starlogz-server http     --jwk-path <path>   # Run the MCP HTTP server
starlogz-server keygen   --output <path>      # Generate an ES384 signing key (JWK)
```

`keygen` prints the public key fingerprint (SHA256) on success. Store `key.jwk` securely; it signs every token the server issues.

## Authentication

starlogz implements a standards-compliant OAuth2 authorization server:

- **Discovery** `/.well-known/oauth-authorization-server` (RFC 8414)
- **Dynamic Client Registration** `/oauth2/register` (RFC 7591, unauthenticated)
- **Authorization** `/oauth2/authorize` — PKCE required (S256 only)
- **Token** `/oauth2/token` — `authorization_code` and `refresh_token` grants
- **JWKS** `/.well-known/jwks` — public key set, cached 24 h
- **Logout** `/auth/logout` — persistently revokes the bearer token by JTI

Access tokens are ES384-signed JWTs with a 15-minute expiry. Every token includes
a `jti` (UUID v4) checked against the persistent revocation store on each
request. Eligible MCP clients also receive a rotating opaque refresh token with
a short retry grace period.

**GitHub App required.** starlogz uses a GitHub App (not an OAuth App) as its identity provider. Create one at [github.com/settings/apps](https://github.com/settings/apps) and enable **Expire user authorization tokens** in its settings — this causes GitHub to issue short-lived access tokens (8 h) alongside a long-lived refresh token (~184 days), which starlogz stores encrypted in the `grants` table for future silent renewal.

User permissions requested: `read:user`, `user:email`. If the primary email is private, the server falls back to the `/user/emails` endpoint to obtain a verified address.

GitHub is the only supported identity provider right now. Additional providers (GitLab, Google, and others) are planned using [`golang.org/x/oauth2`](https://pkg.go.dev/golang.org/x/oauth2).

See [`spec/auth.md`](spec/auth.md) for the full flow.

## Database

PostgreSQL is the only backing store. The schema is applied by an embedded migration runner: local `http` applies it at startup, while AWS deploys apply it from `bin/deploy` before `terraform apply`. Lambda (`MIGRATE_ON_START=false`) only verifies the schema version and fails init if it is behind.

### Schema overview

`users`: created or upserted on each successful GitHub login.

`projects`: owned by one user, addressed by `(owner_id, slug)`. Auto-created on first `insight_write`.

`insights`: the core table. Key fields:

| Column | Type | Notes |
|--------|------|-------|
| `key` | `text \| NULL` | Optional stable identifier; unique per project among live insights |
| `content` | `text` | The insight body |
| `category` | `text` | Required on write. One of: `fact`, `decision`, `insight`, `preference`, `context`, `general` |
| `source` | `text` | Required on write. One of: `user`, `repo`, `agent`, `command` |
| `tags` | `text[]` | GIN-indexed for tag filtering |
| `search_vector` | `tsvector` | Generated column; GIN-indexed for full-text search |
| `deleted_at` | `timestamptz \| NULL` | `NULL` = live; set on soft-delete |

Insights are never physically deleted. `deleted_at` gates all list and search queries.

### psql wrapper

```bash
./bin/psql                 # connects to the Docker Compose Postgres instance
./bin/psql -c "SELECT count(*) FROM insights WHERE deleted_at IS NULL;"
```

## Tests

```bash
go test ./...
```

Store tests spin up a real PostgreSQL container via `testcontainers-go`. Docker must be running.

- `internal/oidc/` — full OAuth2 flow: DCR, PKCE authorization, token exchange, revocation
- `internal/server/` — health endpoint, JWT middleware, MCP tool dispatch
- `internal/store/` — user/project/insight CRUD, full-text search, soft-delete

## Observability

Traces and metrics are exported via OTLP gRPC when `OTEL_EXPORTER_OTLP_ENDPOINT` is set. All HTTP handlers are wrapped with `otelhttp`. Omitting the endpoint disables telemetry with no overhead.

Refresh-token grants emit the `starlogz.oauth.refresh_token_grants` counter with low-cardinality `outcome` and `reason` labels. The same reason values are present in structured logs. These labels are operator diagnostics, not a client API contract; OAuth clients should continue to rely on standard token endpoint errors such as `invalid_grant`, `invalid_client`, and `server_error`.

Refresh-token reason values:

| Reason | Meaning |
|--------|---------|
| `rotated` | Normal successful refresh; the Starlogz and GitHub refresh tokens were rotated. |
| `grace_retry` | A previous Starlogz refresh token was accepted inside the configured grace window, default `30s`. |
| `recently_rotated_grace_expired` | A previously rotated token was presented after the grace window. |
| `recently_removed` | The token was known in the retired-token retention window, default `24h`, but the grant was torn down. |
| `github_expired` | The stored GitHub refresh token expired, so the grant was removed. |
| `github_invalid` | GitHub rejected the stored refresh token as invalid, so the grant was removed. |
| `github_missing_refresh` | GitHub did not provide a refresh token when one was required to continue the chain. |
| `client_mismatch` | The refresh token was presented by a different OAuth client. |
| `grant_undecryptable` | The stored grant could not be decrypted, for example after the token encryption key changed without `TOKEN_ENCRYPTION_KEY_PREVIOUS`; the client must reauthorize. |
| `never_seen` | No active or retained record exists for the submitted refresh token. |
| `server_error` | Internal or upstream transient failure prevented refresh completion. |

Error events are forwarded to Sentry when `SENTRY_DSN` is set. Only `Error`-level log records are captured; `Info` and `Warn` are not forwarded. The HTTP middleware also captures panics and associates them with the triggering request. Omitting `SENTRY_DSN` disables Sentry entirely with no overhead.

## Current limitations

- Personal projects only, no org or team ownership
- No insight versioning, keyed-insight updates overwrite content and tags in place
- No cross-user access control, any authenticated user can read or write any project by slug
- English full-text only, `to_tsvector('english', ...)` is hardcoded
- Cursor pagination is available for insight listing; search remains limited to
  its first bounded result set

## Built with AI

This project is built with AI-assisted development workflows using tools including [OpenAI Codex](https://developers.openai.com/codex/), [Claude Code](https://claude.ai/code), [Antigravity](https://antigravity.google/), and [Cursor](https://cursor.com). Starlogz also provides persistent project memory to Codex, Claude Code, and Antigravity through the optional `compound-knowledge` plugins described above.

## License

This application is released under Apache 2.0 license and is copyright [Mark Wolfe](https://www.wolfe.id.au).

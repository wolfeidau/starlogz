# OAuth2 authentication and authorization

> Status: Current contract
> Last reviewed: 2026-07-29
> Authority: Behavioral and security contract; current code, migrations, and tests provide implementation evidence.

## Architecture

Starlogz is both an OAuth2 authorization server and an MCP resource server.
GitHub is the upstream identity provider. After GitHub authentication, Starlogz
issues its own credentials for the MCP resource at `<server-url>/mcp`.

MCP clients use a short-lived ES384 access-token JWT and, when available, an
opaque refresh token. The first-party dashboard exchanges an authorization code
for a JWT only as a login bootstrap, then replaces it with the opaque browser
session described in [web_sessions.md](web_sessions.md).

Production requires a GitHub App with expiring user authorization tokens
enabled. GitHub access and refresh tokens are encrypted before persistence.
Without a GitHub refresh token, Starlogz can issue an access-token JWT but
cannot issue its own refresh token or persist a refresh grant.

## Discovery and authorization flow

An MCP client:

1. Probes `/mcp` and receives a bearer challenge with the protected-resource
   metadata URL and `scope="insights:read insights:write"`. `insights:read` is
   the minimum scope for `/mcp`; write tools require `insights:write`.
   Challenges carry `error="invalid_token"` when a presented token is rejected
   and `error="insufficient_scope"` on 403, and no error code when no token was
   sent.
2. Reads protected-resource and authorization-server metadata.
3. Identifies itself through an existing registration, Dynamic Client
   Registration (DCR), or an HTTPS Client ID Metadata Document (CIMD) when
   enabled.
4. Starts an authorization-code flow using PKCE `S256`.
5. Redirects the user through GitHub authentication.
6. Confirms the resolved client, validated redirect URI, and requested Starlogz
   scopes on a Starlogz-hosted page.
7. Receives a single-use authorization code and `iss` (RFC 9207) at its
   validated redirect URI.
8. Exchanges the code, matching `client_id`, `redirect_uri`, and PKCE verifier,
   for a Starlogz access token and, when eligible, a refresh token.
9. Sends the access token as `Authorization: Bearer <token>` to `/mcp`.

Pending authorization state and authorization codes are single-use PostgreSQL
records. Pending state expires after 10 minutes; authorization codes expire
after 5 minutes. Post-GitHub confirmation state expires after 10 minutes, and
the authorization-code lifetime starts only after approval. Atomic consume
operations prevent replay across server instances.

### Post-GitHub client confirmation

After GitHub authentication and user persistence, every resolved client except
the explicitly configured first-party `starlogz-ui` client requires a Starlogz
confirmation. A client-supplied name never grants first-party status. The
server-rendered page shows an identity card with the client name, or `Unnamed
client`, a Starlogz-owned fallback tile, the full client ID, the full validated
redirect URI, and each requested scope with a fixed Starlogz-owned description.
For CIMD clients it prominently shows the metadata hostname and explains that
the displayed details came from that domain. When a safe CIMD logo was bound at
authorization start, the card displays its canonical PNG instead of the
fallback tile. Client-controlled values are escaped; the response loads no
remote client resources.

The form contains only a random one-time confirmation token and an
`approve` or `deny` decision. All identity, client, redirect, scope, PKCE, and
OAuth state values remain in encrypted or trusted server-side state. The token
is stored only as a SHA-256 hash. Approval atomically consumes the confirmation
and creates a five-minute authorization code. Denial consumes the confirmation
without creating a code. Expired, malformed, concurrent, and replayed
submissions fail closed with errors that do not disclose token existence.

Approval returns `303 See Other` with `code` and the original client `state`.
Denial returns `303 See Other` with `error=access_denied` and the original
state. Both include `iss` (the server base URL, RFC 9207) and preserve
unrelated validated redirect query parameters while replacing reserved OAuth
response parameters. The page replaces the consumed
GitHub callback URL in browser history before interaction. The first-party
dashboard retains its direct post-GitHub authorization-code redirect.

Migration defaults allow pending requests created before deployment to finish
without confirmation. This creates an intentional compatibility window bounded
by the pending authorization's ten-minute lifetime; newly initiated requests
handled entirely by the updated server follow the confirmation requirement.

## Scopes

| Scope | Current use |
|---|---|
| `insights:read` | Required by the MCP transport and all MCP tools. |
| `insights:write` | Additionally required by write, update, and delete tools. |
| `org:admin` | Accepted when a client explicitly registers it, for forward-compatible organization administration; no current MCP tool requires it, so neither metadata document advertises it. |

Scopes are stored in the JWT as a space-delimited `scope` claim. An
authorization request cannot exceed the resolved client's allowed scope set.
When the request omits scope, Starlogz uses the resolved client scope when
available and otherwise defaults to `insights:read`.

## Dynamic Client Registration

`POST /oauth2/register` implements RFC 7591 for public clients.

Example request:

```json
{
  "redirect_uris": ["https://client.example.com/callback"],
  "client_name": "My MCP Client",
  "grant_types": ["authorization_code", "refresh_token"],
  "response_types": ["code"],
  "token_endpoint_auth_method": "none",
  "scope": "insights:read insights:write"
}
```

`redirect_uris` is required and each value must satisfy one of these policies:

- absolute HTTPS URI with a host;
- HTTP loopback URI using `localhost`, `127.0.0.1`, or `[::1]`;
- absolute custom-scheme URI for a native application.

Relative URIs and URIs containing fragments, wildcards, or userinfo are
rejected. `javascript:` and `data:` schemes are rejected. DCR accepts at most
10 redirect URIs; the body is limited to 64 KiB; redirect URIs are limited to
2048 bytes; `client_name` to 256 bytes; and `scope` to 1024 bytes.

Only `token_endpoint_auth_method=none`, authorization codes, refresh tokens,
and response type `code` are supported. Omitted scope defaults to
`insights:read insights:write`. Supplied scopes must be supported. Successful
DCR normalizes grant types to `authorization_code` and `refresh_token` and does
not issue a client secret. Key-based metadata (`jwks`, `jwks_uri`,
`software_statement`) is ignored and not returned in the registration response.

Registrations are persisted without expiry and can be reused. Successful
authorization and token operations update `last_used_at` at most once per
24 hours. This is an activity signal for future conservative cleanup, not a
current expiry policy.

## Client ID Metadata Documents

When `CIMD_ENABLED` is true, an otherwise unknown HTTPS URL `client_id` is
resolved as a Client ID Metadata Document. Persisted first-party and DCR clients
always take precedence, so a registered client ID is never reinterpreted as a
remote document. DCR remains advertised and operational.

The client identifier is limited to 2048 bytes and must be an absolute HTTPS
URL with a hostname and path. Userinfo, fragments, query components, dot path
segments, explicit ports, and IP-literal hosts are rejected. DNS answers must
pass the dedicated public-address policy. The resolver ignores environment
proxy settings, validates addresses again when connecting, preserves the TLS
hostname, never follows redirects, and applies a three-second timeout.

The response must be a `200` JSON document no larger than 5 KiB with no trailing
JSON value. It must provide an exact string match for `client_id`, a non-empty
`client_name` no longer than 256 bytes, and one to ten valid `redirect_uris`.
Scope metadata is limited to 1024 bytes. Only public clients using
`token_endpoint_auth_method=none` and supported Starlogz scopes are accepted.
As CIMD requires, declared `grant_types` and `response_types` are reduced to
the values Starlogz supports and other values are ignored. The result must
include the authorization-code grant and response type `code`; the refresh
grant is enabled only when declared. Omitted authentication method, grant types, response types, and scope
default to `none`, `authorization_code`, `code`, and
`insights:read insights:write`, respectively. Key-based or signed client
metadata is not supported. Presentation fields other than `logo_uri` are
ignored.

An optional `logo_uri` is presentation data and never affects whether an
otherwise valid client can authorize. Starlogz accepts an absolute public-host
HTTPS URL of at most 2048 bytes with a path, no userinfo, fragment, explicit
port, or IP-literal host; query parameters and a host different from the client
ID are permitted. The server fetches it without environment proxies or
redirects, reuses the CIMD public-address and DNS-rebinding protections, and
applies a two-second timeout and 256 KiB response limit. Only matching PNG and
JPEG content up to 1024 pixels per dimension and one million pixels is decoded.
It is scaled without upscaling to fit 128 by 128 pixels, re-encoded as a
metadata-free PNG, and retained only when the result is at most 96 KiB. Any URL,
network, status, media, size, dimension, or decode failure omits the logo and
continues authorization.

CIMD redirect URIs use the DCR syntax policy. Authorization requires an exact
match except that an HTTP loopback redirect may select a different port while
retaining the same loopback host, path, query, and fragment. This supports
native clients that bind an ephemeral local port.

Resolution happens only when authorization starts. The exact client ID,
display name, client kind, optional canonical client-logo PNG, redirect URI,
scope, PKCE challenge, and refresh eligibility are bound into single-use
server-side state. Logo bytes exist only in the ten-minute pending authorization
row and confirmation response; they are not copied into confirmation records,
authorization codes, grants, or OAuth client registrations. Token exchange and
refresh do not fetch the metadata document again, and CIMD documents are not
copied into `oauth_clients`.

The rationale and lasting tradeoffs are recorded in [cimd.md](cimd.md).

## Authorization-code grant

PKCE `S256` is mandatory. The authorization request includes:

```text
GET /oauth2/authorize
  ?client_id=<resolved-client-id>
  &redirect_uri=<validated-uri>
  &response_type=code
  &scope=insights:read insights:write
  &state=<client-state>
  &code_challenge=<base64url-sha256-verifier>
  &code_challenge_method=S256
```

The token request is form encoded:

```text
POST /oauth2/token

grant_type=authorization_code
&code=<authorization-code>
&redirect_uri=<same-redirect-uri>
&client_id=<same-client-id>
&code_verifier=<pkce-verifier>
```

The server consumes the authorization code before validating the exchange, so
a failed or replayed exchange requires restarting the authorization flow. The
code is bound to the client ID, redirect URI, granted scope, and PKCE challenge.

The response always has `Cache-Control: no-store`. An access token expires in
15 minutes. A refresh token is included only when the authorization-time client
metadata permits the refresh grant and GitHub supplied a refresh token:

```json
{
  "access_token": "<signed-jwt>",
  "token_type": "Bearer",
  "expires_in": 900,
  "scope": "insights:read insights:write",
  "refresh_token": "<opaque-token>",
  "refresh_token_expires_in": 15897600
}
```

Refresh behavior is specified in [refresh_tokens.md](refresh_tokens.md).

## Access-token JWT

Tokens are signed with ES384 using a P-384 key. Every issued token contains:

| Claim | Contract |
|---|---|
| `iss` | Exact configured server base URL. |
| `sub` | Internal Starlogz user UUID. |
| `aud` | Array containing the exact `<server-url>/mcp` resource URL. |
| `scope` | Non-empty, space-delimited granted scopes. |
| `jti` | Unique UUID v4 used for revocation. |
| `client_id` | Exact canonical OAuth client identifier bound to the authorization or refresh grant. |
| `iat` | Issued-at timestamp. |
| `exp` | Expiry timestamp, normally 15 minutes after issuance. |

Verification requires a valid ES384 signature, exact issuer, matching MCP
audience, non-empty subject and scope, expiry, and `jti`. It then checks the
persistent revocation store. A revocation-store failure rejects the token rather
than accepting it without a revocation check. A present `client_id` must be a
non-empty string of at most 2048 bytes and is exposed to MCP handlers through
`auth.TokenInfo.Extra["client_id"]`.

Access tokens issued before client attribution was deployed remain valid without
`client_id` until they expire. Newly issued tokens always contain the claim.

`POST /auth/logout` verifies the bearer token and records its `jti` through its
expiry. Refresh rotation also revokes the previous access token atomically with
the grant update. Revocations are shared across server instances.

## JWKS and signing-key rotation

`GET /.well-known/jwks` returns the current public P-384 key with `use=sig`,
`alg=ES384`, and a thumbprint-derived `kid`. The response is cacheable for
24 hours.

The server publishes one signing key. Rotation requires restarting with a new
key. Tokens signed by the previous key stop verifying after rotation, so users
must authenticate again. Zero-downtime multi-key rotation is not supported.

## Persisted credentials

The `grants` table contains only refresh-capable grants. Each row associates a
JWT `jti`, internal user UUID, client ID, scope, non-empty Starlogz refresh
token, encrypted GitHub access and refresh tokens, and their expiries.
Access-token-only JWTs remain stateless and do not create a grant row.
`TOKEN_ENCRYPTION_KEY` supplies the 32-byte encryption key. Current table shape
and encryption mechanics are owned by the migrations and store implementation.

Standalone API-key bearer authentication is not implemented. OAuth access-token
JWTs are the only credentials accepted by the MCP bearer-token verifier.

## Endpoint reference

| Endpoint | Method | Authentication | Purpose |
|---|---|---|---|
| `/.well-known/oauth-authorization-server` | GET | None | RFC 8414 authorization-server metadata. |
| `/.well-known/openid-configuration` | GET | None | Compatibility discovery document. |
| `/.well-known/oauth-protected-resource` | GET | None | RFC 9728 MCP resource metadata. |
| `/.well-known/jwks` | GET | None | Current JWT verification key. |
| `/oauth2/register` | POST | None | Dynamic Client Registration. |
| `/oauth2/authorize` | GET | None | Starts the GitHub-backed authorization flow. |
| `/oauth2/authorize/confirm` | POST | One-time confirmation token | Approves or denies an authenticated external-client request. |
| `/oauth2/token` | POST | None | Exchanges authorization codes or refresh tokens. |
| `/auth/github/callback` | GET | GitHub state | Completes upstream authentication. |
| `/auth/logout` | POST | Bearer JWT | Revokes the access token. |
| `/mcp` | GET, POST | Bearer JWT with `insights:read` | Stateless MCP transport. |
| `/health` | GET | None | Health response. |

Dashboard login, callback, session, and logout behavior is covered by
[web_sessions.md](web_sessions.md).

## Browser response security

All responses set `nosniff`, deny framing, disable legacy XSS filtering, use a
`no-referrer` policy, disable camera, geolocation, microphone, payment, and USB
browser capabilities, and apply a restrictive content security policy. HTTPS
deployments additionally set host-only HSTS for one year. HSTS does not include
subdomains or preload. COOP and CORP are intentionally omitted to preserve
OAuth popup coordination and cross-origin MCP Inspector compatibility.

The confirmation response replaces the global policy with `default-src
'none'`, nonce-only inline script and style sources, `img-src data:` for the
server-sanitized embedded logo, and framing and base-URI denial. Its form action
permits the Starlogz origin and only the validated callback source because
browsers apply `form-action` while following
the form submission's authorization-result redirect. HTTP and HTTPS callbacks
are limited to their exact origin; custom callbacks are limited to their
validated scheme. This follows the [CSP Level 3 form-action and redirect
matching model](https://www.w3.org/TR/CSP/#directive-form-action). Interactive
browser-auth responses use `Cache-Control: no-store`; public static assets,
discovery documents, and JWKS retain their existing cache behavior.

## Discovery contract

Authorization-server metadata advertises:

```json
{
  "authorization_endpoint": "<server-url>/oauth2/authorize",
  "token_endpoint": "<server-url>/oauth2/token",
  "jwks_uri": "<server-url>/.well-known/jwks",
  "registration_endpoint": "<server-url>/oauth2/register",
  "client_id_metadata_document_supported": true,
  "authorization_response_iss_parameter_supported": true,
  "response_types_supported": ["code"],
  "grant_types_supported": ["authorization_code", "refresh_token"],
  "scopes_supported": ["insights:read", "insights:write"],
  "code_challenge_methods_supported": ["S256"],
  "token_endpoint_auth_methods_supported": ["none"]
}
```

`client_id_metadata_document_supported` is present and true only when CIMD is
enabled.

Protected-resource metadata identifies `<server-url>/mcp`, names the server,
points `authorization_servers` at the issuer URL, advertises only
`insights:read` and `insights:write`, and allows bearer credentials only in the
`Authorization` header. Both metadata documents omit unused `org:admin` so
general-purpose clients do not request it during initial authorization, as
recommended by the [MCP scope-minimization
guidance](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization#scope-selection-strategy).

## Current constraints

- GitHub is the only upstream identity provider.
- Only public OAuth clients are supported; no client secret is issued.
- Token introspection and RFC token-revocation endpoints are not advertised.
- DCR registrations are permanent; automated stale-registration cleanup is not
  implemented.
- CIMD supports unsigned public-client metadata only and fetches the document
  for each new authorization attempt; persistent or distributed caching is not
  implemented.
- OAuth state, authorization codes, revocations, clients, and grants require
  PostgreSQL. Database failures fail closed.

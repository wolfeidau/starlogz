package server

import (
	"fmt"
	"net/http"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// The SDK derives the challenge scope from the enforced scopes, so a read-only
// minimum would steer clients to request read-only tokens.
const mcpChallengeScope = "insights:read insights:write"

// mcpBearerAuth requires insights:read but challenges for both scopes.
func mcpBearerAuth(verifier auth.TokenVerifier, resourceMetadataURL string) func(http.Handler) http.Handler {
	verify := auth.RequireBearerToken(verifier, nil)

	return func(next http.Handler) http.Handler {
		scoped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !slices.Contains(auth.TokenInfoFromContext(r.Context()).Scopes, "insights:read") {
				http.Error(w, "insufficient scope", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
		inner := verify(scoped)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inner.ServeHTTP(&challengeWriter{
				ResponseWriter:      w,
				resourceMetadataURL: resourceMetadataURL,
				hasCredentials:      r.Header.Get("Authorization") != "",
			}, r)
		})
	}
}

type challengeWriter struct {
	http.ResponseWriter
	resourceMetadataURL string
	hasCredentials      bool
}

func (w *challengeWriter) WriteHeader(status int) {
	var errParam string
	switch {
	case status == http.StatusForbidden:
		errParam = `error="insufficient_scope", `
	case status == http.StatusUnauthorized && w.hasCredentials: // RFC 6750 §3.1: no error code without credentials
		errParam = `error="invalid_token", `
	case status != http.StatusUnauthorized:
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer %sresource_metadata=%q, scope=%q", errParam, w.resourceMetadataURL, mcpChallengeScope))
	w.ResponseWriter.WriteHeader(status)
}

func (w *challengeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

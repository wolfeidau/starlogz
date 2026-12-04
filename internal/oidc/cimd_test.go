package oidc

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveCIMDDocumentFiltersUnsupportedTypes(t *testing.T) {
	clientID := "https://claude.ai/oauth/mcp-oauth-client-metadata"
	// Claude's published document, which declares the jwt-bearer grant.
	metadata := []byte(`{
		"client_id": "https://claude.ai/oauth/mcp-oauth-client-metadata",
		"client_name": "Claude",
		"client_uri": "https://claude.ai",
		"redirect_uris": ["https://claude.ai/api/mcp/auth_callback"],
		"grant_types": ["authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:jwt-bearer"],
		"response_types": ["code"],
		"token_endpoint_auth_method": "none"
	}`)

	resolver := testLogoResolver(func(*http.Request) (*http.Response, error) {
		return logoResponse(http.StatusOK, "application/json", metadata), nil
	})
	client, err := resolver.Resolve(t.Context(), clientID)
	require.NoError(t, err)
	require.Equal(t, clientID, client.ClientID)
	require.True(t, client.RefreshAllowed)
}

func TestResolveCIMDDocumentGrantAndResponseTypes(t *testing.T) {
	tests := []struct {
		name           string
		types          string
		wantErr        bool
		refreshAllowed bool
	}{
		{name: "defaults when omitted", types: ``},
		{name: "extra response type ignored", types: `"response_types":["code","token"],`},
		{name: "unsupported grant ignored", types: `"grant_types":["authorization_code","implicit"],`},
		{name: "refresh enabled when declared", types: `"grant_types":["authorization_code","refresh_token"],`, refreshAllowed: true},
		{name: "only unsupported grants", types: `"grant_types":["implicit"],`, wantErr: true},
		{name: "refresh without authorization code", types: `"grant_types":["refresh_token"],`, wantErr: true},
		{name: "only unsupported response types", types: `"response_types":["token"],`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientID := "https://client.example.com/oauth/client-metadata.json"
			metadata := []byte(`{` + tt.types + `
				"client_id": "https://client.example.com/oauth/client-metadata.json",
				"client_name": "Example Client",
				"redirect_uris": ["https://client.example.com/callback"]
			}`)
			resolver := testLogoResolver(func(*http.Request) (*http.Response, error) {
				return logoResponse(http.StatusOK, "application/json", metadata), nil
			})

			client, err := resolver.Resolve(t.Context(), clientID)
			if tt.wantErr {
				require.ErrorIs(t, err, ErrCIMDInvalidMetadata)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.refreshAllowed, client.RefreshAllowed)
		})
	}
}

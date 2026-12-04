package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/domain/session"
)

func TestMCPAuthorizationDiscovery(t *testing.T) {
	handler := New(Config{PublicURL: testIssuer + "/mcp"}, nil, nil, nil, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.Equal(t, `Bearer resource_metadata="`+testIssuer+resourceMetadataPath+`"`, response.Header().Get("WWW-Authenticate"))

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, resourceMetadataPath, nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{
		"resource":"`+testIssuer+`/mcp",
		"authorization_servers":["`+testIssuer+`"],
		"bearer_methods_supported":["header"],
		"scopes_supported":["fatsecret:diary","offline_access"]
	}`, response.Body.String())

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), `"registration_endpoint":"`+testIssuer+`/register"`)
	assert.Contains(t, response.Body.String(), `"code_challenge_methods_supported":["S256"]`)

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodHead, resourceMetadataPath, nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Empty(t, response.Body.String())
}

func TestOAuthRegistrationBindsOneJSONRequest(t *testing.T) {
	handler := New(Config{PublicURL: testIssuer}, nil, nil, nil, &oauthSessionUsecase{})
	const metadata = `{"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"token_endpoint_auth_method":"none","client_name":"ChatGPT"}`
	tests := []struct {
		name       string
		body       string
		statusCode int
	}{
		{
			name:       "valid metadata with an extension",
			body:       metadata,
			statusCode: http.StatusCreated,
		},
		{
			name:       "second JSON value",
			body:       metadata + "{}",
			statusCode: http.StatusBadRequest,
		},
		{
			name:       "body over limit",
			body:       metadata + strings.Repeat(" ", oauthMaxBody),
			statusCode: http.StatusBadRequest,
		},
		{
			name:       "empty body",
			statusCode: http.StatusBadRequest,
		},
		{
			name:       "null metadata",
			body:       "null",
			statusCode: http.StatusBadRequest,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			require.Equal(t, test.statusCode, response.Code, response.Body.String())
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			if test.statusCode == http.StatusCreated {
				assert.JSONEq(t, `{
					"client_id":"test-client",
					"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],
					"token_endpoint_auth_method":"none",
					"grant_types":["authorization_code","refresh_token"],
					"response_types":["code"]
				}`, response.Body.String())
				return
			}

			assert.JSONEq(t, `{"error":"invalid_client_metadata"}`, response.Body.String())
		})
	}
}

func TestOAuthCookieSubmission(t *testing.T) {
	handler := New(Config{PublicURL: testIssuer}, nil, nil, nil, &oauthSessionUsecase{})
	query := url.Values{
		"client_id": {"client"},
		"resource":  {testIssuer + "/mcp"},
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/authorize?"+query.Encode(), nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), `name="interaction_token" value="test-interaction"`)
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))

	form := url.Values{
		"interaction_token": {"test-interaction"},
		"cookie_header":     {"invalid-test-cookie"},
	}
	response = submitSessionForm(handler, "/authorize", form)
	require.Equal(t, http.StatusUnprocessableEntity, response.Code)
	assert.Contains(t, response.Body.String(), `name="interaction_token" value="test-interaction"`)
	assert.NotContains(t, response.Body.String(), "invalid-test-cookie")

	form.Set("cookie_header", testDiaryCookieHeader)
	response = submitSessionForm(handler, "/authorize", form)
	require.Equal(t, http.StatusSeeOther, response.Code)
	assert.Equal(t, "https://chatgpt.com/connector_platform_oauth_redirect?code=test-code&state=test%26state", response.Header().Get("Location"))
	assert.NotContains(t, response.Body.String(), "valid-test-cookie")
}

type tokenSession struct {
	sessionUsecase
	exchange func(session.ExchangeTokenRequest) (session.ExchangeTokenResponse, error)
}

func (s tokenSession) ExchangeToken(_ context.Context, input session.ExchangeTokenRequest) (session.ExchangeTokenResponse, error) {
	return s.exchange(input)
}

func TestOAuthTokenEndpointAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name, form, basicUser, basicSecret string
		method                             string
		cause                              error
		status                             int
		oauthError                         string
	}{
		{"public", "client_id=test-client", "", "", "none", nil, 200, ""},
		{"secret in body", "client_id=test-client&client_secret=test-secret", "", "", "client_secret_post", session.ErrInvalidClient, 400, "invalid_client"},
		{"basic challenge", "", "test-client", "test-secret", "client_secret_basic", session.ErrInvalidClient, 401, "invalid_client"},
		{"mixed credentials", "client_id=test-client", "test-client", "test-secret", "", nil, 400, "invalid_request"},
		{"duplicate client", "client_id=first&client_id=second", "", "", "", nil, 400, "invalid_request"},
		{"rejected grant", "client_id=test-client", "", "", "none", session.ErrInvalidGrant, 400, "invalid_grant"},
		{"invalid scope", "client_id=test-client", "", "", "none", session.ErrInvalidRequest, 400, "invalid_request"},
		{"unsupported grant", "client_id=test-client", "", "", "none", session.ErrUnsupportedGrantType, 400, "unsupported_grant_type"},
		{"internal error", "client_id=test-client", "", "", "none", errors.New("private diagnostic"), 503, "temporarily_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			app := New(Config{PublicURL: testIssuer}, nil, nil, nil, tokenSession{exchange: func(input session.ExchangeTokenRequest) (session.ExchangeTokenResponse, error) {
				calls++
				require.Equal(t, tc.method, input.AuthMethod)
				require.Equal(t, "test-client", input.ClientID)
				if tc.method == "none" {
					require.Empty(t, input.ClientSecret)
				} else {
					require.Equal(t, "test-secret", input.ClientSecret)
				}
				if tc.cause != nil {
					return session.ExchangeTokenResponse{}, tc.cause
				}
				return session.ExchangeTokenResponse{AccessToken: "issued-for-test", TokenType: "Bearer"}, nil
			}})
			request := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(tc.form))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if tc.basicUser != "" {
				request.SetBasicAuth(tc.basicUser, tc.basicSecret)
			}
			response := httptest.NewRecorder()
			app.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code)
			require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			if tc.method == "" {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			if tc.status == 401 {
				require.Equal(t, "Basic", response.Header().Get("WWW-Authenticate"))
			}
			if tc.oauthError != "" {
				require.JSONEq(t, fmt.Sprintf(`{"error":%q}`, tc.oauthError), response.Body.String())
			} else {
				var token oauthTokenResponse
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &token))
				require.Equal(t, "issued-for-test", token.AccessToken)
				require.Equal(t, "Bearer", token.TokenType)
			}
		})
	}
}

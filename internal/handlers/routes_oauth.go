package handlers

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"

	"github.com/labstack/echo/v5"

	"fatsecret-mcp/internal/domain/session"
)

const (
	resourceMetadataPath = "/.well-known/oauth-protected-resource/mcp"
	oauthMaxBody         = 32 << 10
)

type authorizationServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	ScopesSupported                   []string `json:"scopes_supported"`
}

func (h handler) authorizationServerMetadata(c *echo.Context) error {
	return (oauthJSONResponse{
		Status: http.StatusOK,
		Body: authorizationServerMetadata{
			Issuer:                            h.issuer,
			AuthorizationEndpoint:             h.issuer + "/authorize",
			TokenEndpoint:                     h.issuer + "/token",
			RegistrationEndpoint:              h.issuer + "/register",
			ResponseTypesSupported:            []string{"code"},
			GrantTypesSupported:               []string{"authorization_code", "refresh_token"},
			CodeChallengeMethodsSupported:     []string{"S256"},
			TokenEndpointAuthMethodsSupported: []string{"none", "client_secret_post", "client_secret_basic"},
			ScopesSupported:                   []string{"fatsecret:diary", "offline_access"},
		},
	}).write(c)
}

type resourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
	ScopesSupported        []string `json:"scopes_supported"`
}

func (h handler) resourceMetadata(c *echo.Context) error {
	return (oauthJSONResponse{
		Status: http.StatusOK,
		Body: resourceMetadata{
			Resource:               h.issuer + "/mcp",
			AuthorizationServers:   []string{h.issuer},
			BearerMethodsSupported: []string{"header"},
			ScopesSupported:        []string{"fatsecret:diary", "offline_access"},
		},
	}).write(c)
}

type oauthRegisterRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

type oauthRegisterResponse struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"`
	ClientSecretExpiresAt   *int     `json:"client_secret_expires_at,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
}

func (h handler) oauthRegister(c *echo.Context) error {
	oauthNoCache(c)

	r := c.Request()
	mediaType, _, err := mime.ParseMediaType(r.Header.Get(echo.HeaderContentType))
	if err != nil || mediaType != echo.MIMEApplicationJSON {
		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "invalid_client_metadata",
		}).write(c)
	}

	r.Body = http.MaxBytesReader(c.Response(), r.Body, oauthMaxBody)
	var request *oauthRegisterRequest
	err = echo.BindBody(c, &request)
	if err != nil || request == nil {
		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "invalid_client_metadata",
		}).write(c)
	}

	client, err := h.sessionUsecase.RegisterClient(r.Context(), session.RegisterClientRequest{
		RedirectURIs:            request.RedirectURIs,
		TokenEndpointAuthMethod: request.TokenEndpointAuthMethod,
	})
	switch {
	case errors.Is(err, session.ErrInvalidRedirectURI):
		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "invalid_redirect_uri",
		}).write(c)
	case errors.Is(err, session.ErrInvalidClient):
		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "invalid_client_metadata",
		}).write(c)
	case err != nil:
		logHTTPError(c, err)

		return (oauthErrorResponse{
			Status: http.StatusServiceUnavailable,
			Error:  "temporarily_unavailable",
		}).write(c)
	default:
		response := oauthRegisterResponse{
			ClientID:                client.ClientID,
			ClientSecret:            client.ClientSecret,
			RedirectURIs:            client.RedirectURIs,
			TokenEndpointAuthMethod: client.TokenEndpointAuthMethod,
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
		}
		if client.ClientSecret != "" {
			response.ClientSecretExpiresAt = new(int)
		}

		return (oauthJSONResponse{
			Status: http.StatusCreated,
			Body:   response,
		}).write(c)
	}
}

func (h handler) oauthAuthorize(c *echo.Context) error {
	query := c.QueryParams()
	interactionToken, err := h.sessionUsecase.BeginAuthorization(c.Request().Context(), session.BeginAuthorizationRequest{
		ClientID:            query.Get("client_id"),
		RedirectURI:         query.Get("redirect_uri"),
		ResponseType:        query.Get("response_type"),
		CodeChallenge:       query.Get("code_challenge"),
		CodeChallengeMethod: query.Get("code_challenge_method"),
		State:               query.Get("state"),
		Resource:            query.Get("resource"),
		Scope:               query.Get("scope"),
	})
	switch {
	case errors.Is(err, session.ErrInvalidClient), errors.Is(err, session.ErrInvalidRequest), errors.Is(err, session.ErrInvalidRedirectURI):
		return (sessionProblem{
			Status:  http.StatusBadRequest,
			Message: "Start the connection again from ChatGPT.",
		}).write(c)
	case err != nil:
		logHTTPError(c, err)

		return (sessionProblem{
			Status:  http.StatusServiceUnavailable,
			Message: "Try connecting again in a moment.",
		}).write(c)
	default:
		return (authorizationForm{
			Status:           http.StatusOK,
			InteractionToken: interactionToken,
		}).write(c)
	}
}

func (h handler) oauthCompleteAuthorization(c *echo.Context) error {
	interactionToken := c.Request().PostForm.Get("interaction_token")
	result, err := h.sessionUsecase.CompleteAuthorization(c.Request().Context(), session.CompleteAuthorizationRequest{
		InteractionToken: interactionToken,
		CookieInput:      c.Request().PostForm.Get("cookie_header"),
	})
	switch {
	case errors.Is(err, session.ErrInvalidCookie):
		return (authorizationForm{
			Status:           http.StatusUnprocessableEntity,
			InteractionToken: interactionToken,
			InvalidCookie:    true,
		}).write(c)
	case errors.Is(err, session.ErrInvalidGrant), errors.Is(err, session.ErrInvalidClient):
		return (sessionProblem{
			Status:  http.StatusGone,
			Message: "This authorization has expired. Start the connection again from ChatGPT.",
		}).write(c)
	case err != nil:
		logHTTPError(c, err)

		return (sessionProblem{
			Status:  http.StatusServiceUnavailable,
			Message: "Try connecting again in a moment.",
		}).write(c)
	default:
		return h.redirectToChatGPT(c, result)
	}
}

func (h handler) redirectToChatGPT(c *echo.Context, result session.CompleteAuthorizationResponse) error {
	redirect, err := url.Parse(result.RedirectURI)
	if err != nil || redirect.Scheme != "https" || redirect.Host != "chatgpt.com" || redirect.User != nil {
		logHTTPError(c, errors.New("invalid OAuth callback returned by session usecase"))

		return (sessionProblem{
			Status:  http.StatusServiceUnavailable,
			Message: "Try connecting again from ChatGPT.",
		}).write(c)
	}

	query := redirect.Query()
	query.Set("code", result.Code)
	if result.State != "" {
		query.Set("state", result.State)
	}
	redirect.RawQuery = query.Encode()

	sessionPageHeaders(c)

	return c.Redirect(http.StatusSeeOther, redirect.String())
}

type authorizationForm struct {
	Status           int
	InteractionToken string
	InvalidCookie    bool
}

func (reply authorizationForm) write(c *echo.Context) error {
	return (sessionPage{
		Title:            "Connect FatSecret to ChatGPT",
		InteractionToken: reply.InteractionToken,
		InvalidCookie:    reply.InvalidCookie,
		ShowForm:         true,
	}).write(c, reply.Status)
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

func (h handler) oauthToken(c *echo.Context) error {
	oauthNoCache(c)
	r := c.Request()
	if !readOAuthForm(c) {
		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "invalid_request",
		}).write(c)
	}

	clientID, clientSecret, authMethod, ok := oauthClientCredentials(r)
	if !ok {
		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "invalid_request",
		}).write(c)
	}

	tokens, err := h.sessionUsecase.ExchangeToken(r.Context(), session.ExchangeTokenRequest{
		GrantType:    r.PostForm.Get("grant_type"),
		ClientID:     clientID,
		ClientSecret: clientSecret,
		AuthMethod:   authMethod,
		Code:         r.PostForm.Get("code"),
		CodeVerifier: r.PostForm.Get("code_verifier"),
		RedirectURI:  r.PostForm.Get("redirect_uri"),
		RefreshToken: r.PostForm.Get("refresh_token"),
		Resource:     r.PostForm.Get("resource"),
		Scope:        r.PostForm.Get("scope"),
	})
	switch {
	case errors.Is(err, session.ErrInvalidClient):
		if authMethod == "client_secret_basic" {
			c.Response().Header().Set("WWW-Authenticate", "Basic")
			return (oauthErrorResponse{
				Status: http.StatusUnauthorized,
				Error:  "invalid_client",
			}).write(c)
		}

		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "invalid_client",
		}).write(c)
	case errors.Is(err, session.ErrInvalidGrant):
		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "invalid_grant",
		}).write(c)
	case errors.Is(err, session.ErrUnsupportedGrantType):
		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "unsupported_grant_type",
		}).write(c)
	case errors.Is(err, session.ErrInvalidRequest):
		return (oauthErrorResponse{
			Status: http.StatusBadRequest,
			Error:  "invalid_request",
		}).write(c)
	case err != nil:
		logHTTPError(c, err)

		return (oauthErrorResponse{
			Status: http.StatusServiceUnavailable,
			Error:  "temporarily_unavailable",
		}).write(c)
	default:
		return (oauthJSONResponse{
			Status: http.StatusOK,
			Body:   oauthTokenResponse(tokens),
		}).write(c)
	}
}

func oauthClientCredentials(r *http.Request) (string, string, string, bool) {
	if r.Header.Get("Authorization") == "" {
		if r.PostForm.Has("client_secret") {
			return r.PostForm.Get("client_id"), r.PostForm.Get("client_secret"), "client_secret_post", true
		}

		return r.PostForm.Get("client_id"), "", "none", true
	}
	if r.PostForm.Has("client_id") || r.PostForm.Has("client_secret") {
		return "", "", "", false
	}

	clientID, clientSecret, ok := r.BasicAuth()
	if !ok {
		return "", "", "", false
	}
	clientID, err := url.QueryUnescape(clientID)
	if err != nil {
		return "", "", "", false
	}
	clientSecret, err = url.QueryUnescape(clientSecret)
	if err != nil {
		return "", "", "", false
	}

	return clientID, clientSecret, "client_secret_basic", true
}

func readOAuthForm(c *echo.Context) bool {
	r := c.Request()
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		return false
	}

	r.Body = http.MaxBytesReader(c.Response(), r.Body, oauthMaxBody)
	err = r.ParseForm()
	if err != nil {
		return false
	}

	for _, values := range r.PostForm {
		if len(values) != 1 {
			return false
		}
	}

	return true
}

func oauthNoCache(c *echo.Context) {
	header := c.Response().Header()
	header.Set("Cache-Control", "no-store")
	header.Set("Pragma", "no-cache")
}

type oauthErrorResponse struct {
	Status int    `json:"-"`
	Error  string `json:"error"`
}

func (reply oauthErrorResponse) write(c *echo.Context) error {
	return (oauthJSONResponse{
		Status: reply.Status,
		Body:   reply,
	}).write(c)
}

type oauthJSONResponse struct {
	Status int
	Body   any
}

func (reply oauthJSONResponse) write(c *echo.Context) error {
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")

	err := c.JSON(reply.Status, reply.Body)
	if err != nil {
		return fmt.Errorf("OAuth HTTP response: write JSON body: %w", err)
	}

	return nil
}

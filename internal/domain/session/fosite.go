package session

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ory/fosite"
	"github.com/ory/fosite/compose"
	"github.com/ory/fosite/handler/oauth2"
	"github.com/ory/fosite/storage"
)

func (client OAuthClient) newProvider() (fosite.OAuth2Provider, *storage.MemoryStore) {
	store := storage.NewMemoryStore()
	fositeClient := &fosite.DefaultClient{
		ID:            client.ClientID,
		RedirectURIs:  client.RedirectURIs,
		GrantTypes:    []string{"authorization_code", "refresh_token"},
		ResponseTypes: []string{"code"},
		Scopes:        []string{diaryScope, offlineScope},
		Public:        client.TokenEndpointAuthMethod == "none",
	}
	store.Clients[client.ClientID] = fositeClient

	config := &fosite.Config{
		AccessTokenLifespan:   accessLifetime,
		RefreshTokenLifespan:  refreshLifetime,
		AuthorizeCodeLifespan: codeLifetime,
		EnforcePKCE:           true,
		RefreshTokenScopes:    []string{offlineScope},
		ClientAuthenticationStrategy: func(context.Context, *http.Request, url.Values) (fosite.Client, error) {
			// ExchangeToken authenticates the HTTP client before opening its database transaction.
			return fositeClient, nil
		},
	}

	provider := compose.Compose(config, store, opaqueOAuthStrategy{},
		compose.OAuth2AuthorizeExplicitFactory,
		compose.OAuth2RefreshTokenGrantFactory,
		compose.OAuth2PKCEFactory,
	)

	return provider, store
}

func (auth PendingAuthorization) request(ctx context.Context, provider fosite.OAuth2Provider) (fosite.AuthorizeRequester, error) {
	query := url.Values{
		"client_id":             {auth.ClientID},
		"response_type":         {"code"},
		"redirect_uri":          {auth.RedirectURI},
		"code_challenge":        {auth.CodeChallenge},
		"code_challenge_method": {"S256"},
		"scope":                 {auth.Scope},
		"state":                 {auth.State},
	}
	request := &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{RawQuery: query.Encode()},
	}
	authorization, err := provider.NewAuthorizeRequest(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("OAuth provider: validate OAuth authorization with Fosite: %w", fositeError(err))
	}

	return authorization, nil
}

type issueAuthorizationCodeRequest struct {
	Authorization PendingAuthorization
	GrantID       string
	SessionID     uuid.UUID
}

func (client OAuthClient) issueAuthorizationCode(ctx context.Context, request issueAuthorizationCodeRequest) (string, time.Time, error) {
	provider, _ := client.newProvider()
	authorization, err := request.Authorization.request(ctx, provider)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("OAuth provider: prepare Fosite authorization for consent: %w", err)
	}

	authorization.SetID(request.GrantID)
	for _, scope := range authorization.GetRequestedScopes() {
		authorization.GrantScope(scope)
	}

	oauthSession := &fosite.DefaultSession{Subject: request.SessionID.String()}
	response, err := provider.NewAuthorizeResponse(ctx, authorization, oauthSession)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("OAuth provider: issue OAuth code with Fosite: %w", fositeError(err))
	}

	return response.GetCode(), oauthSession.GetExpiresAt(fosite.AuthorizeCode), nil
}

type exchangeCredentialRequest struct {
	Input      ExchangeTokenRequest
	Credential OAuthCredential
}

func (client OAuthClient) exchangeCredential(ctx context.Context, request exchangeCredentialRequest) (ExchangeTokenResponse, TokenPair, error) {
	provider, store := client.newProvider()
	params := url.Values{
		"client_id":     {client.ClientID},
		"grant_type":    {request.Input.GrantType},
		"redirect_uri":  {request.Input.RedirectURI},
		"code":          {request.Input.Code},
		"code_verifier": {request.Input.CodeVerifier},
		"refresh_token": {request.Input.RefreshToken},
		"scope":         {request.Input.Scope},
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "/token", strings.NewReader(params.Encode()))
	if err != nil {
		return ExchangeTokenResponse{}, TokenPair{}, fmt.Errorf("OAuth provider: build request for Fosite token exchange: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	err = request.Credential.loadCredential(ctx, loadCredentialRequest{
		Store:    store,
		ClientID: client.ClientID,
		Input:    request.Input,
	})
	if err != nil {
		return ExchangeTokenResponse{}, TokenPair{}, fmt.Errorf("OAuth provider: load PostgreSQL credential into Fosite token exchange: %w", err)
	}

	oauthSession := &fosite.DefaultSession{}
	oauthSession.SetExpiresAt(fosite.AuthorizeCode, request.Credential.ExpiresAt)
	accessRequest, err := provider.NewAccessRequest(ctx, httpRequest, oauthSession)
	if err != nil {
		return ExchangeTokenResponse{}, TokenPair{}, fmt.Errorf("OAuth provider: validate OAuth token exchange with Fosite: %w", fositeError(err))
	}

	response, err := provider.NewAccessResponse(ctx, accessRequest)
	if err != nil {
		return ExchangeTokenResponse{}, TokenPair{}, fmt.Errorf("OAuth provider: issue OAuth tokens with Fosite: %w", fositeError(err))
	}

	refreshToken, _ := response.GetExtra("refresh_token").(string)
	expiresIn, _ := response.GetExtra("expires_in").(int64)
	scope, _ := response.GetExtra("scope").(string)
	result := ExchangeTokenResponse{
		AccessToken:  response.GetAccessToken(),
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int(expiresIn),
		Scope:        scope,
	}
	pair := TokenPair{
		AccessHash:   tokenHash(result.AccessToken),
		AccessExpiry: accessRequest.GetSession().GetExpiresAt(fosite.AccessToken),
	}
	if refreshToken != "" {
		refreshHash := tokenHash(refreshToken)
		pair.RefreshHash = &refreshHash
		pair.RefreshExpiry = accessRequest.GetSession().GetExpiresAt(fosite.RefreshToken)
	}

	return result, pair, nil
}

// Fosite's store is local to this exchange. PostgreSQL holds the single-use
// credential in an uncommitted transaction until Fosite issues its replacement.
type loadCredentialRequest struct {
	Store    *storage.MemoryStore
	ClientID string
	Input    ExchangeTokenRequest
}

func (credential OAuthCredential) loadCredential(ctx context.Context, request loadCredentialRequest) error {
	savedRequest := fosite.NewRequest()
	savedRequest.SetID(credential.GrantID)
	savedRequest.Client = request.Store.Clients[request.ClientID]
	savedRequest.Session = &fosite.DefaultSession{Subject: credential.SessionID.String()}
	savedRequest.SetRequestedScopes(strings.Fields(credential.Scope))
	for _, scope := range savedRequest.GetRequestedScopes() {
		savedRequest.GrantScope(scope)
	}

	if request.Input.GrantType == "refresh_token" {
		savedRequest.Session.SetExpiresAt(fosite.RefreshToken, credential.ExpiresAt)
		err := request.Store.CreateRefreshTokenSession(ctx, opaqueSignature(request.Input.RefreshToken), "", savedRequest)
		if err != nil {
			return fmt.Errorf("OAuth provider: load refresh token into Fosite: %w", err)
		}

		return nil
	}

	savedRequest.Session.SetExpiresAt(fosite.AuthorizeCode, credential.ExpiresAt)
	savedRequest.Form = url.Values{
		"redirect_uri":          {credential.RedirectURI},
		"code_challenge":        {credential.CodeChallenge},
		"code_challenge_method": {"S256"},
	}
	signature := opaqueSignature(request.Input.Code)
	err := request.Store.CreateAuthorizeCodeSession(ctx, signature, savedRequest)
	if err != nil {
		return fmt.Errorf("OAuth provider: load authorization code into Fosite: %w", err)
	}

	err = request.Store.CreatePKCERequestSession(ctx, signature, savedRequest)
	if err != nil {
		return fmt.Errorf("OAuth provider: load S256 challenge into Fosite: %w", err)
	}

	return nil
}

func fositeError(err error) error {
	switch {
	case errors.Is(err, fosite.ErrInvalidClient):
		return ErrInvalidClient
	case errors.Is(err, fosite.ErrInvalidGrant):
		return ErrInvalidGrant
	case errors.Is(err, fosite.ErrUnsupportedGrantType):
		return ErrUnsupportedGrantType
	case errors.Is(err, fosite.ErrInvalidRequest), errors.Is(err, fosite.ErrInvalidState),
		errors.Is(err, fosite.ErrInvalidScope), errors.Is(err, fosite.ErrScopeNotGranted):
		return ErrInvalidRequest
	default:
		return fmt.Errorf("OAuth provider: process OAuth protocol: %w", err)
	}
}

// The strategy preserves opaque random credentials already in PostgreSQL.
// The persisted hash and scoped record are the credential's authenticity check.
type opaqueOAuthStrategy struct{}

var _ oauth2.CoreStrategy = opaqueOAuthStrategy{}

func opaqueSignature(token string) string {
	hash := tokenHash(token)
	return hex.EncodeToString(hash[:])
}

func (strategy opaqueOAuthStrategy) generate() (string, string, error) {
	token := newOpaqueToken()

	return token, opaqueSignature(token), nil
}

type tokenValidation struct {
	Requester fosite.Requester
	Token     string
	Type      fosite.TokenType
}

func (strategy opaqueOAuthStrategy) validate(input tokenValidation) error {
	if !isOpaqueToken(input.Token) {
		return fosite.ErrInvalidTokenFormat
	}
	if !time.Now().Before(input.Requester.GetSession().GetExpiresAt(input.Type)) {
		return fosite.ErrTokenExpired
	}

	return nil
}

func (strategy opaqueOAuthStrategy) AccessTokenSignature(_ context.Context, token string) string {
	return opaqueSignature(token)
}

func (strategy opaqueOAuthStrategy) GenerateAccessToken(context.Context, fosite.Requester) (string, string, error) {
	return strategy.generate()
}

func (strategy opaqueOAuthStrategy) ValidateAccessToken(_ context.Context, request fosite.Requester, token string) error {
	err := strategy.validate(tokenValidation{
		Requester: request,
		Token:     token,
		Type:      fosite.AccessToken,
	})
	if err != nil {
		return fmt.Errorf("OAuth provider: validate opaque OAuth access token: %w", err)
	}

	return nil
}

func (strategy opaqueOAuthStrategy) RefreshTokenSignature(_ context.Context, token string) string {
	return opaqueSignature(token)
}

func (strategy opaqueOAuthStrategy) GenerateRefreshToken(context.Context, fosite.Requester) (string, string, error) {
	return strategy.generate()
}

func (strategy opaqueOAuthStrategy) ValidateRefreshToken(_ context.Context, request fosite.Requester, token string) error {
	err := strategy.validate(tokenValidation{
		Requester: request,
		Token:     token,
		Type:      fosite.RefreshToken,
	})
	if err != nil {
		return fmt.Errorf("OAuth provider: validate opaque OAuth refresh token: %w", err)
	}

	return nil
}

func (strategy opaqueOAuthStrategy) AuthorizeCodeSignature(_ context.Context, token string) string {
	return opaqueSignature(token)
}

func (strategy opaqueOAuthStrategy) GenerateAuthorizeCode(context.Context, fosite.Requester) (string, string, error) {
	return strategy.generate()
}

func (strategy opaqueOAuthStrategy) ValidateAuthorizeCode(_ context.Context, request fosite.Requester, token string) error {
	err := strategy.validate(tokenValidation{
		Requester: request,
		Token:     token,
		Type:      fosite.AuthorizeCode,
	})
	if err != nil {
		return fmt.Errorf("OAuth provider: validate opaque OAuth authorization code: %w", err)
	}

	return nil
}

package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"fatsecret-mcp/internal/utils/fatsecretcookie"
)

const (
	diaryScope           = "fatsecret:diary"
	offlineScope         = "offline_access"
	defaultScope         = diaryScope + " " + offlineScope
	authLifetime         = 10 * time.Minute
	codeLifetime         = 2 * time.Minute
	accessLifetime       = time.Hour
	refreshLifetime      = 30 * 24 * time.Hour
	cookieUpdateLifetime = 10 * time.Minute
)

var (
	ErrInvalidClient            = errors.New("invalid OAuth client")
	ErrInvalidGrant             = errors.New("invalid or expired OAuth grant")
	ErrInvalidRequest           = errors.New("invalid OAuth request")
	ErrUnsupportedGrantType     = errors.New("unsupported OAuth grant type")
	ErrInvalidRedirectURI       = errors.New("invalid OAuth redirect URI")
	ErrInvalidCookie            = errors.New("invalid or expired FatSecret cookie")
	ErrInvalidCookieUpdateToken = errors.New("invalid or expired cookie update token")
	ErrCookieUnavailable        = errors.New("FatSecret session cookie is unavailable")
	ErrCookieExpired            = errors.New("FatSecret session cookie expired")
)

type CookieValidator interface {
	ValidateSession(context.Context, fatsecretcookie.Auth) error
}

type Usecase struct {
	sessionRepo     repository
	writeLockRepo   writeLockRepository
	cookieValidator CookieValidator
	resource        string
}

func NewUsecase(
	sessionRepo repository,
	writeLockRepo writeLockRepository,
	cookieValidator CookieValidator,
	resource string,
) *Usecase {
	return &Usecase{
		sessionRepo:     sessionRepo,
		writeLockRepo:   writeLockRepo,
		cookieValidator: cookieValidator,
		resource:        resource,
	}
}

func (u *Usecase) GetSession(ctx context.Context, sessionID uuid.UUID) (Session, error) {
	session, err := u.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return Session{}, fmt.Errorf("session usecase: read FatSecret session %s: %w", sessionID, err)
	}

	if session.AuthCookie == "" {
		return Session{}, ErrCookieUnavailable
	}

	return session, nil
}

func (u *Usecase) AcquireWriteLock(ctx context.Context, sessionID uuid.UUID) (func(), error) {
	unlock, err := u.writeLockRepo.AcquireWriteLock(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("session usecase: acquire FatSecret write lock for session %s: %w", sessionID, err)
	}

	return unlock, nil
}

type RegisterClientRequest struct {
	RedirectURIs            []string
	TokenEndpointAuthMethod string
}

func (input *RegisterClientRequest) ValidateAndNormalize() error {
	if len(input.RedirectURIs) == 0 || len(input.RedirectURIs) > 5 {
		return ErrInvalidRedirectURI
	}
	for _, redirectURI := range input.RedirectURIs {
		if !isChatGPTRedirect(redirectURI) {
			return ErrInvalidRedirectURI
		}
	}

	switch input.TokenEndpointAuthMethod {
	case "", "none", "client_secret_post", "client_secret_basic":
	default:
		return ErrInvalidClient
	}

	if input.TokenEndpointAuthMethod == "" {
		input.TokenEndpointAuthMethod = "client_secret_basic"
	}

	return nil
}

type RegisterClientResponse struct {
	ClientID                string
	ClientSecret            string
	RedirectURIs            []string
	TokenEndpointAuthMethod string
}

func (u *Usecase) RegisterClient(ctx context.Context, input RegisterClientRequest) (RegisterClientResponse, error) {
	err := input.ValidateAndNormalize()
	if err != nil {
		return RegisterClientResponse{}, fmt.Errorf("session usecase: validate OAuth client registration: %w", err)
	}
	client := OAuthClient{
		ClientID:                newOpaqueToken(),
		RedirectURIs:            input.RedirectURIs,
		TokenEndpointAuthMethod: input.TokenEndpointAuthMethod,
	}
	clientSecret := ""
	if input.TokenEndpointAuthMethod != "none" {
		clientSecret = newOpaqueToken()
		hash := tokenHash(clientSecret)
		client.ClientSecretHash = hash[:]
	}

	err = u.sessionRepo.CreateOAuthClient(ctx, client)
	if err != nil {
		return RegisterClientResponse{}, fmt.Errorf("session usecase: register ChatGPT OAuth client: %w", err)
	}

	return RegisterClientResponse{
		ClientID:                client.ClientID,
		ClientSecret:            clientSecret,
		RedirectURIs:            client.RedirectURIs,
		TokenEndpointAuthMethod: client.TokenEndpointAuthMethod,
	}, nil
}

type BeginAuthorizationRequest struct {
	ClientID            string
	RedirectURI         string
	ResponseType        string
	CodeChallenge       string
	CodeChallengeMethod string
	State               string
	Resource            string
	Scope               string
}

func (input BeginAuthorizationRequest) Validate() error {
	if input.ResponseType != "code" || input.CodeChallengeMethod != "S256" ||
		!isOpaqueToken(input.CodeChallenge) || !isOpaqueToken(input.ClientID) ||
		len(input.State) > 2048 {
		return ErrInvalidRequest
	}

	return nil
}

func (u *Usecase) BeginAuthorization(ctx context.Context, input BeginAuthorizationRequest) (string, error) {
	err := input.Validate()
	if err != nil {
		return "", fmt.Errorf("session usecase: validate OAuth authorization request: %w", err)
	}
	if !u.matchesResource(input.Resource) {
		return "", ErrInvalidRequest
	}
	scope, ok := parseScope(input.Scope)
	if !ok {
		return "", ErrInvalidRequest
	}

	client, err := u.sessionRepo.GetOAuthClient(ctx, input.ClientID)
	if err != nil {
		return "", fmt.Errorf("session usecase: load client for ChatGPT OAuth authorization: %w", err)
	}
	if !slices.Contains(client.RedirectURIs, input.RedirectURI) {
		return "", ErrInvalidRedirectURI
	}

	flow := newOpaqueToken()
	authorization := PendingAuthorization{
		ClientID:      input.ClientID,
		RedirectURI:   input.RedirectURI,
		CodeChallenge: input.CodeChallenge,
		State:         input.State,
		Resource:      u.resource,
		Scope:         scope,
	}
	provider, _ := client.newProvider()
	_, err = authorization.request(ctx, provider)
	if err != nil {
		return "", fmt.Errorf("session usecase: validate ChatGPT OAuth authorization: %w", err)
	}

	err = u.sessionRepo.CreateOAuthAuthorization(ctx, CreateOAuthAuthorizationRequest{
		FlowHash:      tokenHash(flow),
		Authorization: authorization,
		ExpiresAt:     time.Now().Add(authLifetime),
	})
	if err != nil {
		return "", fmt.Errorf("session usecase: start ChatGPT OAuth authorization: %w", err)
	}

	return flow, nil
}

type CompleteAuthorizationRequest struct {
	InteractionToken string
	CookieInput      string
}

type CompleteAuthorizationResponse struct {
	Code        string
	RedirectURI string
	State       string
}

func (u *Usecase) CompleteAuthorization(ctx context.Context, request CompleteAuthorizationRequest) (CompleteAuthorizationResponse, error) {
	if !isOpaqueToken(request.InteractionToken) {
		return CompleteAuthorizationResponse{}, ErrInvalidGrant
	}

	flowHash := tokenHash(request.InteractionToken)
	pending, err := u.sessionRepo.GetPendingOAuthAuthorization(ctx, flowHash)
	if err != nil {
		return CompleteAuthorizationResponse{}, fmt.Errorf("session usecase: check pending ChatGPT OAuth authorization: %w", err)
	}

	authCookie, err := u.checkedCookie(ctx, request.CookieInput)
	if err != nil {
		return CompleteAuthorizationResponse{}, fmt.Errorf("session usecase: validate FatSecret cookie for OAuth authorization: %w", err)
	}

	client, err := u.sessionRepo.GetOAuthClient(ctx, pending.ClientID)
	if err != nil {
		return CompleteAuthorizationResponse{}, fmt.Errorf("session usecase: load client for ChatGPT OAuth consent: %w", err)
	}

	authorizedSession := Session{
		ID:         uuid.New(),
		AuthCookie: authCookie,
	}
	grantID := newOpaqueToken()
	code, expiresAt, err := client.issueAuthorizationCode(ctx, issueAuthorizationCodeRequest{
		Authorization: pending,
		GrantID:       grantID,
		SessionID:     authorizedSession.ID,
	})
	if err != nil {
		return CompleteAuthorizationResponse{}, fmt.Errorf("session usecase: generate code for ChatGPT OAuth consent: %w", err)
	}

	authorization, err := u.sessionRepo.CompleteOAuthAuthorization(ctx, CompleteOAuthAuthorizationRequest{
		Session: authorizedSession,
		Code: AuthorizationCode{
			FlowHash:  flowHash,
			CodeHash:  tokenHash(code),
			GrantID:   grantID,
			ExpiresAt: expiresAt,
		},
	})
	if err != nil {
		return CompleteAuthorizationResponse{}, fmt.Errorf("session usecase: finish ChatGPT OAuth authorization: %w", err)
	}

	return CompleteAuthorizationResponse{
		Code:        code,
		RedirectURI: authorization.RedirectURI,
		State:       authorization.State,
	}, nil
}

type ExchangeTokenRequest struct {
	GrantType    string
	ClientID     string
	ClientSecret string
	AuthMethod   string
	Code         string
	CodeVerifier string
	RedirectURI  string
	RefreshToken string
	Resource     string
	Scope        string
}

func (input ExchangeTokenRequest) effectiveAuthMethod() string {
	if input.AuthMethod != "" {
		return input.AuthMethod
	}
	if input.ClientSecret != "" {
		return "client_secret_post"
	}

	return "none"
}

func (input ExchangeTokenRequest) parseExchange(resource string) (TokenExchange, error) {
	exchange := TokenExchange{
		ClientID: input.ClientID,
		Resource: resource,
	}
	switch input.GrantType {
	case "authorization_code":
		if !isOpaqueToken(input.Code) {
			return TokenExchange{}, ErrInvalidGrant
		}
		exchange.IDHash = tokenHash(input.Code)
	case "refresh_token":
		if !isOpaqueToken(input.RefreshToken) {
			return TokenExchange{}, ErrInvalidGrant
		}
		exchange.IDHash = tokenHash(input.RefreshToken)
		exchange.IsRefresh = true
	default:
		return TokenExchange{}, ErrUnsupportedGrantType
	}
	if input.Scope != "" {
		scope, ok := parseScope(input.Scope)
		if !ok {
			return TokenExchange{}, ErrInvalidRequest
		}
		exchange.Scope = scope
	}

	return exchange, nil
}

type ExchangeTokenResponse struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresIn    int
	Scope        string
}

func (u *Usecase) ExchangeToken(ctx context.Context, input ExchangeTokenRequest) (ExchangeTokenResponse, error) {
	if !isOpaqueToken(input.ClientID) {
		return ExchangeTokenResponse{}, ErrInvalidClient
	}
	if !u.matchesResource(input.Resource) {
		return ExchangeTokenResponse{}, ErrInvalidRequest
	}

	client, err := u.sessionRepo.GetOAuthClient(ctx, input.ClientID)
	if err != nil {
		return ExchangeTokenResponse{}, fmt.Errorf("session usecase: load OAuth client for token exchange: %w", err)
	}
	if !client.authenticates(input) {
		return ExchangeTokenResponse{}, ErrInvalidClient
	}

	exchange, err := input.parseExchange(u.resource)
	if err != nil {
		return ExchangeTokenResponse{}, fmt.Errorf("session usecase: parse OAuth token exchange: %w", err)
	}

	var result ExchangeTokenResponse
	err = u.sessionRepo.ExchangeOAuthToken(ctx, ExchangeOAuthTokenRequest{
		Exchange: exchange,
		IssueTokens: func(credential OAuthCredential) (TokenPair, error) {
			tokenResult, tokenPair, exchangeErr := client.exchangeCredential(ctx, exchangeCredentialRequest{
				Input:      input,
				Credential: credential,
			})
			if exchangeErr != nil {
				return TokenPair{}, fmt.Errorf("session usecase: process Fosite exchange for the selected OAuth credential: %w", exchangeErr)
			}
			result = tokenResult

			return tokenPair, nil
		},
	})
	if err != nil {
		return ExchangeTokenResponse{}, fmt.Errorf("session usecase: exchange ChatGPT OAuth token: %w", err)
	}

	return result, nil
}

func (u *Usecase) AuthenticateAccessToken(ctx context.Context, token string) (uuid.UUID, error) {
	if !isOpaqueToken(token) {
		return uuid.Nil, nil
	}

	sessionID, err := u.sessionRepo.GetSessionIDForAccessToken(ctx, GetSessionIDForAccessTokenRequest{
		AccessHash: tokenHash(token),
		Resource:   u.resource,
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("session usecase: resolve FatSecret session for OAuth access token: %w", err)
	}

	return sessionID, nil
}

func (u *Usecase) CreateCookieUpdateToken(ctx context.Context, sessionID uuid.UUID) (string, error) {
	token := newOpaqueToken()
	err := u.sessionRepo.CreateCookieUpdateToken(ctx, CookieUpdateToken{
		Hash:      tokenHash(token),
		SessionID: sessionID,
		ExpiresAt: time.Now().Add(cookieUpdateLifetime),
	})
	if err != nil {
		return "", fmt.Errorf("session usecase: create FatSecret cookie refresh link: %w", err)
	}

	return token, nil
}

func (u *Usecase) CheckCookieUpdateToken(ctx context.Context, updateToken string) (bool, error) {
	if !isOpaqueToken(updateToken) {
		return false, nil
	}

	pending, err := u.sessionRepo.HasCookieUpdateToken(ctx, tokenHash(updateToken))
	if err != nil {
		return false, fmt.Errorf("session usecase: check FatSecret cookie refresh link: %w", err)
	}

	return pending, nil
}

type UpdateCookieRequest struct {
	UpdateToken  string
	CookieInput  string
	RemoveCookie bool
}

func (u *Usecase) UpdateCookie(ctx context.Context, request UpdateCookieRequest) error {
	pending, err := u.CheckCookieUpdateToken(ctx, request.UpdateToken)
	if err != nil {
		return fmt.Errorf("session usecase: check link before updating FatSecret cookie: %w", err)
	}
	if !pending {
		return ErrInvalidCookieUpdateToken
	}

	var authCookie fatsecretcookie.Auth
	if !request.RemoveCookie {
		authCookie, err = u.checkedCookie(ctx, request.CookieInput)
		if err != nil {
			return fmt.Errorf("session usecase: validate replacement FatSecret cookie: %w", err)
		}
	}

	err = u.sessionRepo.ConsumeCookieUpdateToken(ctx, ConsumeCookieUpdateTokenRequest{
		Hash:       tokenHash(request.UpdateToken),
		AuthCookie: authCookie,
	})
	if err != nil {
		return fmt.Errorf("session usecase: update FatSecret cookie for session: %w", err)
	}

	return nil
}

func (u *Usecase) checkedCookie(ctx context.Context, input string) (fatsecretcookie.Auth, error) {
	cookie, err := fatsecretcookie.Parse(input)
	if err != nil {
		return "", ErrInvalidCookie
	}

	if u.cookieValidator == nil {
		return "", errors.New("FatSecret cookie validator is unavailable")
	}

	err = u.cookieValidator.ValidateSession(ctx, cookie)
	if errors.Is(err, fatsecretcookie.ErrRejected) {
		return "", ErrInvalidCookie
	}

	if err != nil {
		return "", fmt.Errorf("session usecase: check authenticated FatSecret diary: %w", err)
	}

	return cookie, nil
}

func (u *Usecase) matchesResource(resource string) bool {
	return resource == "" || resource == u.resource
}

func (client OAuthClient) authenticates(input ExchangeTokenRequest) bool {
	if input.effectiveAuthMethod() != client.TokenEndpointAuthMethod {
		return false
	}
	if client.TokenEndpointAuthMethod == "none" {
		return input.ClientSecret == ""
	}
	if !isOpaqueToken(input.ClientSecret) {
		return false
	}

	hash := tokenHash(input.ClientSecret)
	return subtle.ConstantTimeCompare(client.ClientSecretHash, hash[:]) == 1
}

func isChatGPTRedirect(raw string) bool {
	if len(raw) > 2048 {
		return false
	}
	uri, err := url.Parse(raw)
	if err != nil || uri.Scheme != "https" || uri.Host != "chatgpt.com" || uri.User != nil ||
		uri.RawQuery != "" || uri.ForceQuery || uri.Fragment != "" || uri.RawPath != "" || uri.String() != raw {
		return false
	}
	if uri.Path == "/connector_platform_oauth_redirect" {
		return true
	}
	id, ok := strings.CutPrefix(uri.Path, "/connector/oauth/")
	return ok && id != "" && validURLToken(id)
}

func parseScope(scope string) (string, bool) {
	if scope == "" {
		return defaultScope, true
	}
	var diary, offline bool
	for _, part := range strings.Fields(scope) {
		switch part {
		case diaryScope:
			diary = true
		case offlineScope:
			offline = true
		default:
			return "", false
		}
	}
	if !diary {
		return "", false
	}
	if offline {
		return defaultScope, true
	}
	return diaryScope, true
}

func validURLToken(value string) bool {
	for _, ch := range value {
		if (ch < 'A' || ch > 'Z') && (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') &&
			ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

func isOpaqueToken(value string) bool {
	return len(value) == 43 && validURLToken(value)
}

func newOpaqueToken() string {
	bytes := make([]byte, 32)
	rand.Read(bytes)
	return base64.RawURLEncoding.EncodeToString(bytes)
}

func tokenHash(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

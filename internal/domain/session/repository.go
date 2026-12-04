package session

import (
	"context"
	"time"

	"github.com/google/uuid"

	"fatsecret-mcp/internal/utils/fatsecretcookie"
)

//go:generate go tool mockgen -source=repository.go -destination=repository_mock_test.go -package=session -mock_names=repository=MockRepository,writeLockRepository=MockWriteLockRepository

type writeLockRepository interface {
	AcquireWriteLock(context.Context, uuid.UUID) (func(), error)
}

type ConsumeCookieUpdateTokenRequest struct {
	Hash       [32]byte
	AuthCookie fatsecretcookie.Auth
}

type CreateOAuthAuthorizationRequest struct {
	FlowHash      [32]byte
	Authorization PendingAuthorization
	ExpiresAt     time.Time
}

type CompleteOAuthAuthorizationRequest struct {
	Session Session
	Code    AuthorizationCode
}

type ExchangeOAuthTokenRequest struct {
	Exchange    TokenExchange
	IssueTokens func(OAuthCredential) (TokenPair, error)
}

type GetSessionIDForAccessTokenRequest struct {
	AccessHash [32]byte
	Resource   string
}

type repository interface {
	GetSession(context.Context, uuid.UUID) (Session, error)

	CreateCookieUpdateToken(context.Context, CookieUpdateToken) error
	HasCookieUpdateToken(context.Context, [32]byte) (bool, error)
	ConsumeCookieUpdateToken(context.Context, ConsumeCookieUpdateTokenRequest) error

	CreateOAuthClient(context.Context, OAuthClient) error
	GetOAuthClient(context.Context, string) (OAuthClient, error)

	CreateOAuthAuthorization(context.Context, CreateOAuthAuthorizationRequest) error
	GetPendingOAuthAuthorization(context.Context, [32]byte) (PendingAuthorization, error)
	CompleteOAuthAuthorization(context.Context, CompleteOAuthAuthorizationRequest) (PendingAuthorization, error)

	ExchangeOAuthToken(context.Context, ExchangeOAuthTokenRequest) error
	GetSessionIDForAccessToken(context.Context, GetSessionIDForAccessTokenRequest) (uuid.UUID, error)
}

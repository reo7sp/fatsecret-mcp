package session

import (
	"time"

	"github.com/google/uuid"

	"fatsecret-mcp/internal/utils/fatsecretcookie"
)

type Session struct {
	ID         uuid.UUID
	AuthCookie fatsecretcookie.Auth
}

type CookieUpdateToken struct {
	Hash      [32]byte
	SessionID uuid.UUID
	ExpiresAt time.Time
}

type AuthorizationCode struct {
	FlowHash  [32]byte
	CodeHash  [32]byte
	GrantID   string
	ExpiresAt time.Time
}

type OAuthClient struct {
	ClientID                string
	ClientSecretHash        []byte
	RedirectURIs            []string
	TokenEndpointAuthMethod string
}

type RegisterClientResponse struct {
	ClientID                string
	ClientSecret            string
	RedirectURIs            []string
	TokenEndpointAuthMethod string
}

type PendingAuthorization struct {
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	State         string
	Resource      string
	Scope         string
}

type CompleteAuthorizationResponse struct {
	Code        string
	RedirectURI string
	State       string
}

type ExchangeTokenResponse struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresIn    int
	Scope        string
}

type TokenExchange struct {
	IDHash    [32]byte
	ClientID  string
	Resource  string
	IsRefresh bool
	Scope     string
}

type OAuthCredential struct {
	SessionID     uuid.UUID
	GrantID       string
	Scope         string
	CodeChallenge string
	RedirectURI   string
	ExpiresAt     time.Time
}

type TokenPair struct {
	AccessHash    [32]byte
	RefreshHash   *[32]byte
	AccessExpiry  time.Time
	RefreshExpiry time.Time
}

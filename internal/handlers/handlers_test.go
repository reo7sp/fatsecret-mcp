package handlers

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"fatsecret-mcp/internal/domain/session"
)

const testDiaryCookieHeader = "Cookie: ASP.NET_SessionId=test-session; .FSASPXAUTH=valid-test-cookie; locale=en"

const testIssuer = "https://fatsecret-mcp.example.com"

var authenticatedSessionID = uuid.MustParse("9dd4686a-b666-45df-affa-3439e79c81ed")

type testSessionUsecase struct {
	sessionUsecase
}

func (testSessionUsecase) AuthenticateAccessToken(context.Context, string) (uuid.UUID, error) {
	return authenticatedSessionID, nil
}

func (testSessionUsecase) GetSession(_ context.Context, id uuid.UUID) (session.Session, error) {
	return session.Session{ID: id, AuthCookie: "fake-auth-ticket"}, nil
}

func (testSessionUsecase) AcquireWriteLock(context.Context, uuid.UUID) (func(), error) {
	return func() {}, nil
}

type oauthSessionUsecase struct {
	testSessionUsecase
	usedRefreshLink bool
	removedCookie   bool
}

func (u *oauthSessionUsecase) AuthenticateAccessToken(_ context.Context, token string) (uuid.UUID, error) {
	if token != strings.Repeat("x", 43) {
		return uuid.Nil, nil
	}

	return authenticatedSessionID, nil
}

func (u *oauthSessionUsecase) RegisterClient(_ context.Context, input session.RegisterClientRequest) (session.RegisterClientResponse, error) {
	return session.RegisterClientResponse{
		ClientID:                "test-client",
		RedirectURIs:            input.RedirectURIs,
		TokenEndpointAuthMethod: input.TokenEndpointAuthMethod,
	}, nil
}

func (u *oauthSessionUsecase) BeginAuthorization(_ context.Context, input session.BeginAuthorizationRequest) (string, error) {
	if input.ClientID != "client" || input.Resource != testIssuer+"/mcp" {
		return "", session.ErrInvalidRequest
	}

	return "test-interaction", nil
}

func (u *oauthSessionUsecase) CompleteAuthorization(_ context.Context, request session.CompleteAuthorizationRequest) (session.CompleteAuthorizationResponse, error) {
	if request.InteractionToken != "test-interaction" || request.CookieInput != testDiaryCookieHeader {
		return session.CompleteAuthorizationResponse{}, session.ErrInvalidCookie
	}

	return session.CompleteAuthorizationResponse{
		Code:        "test-code",
		RedirectURI: "https://chatgpt.com/connector_platform_oauth_redirect",
		State:       "test&state",
	}, nil
}

func (u *oauthSessionUsecase) CreateCookieUpdateToken(context.Context, uuid.UUID) (string, error) {
	return "test-refresh-link", nil
}

func (u *oauthSessionUsecase) CheckCookieUpdateToken(_ context.Context, refreshToken string) (bool, error) {
	return refreshToken == "test-refresh-link" && !u.usedRefreshLink, nil
}

func (u *oauthSessionUsecase) UpdateCookie(_ context.Context, request session.UpdateCookieRequest) error {
	if request.UpdateToken != "test-refresh-link" || u.usedRefreshLink {
		return session.ErrInvalidCookieUpdateToken
	}
	if !request.RemoveCookie && request.CookieInput != testDiaryCookieHeader {
		return session.ErrInvalidCookie
	}

	u.usedRefreshLink = true
	u.removedCookie = request.RemoveCookie

	return nil
}

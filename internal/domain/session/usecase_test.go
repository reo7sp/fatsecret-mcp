package session

import (
	"context"
	"strings"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/utils/fatsecretcookie"
)

func TestRegisterClientRejectsForeignAndLookalikeRedirects(t *testing.T) {
	sessionUsecase := NewUsecase(nil, nil, nil, "https://example.net/mcp")

	for _, redirectURI := range []string{
		"http://chatgpt.com/connector_platform_oauth_redirect",
		"https://chatgpt.com.example.net/connector_platform_oauth_redirect",
		"https://chatgpt.com/unrelated",
		"https://chatgpt.com/connector_platform_oauth_redirect?next=https://example.net",
	} {
		t.Run(redirectURI, func(t *testing.T) {
			_, err := sessionUsecase.RegisterClient(context.Background(), RegisterClientRequest{
				RedirectURIs: []string{redirectURI},
			})
			require.ErrorIs(t, err, ErrInvalidRedirectURI)
		})
	}
}

func TestRegisterClientRejectsInvalidMetadataBeforeSavingClient(t *testing.T) {
	const redirect = "https://chatgpt.com/connector_platform_oauth_redirect"
	sessionUsecase := NewUsecase(nil, nil, nil, "https://example.test/mcp")
	for _, tc := range []struct {
		name    string
		request RegisterClientRequest
		want    error
	}{
		{"missing redirect", RegisterClientRequest{}, ErrInvalidRedirectURI},
		{"too many redirects", RegisterClientRequest{RedirectURIs: []string{redirect, redirect, redirect, redirect, redirect, redirect}}, ErrInvalidRedirectURI},
		{"mixed redirects", RegisterClientRequest{RedirectURIs: []string{redirect, "https://other.example/callback"}}, ErrInvalidRedirectURI},
		{"unknown method", RegisterClientRequest{RedirectURIs: []string{redirect}, TokenEndpointAuthMethod: "other"}, ErrInvalidClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sessionUsecase.RegisterClient(t.Context(), tc.request)
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, client)
		})
	}
}

func TestExplicitOAuthScopeRequiresDiaryPermission(t *testing.T) {
	for _, scope := range []string{"offline_access", "   ", "unknown", "fatsecret:diary unknown"} {
		t.Run(scope, func(t *testing.T) {
			input := BeginAuthorizationRequest{
				ClientID:            newOpaqueToken(),
				ResponseType:        "code",
				CodeChallenge:       newOpaqueToken(),
				CodeChallengeMethod: "S256",
				Scope:               scope,
			}
			flow, err := NewUsecase(nil, nil, nil, "").BeginAuthorization(t.Context(), input)
			require.ErrorIs(t, err, ErrInvalidRequest)
			require.Empty(t, flow)
		})
	}
}

func TestSessionStoreOutageNeverGrantsAccessOrUpdatesCookie(t *testing.T) {
	const resource = "https://example.test/mcp"
	accessToken := newOpaqueToken()
	updateToken := newOpaqueToken()
	sessionRepo := NewMockRepository(gomock.NewController(t))
	gomock.InOrder(
		sessionRepo.EXPECT().GetSessionIDForAccessToken(gomock.Any(), GetSessionIDForAccessTokenRequest{
			AccessHash: tokenHash(accessToken),
			Resource:   resource,
		}).Return(uuid.Nil, context.DeadlineExceeded),
		sessionRepo.EXPECT().HasCookieUpdateToken(gomock.Any(), tokenHash(updateToken)).Return(false, context.DeadlineExceeded),
	)

	sessionUsecase := NewUsecase(sessionRepo, nil, nil, resource)
	id, err := sessionUsecase.AuthenticateAccessToken(t.Context(), accessToken)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, uuid.Nil, id)

	err = sessionUsecase.UpdateCookie(t.Context(), UpdateCookieRequest{
		UpdateToken: updateToken,
		CookieInput: ".FSASPXAUTH=test-ticket",
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, ErrInvalidCookie)
}

func TestMalformedCredentialsAreRejectedBeforeAccessingStorage(t *testing.T) {
	sessionRepo := NewMockRepository(gomock.NewController(t))
	sessionUsecase := NewUsecase(sessionRepo, nil, nil, "https://example.test/mcp")
	for _, token := range []string{"", uuid.NewString(), strings.Repeat("a", 42), strings.Repeat("a", 42) + "!"} {
		id, err := sessionUsecase.AuthenticateAccessToken(t.Context(), token)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, id)

		pending, err := sessionUsecase.CheckCookieUpdateToken(t.Context(), token)
		require.NoError(t, err)
		require.False(t, pending)
		err = sessionUsecase.UpdateCookie(t.Context(), UpdateCookieRequest{UpdateToken: token, CookieInput: "fixture"})
		require.ErrorIs(t, err, ErrInvalidCookieUpdateToken)

		consent, err := sessionUsecase.CompleteAuthorization(t.Context(), CompleteAuthorizationRequest{InteractionToken: token, CookieInput: "fixture"})
		require.ErrorIs(t, err, ErrInvalidGrant)
		require.Zero(t, consent)
	}
}

type stubCookieValidator struct {
	err error
}

func (v stubCookieValidator) ValidateSession(context.Context, fatsecretcookie.Auth) error {
	return v.err
}

func TestCookieValidationDistinguishesRejectionFromOutage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  error
	}{
		{"rejected", fatsecretcookie.ErrRejected, ErrInvalidCookie},
		{"timeout", context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionUsecase := NewUsecase(nil, nil, stubCookieValidator{err: tc.cause}, "")
			_, err := sessionUsecase.checkedCookie(t.Context(), "test-ticket")
			require.ErrorIs(t, err, tc.want)
			if tc.cause == context.DeadlineExceeded {
				require.NotErrorIs(t, err, ErrInvalidCookie)
			}
		})
	}
}

func TestAcquireWriteLockPassesSessionIDAndPreservesFailure(t *testing.T) {
	sessionID := uuid.New()
	writeLockRepo := NewMockWriteLockRepository(gomock.NewController(t))
	writeLockRepo.EXPECT().AcquireWriteLock(gomock.Any(), sessionID).Return(nil, context.DeadlineExceeded)

	sessionUsecase := NewUsecase(nil, writeLockRepo, nil, "")
	unlock, err := sessionUsecase.AcquireWriteLock(t.Context(), sessionID)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, unlock)
}

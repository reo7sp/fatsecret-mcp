package sessionpostgres_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/domain/session"
	"fatsecret-mcp/internal/domain/session/sessionpostgres"
	"fatsecret-mcp/internal/domain/session/sessionredis"
	"fatsecret-mcp/internal/utils/fatsecretcookie"
)

const (
	testOAuthResource = "https://example.test/mcp"
	testOAuthRedirect = "https://chatgpt.com/connector/oauth/test-callback"
	testCodeVerifier  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type testCookieValidator struct{}

func (testCookieValidator) ValidateSession(_ context.Context, cookie fatsecretcookie.Auth) error {
	if cookie == "invalid" {
		return fatsecretcookie.ErrRejected
	}

	return nil
}

func TestOAuthWithPostgreSQL(t *testing.T) {
	postgresRepo, db := openTestPostgres(t)
	ctx := t.Context()

	sessionUsecase := session.NewUsecase(postgresRepo, nil, testCookieValidator{}, testOAuthResource)
	client := registerTestOAuthClient(t, sessionUsecase)

	clientExpiry := func(clientID string) sql.NullTime {
		t.Helper()
		var expiry sql.NullTime
		err := db.QueryRowContext(ctx, "SELECT registration_expires_at FROM oauth_clients WHERE client_id=$1", clientID).Scan(&expiry)
		require.NoError(t, err)

		return expiry
	}
	initialExpiry := clientExpiry(client.ClientID)
	require.True(t, initialExpiry.Valid)
	require.WithinDuration(t, time.Now().Add(24*time.Hour), initialExpiry.Time, time.Minute)

	authorize := func(cookie string) session.ExchangeTokenResponse {
		t.Helper()

		flow := beginTestOAuthAuthorization(t, sessionUsecase, client.ClientID)

		_, err := sessionUsecase.CompleteAuthorization(ctx, session.CompleteAuthorizationRequest{
			InteractionToken: flow,
			CookieInput:      "invalid",
		})
		require.ErrorIs(t, err, session.ErrInvalidCookie)

		authorization, err := sessionUsecase.CompleteAuthorization(ctx, session.CompleteAuthorizationRequest{
			InteractionToken: flow,
			CookieInput:      cookie,
		})
		require.NoError(t, err)
		require.Equal(t, "browser-state", authorization.State)
		require.Equal(t, testOAuthRedirect, authorization.RedirectURI)

		_, err = sessionUsecase.CompleteAuthorization(ctx, session.CompleteAuthorizationRequest{
			InteractionToken: flow,
			CookieInput:      cookie,
		})
		require.ErrorIs(t, err, session.ErrInvalidGrant)

		request := session.ExchangeTokenRequest{
			GrantType:    "authorization_code",
			ClientID:     client.ClientID,
			ClientSecret: client.ClientSecret,
			AuthMethod:   "client_secret_post",
			Code:         authorization.Code,
			CodeVerifier: strings.Repeat("b", 43),
			RedirectURI:  testOAuthRedirect,
			Resource:     testOAuthResource,
		}
		beforeExchange := clientExpiry(client.ClientID)
		_, err = sessionUsecase.ExchangeToken(ctx, request)
		require.ErrorIs(t, err, session.ErrInvalidGrant)
		require.Equal(t, beforeExchange, clientExpiry(client.ClientID))

		request.CodeVerifier = testCodeVerifier
		token, err := sessionUsecase.ExchangeToken(ctx, request)
		require.NoError(t, err)
		require.False(t, clientExpiry(client.ClientID).Valid)
		require.NotEmpty(t, token.RefreshToken)
		require.Equal(t, "Bearer", token.TokenType)

		_, err = sessionUsecase.ExchangeToken(ctx, request)
		require.ErrorIs(t, err, session.ErrInvalidGrant)

		return token
	}

	first := authorize("Cookie: AWSALB=ignored; .FSASPXAUTH=first; ASP.NET_SessionId=ignored")
	second := authorize("second")
	firstID, err := sessionUsecase.AuthenticateAccessToken(ctx, first.AccessToken)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, firstID)
	secondID, err := sessionUsecase.AuthenticateAccessToken(ctx, second.AccessToken)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, secondID)
	require.NotEqual(t, firstID, secondID)

	requireStoredCookie(t, postgresRepo, firstID, "first")
	requireStoredCookie(t, postgresRepo, secondID, "second")

	link, err := sessionUsecase.CreateCookieUpdateToken(ctx, firstID)
	require.NoError(t, err)
	pending, err := sessionUsecase.CheckCookieUpdateToken(ctx, link)
	require.NoError(t, err)
	require.True(t, pending)

	err = sessionUsecase.UpdateCookie(ctx, session.UpdateCookieRequest{
		UpdateToken: link,
		CookieInput: "invalid",
	})
	require.ErrorIs(t, err, session.ErrInvalidCookie)
	err = sessionUsecase.UpdateCookie(ctx, session.UpdateCookieRequest{
		UpdateToken: link,
		CookieInput: ".FSASPXAUTH=renewed; AWSALBCORS=ignored",
	})
	require.NoError(t, err)
	err = sessionUsecase.UpdateCookie(ctx, session.UpdateCookieRequest{
		UpdateToken: link,
		CookieInput: "replay",
	})
	require.ErrorIs(t, err, session.ErrInvalidCookieUpdateToken)
	requireStoredCookie(t, postgresRepo, firstID, "renewed")
	requireStoredCookie(t, postgresRepo, secondID, "second")

	refresh := session.ExchangeTokenRequest{
		GrantType:    "refresh_token",
		ClientID:     client.ClientID,
		ClientSecret: client.ClientSecret,
		AuthMethod:   "client_secret_post",
		RefreshToken: first.RefreshToken,
		Resource:     testOAuthResource,
	}
	t.Run("refresh requires the registered client authentication", func(t *testing.T) {
		for _, tc := range []struct{ name, method, secret string }{
			{"absent secret", "client_secret_post", ""},
			{"other secret", "client_secret_post", strings.Repeat("x", 43)},
			{"other method", "client_secret_basic", client.ClientSecret},
			{"public method", "none", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				input := refresh
				input.AuthMethod = tc.method
				input.ClientSecret = tc.secret
				token, err := sessionUsecase.ExchangeToken(ctx, input)
				require.ErrorIs(t, err, session.ErrInvalidClient)
				require.Zero(t, token)
			})
		}
	})

	t.Run("refresh is bound to the original client and resource", func(t *testing.T) {
		otherClient, err := sessionUsecase.RegisterClient(ctx, session.RegisterClientRequest{
			RedirectURIs:            []string{testOAuthRedirect},
			TokenEndpointAuthMethod: "client_secret_post",
		})
		require.NoError(t, err)
		foreign := refresh
		foreign.ClientID, foreign.ClientSecret = otherClient.ClientID, otherClient.ClientSecret
		tokens, err := sessionUsecase.ExchangeToken(ctx, foreign)
		require.ErrorIs(t, err, session.ErrInvalidGrant)
		require.Zero(t, tokens)

		otherUsecase := session.NewUsecase(postgresRepo, nil, testCookieValidator{}, "https://other.example.test/mcp")
		id, err := otherUsecase.AuthenticateAccessToken(ctx, first.AccessToken)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, id)

		wrongResource := refresh
		wrongResource.Resource = "https://other.example.test/mcp"
		tokens, err = otherUsecase.ExchangeToken(ctx, wrongResource)
		require.ErrorIs(t, err, session.ErrInvalidGrant)
		require.Zero(t, tokens)
	})

	t.Run("access and refresh tokens have distinct roles", func(t *testing.T) {
		sessionID, err := sessionUsecase.AuthenticateAccessToken(ctx, first.RefreshToken)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, sessionID)
		input := refresh
		input.RefreshToken = first.AccessToken
		tokens, err := sessionUsecase.ExchangeToken(ctx, input)
		require.ErrorIs(t, err, session.ErrInvalidGrant)
		require.Zero(t, tokens)
	})

	type exchangeResult struct {
		token session.ExchangeTokenResponse
		err   error
	}

	startExchange := make(chan struct{})
	exchanges := make(chan exchangeResult, 2)
	for range 2 {
		go func() {
			<-startExchange
			token, err := sessionUsecase.ExchangeToken(ctx, refresh)
			exchanges <- exchangeResult{token: token, err: err}
		}()
	}
	close(startExchange)

	var rotated session.ExchangeTokenResponse
	successfulExchanges := 0
	for range 2 {
		exchange := <-exchanges
		if exchange.err != nil {
			require.ErrorIs(t, exchange.err, session.ErrInvalidGrant)
			continue
		}

		successfulExchanges++
		rotated = exchange.token
	}
	require.Equal(t, 1, successfulExchanges)
	require.NotEqual(t, first.RefreshToken, rotated.RefreshToken)

	_, err = sessionUsecase.ExchangeToken(ctx, refresh)
	require.ErrorIs(t, err, session.ErrInvalidGrant)

	rotatedID, err := sessionUsecase.AuthenticateAccessToken(ctx, rotated.AccessToken)
	require.NoError(t, err)
	require.Equal(t, firstID, rotatedID)
	requireStoredCookie(t, postgresRepo, rotatedID, "renewed")

}

func TestPublicClientGrantIsBoundToClientResourceAndConsent(t *testing.T) {
	const resource = "https://example.test/mcp"
	const redirect = "https://chatgpt.com/connector/oauth/first"
	const otherRedirect = "https://chatgpt.com/connector/oauth/second"
	db, redis := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_REDIS_URL")
	if db == "" || redis == "" {
		t.Skip("requires disposable PostgreSQL and Redis")
	}
	ctx := t.Context()
	postgresRepo, err := sessionpostgres.OpenRepository(ctx, sessionpostgres.Config{
		DatabaseURL:    db,
		SessionKey:     base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
		ConnectTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, postgresRepo.Close()) })
	require.NoError(t, postgresRepo.InitializeSchema(ctx))
	require.NoError(t, postgresRepo.Ping(ctx))

	redisRepo, err := sessionredis.OpenRepository(ctx, sessionredis.Config{
		URL:     redis,
		Timeout: 2 * time.Second,
		LockTTL: time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, redisRepo.Close()) })

	sessionUsecase := session.NewUsecase(postgresRepo, redisRepo, testCookieValidator{}, resource)
	registration := session.RegisterClientRequest{RedirectURIs: []string{redirect, otherRedirect}, TokenEndpointAuthMethod: "none"}
	client, err := sessionUsecase.RegisterClient(ctx, registration)
	require.NoError(t, err)
	require.Empty(t, client.ClientSecret)
	otherClient, err := sessionUsecase.RegisterClient(ctx, registration)
	require.NoError(t, err)

	verifier := strings.Repeat("a", 43)
	challenge := sha256.Sum256([]byte(verifier))
	auth := session.BeginAuthorizationRequest{
		ClientID:            client.ClientID,
		RedirectURI:         redirect,
		ResponseType:        "code",
		CodeChallenge:       base64.RawURLEncoding.EncodeToString(challenge[:]),
		CodeChallengeMethod: "S256",
		State:               "test-state",
		Resource:            resource,
		Scope:               "fatsecret:diary",
	}
	for _, tc := range []struct {
		name   string
		modify func(*session.BeginAuthorizationRequest)
		want   error
	}{
		{"PKCE required", func(in *session.BeginAuthorizationRequest) { in.CodeChallenge = "" }, session.ErrInvalidRequest},
		{"S256 required", func(in *session.BeginAuthorizationRequest) { in.CodeChallengeMethod = "plain" }, session.ErrInvalidRequest},
		{"unregistered callback", func(in *session.BeginAuthorizationRequest) {
			in.RedirectURI = "https://chatgpt.com/connector/oauth/unregistered"
		}, session.ErrInvalidRedirectURI},
		{"other resource", func(in *session.BeginAuthorizationRequest) { in.Resource = "https://other.example/mcp" }, session.ErrInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := auth
			tc.modify(&input)
			flow, err := sessionUsecase.BeginAuthorization(ctx, input)
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, flow)
		})
	}

	flow, err := sessionUsecase.BeginAuthorization(ctx, auth)
	require.NoError(t, err)
	consent, err := sessionUsecase.CompleteAuthorization(ctx, session.CompleteAuthorizationRequest{InteractionToken: flow, CookieInput: "test-ticket"})
	require.NoError(t, err)
	request := session.ExchangeTokenRequest{
		GrantType:    "authorization_code",
		ClientID:     client.ClientID,
		AuthMethod:   "none",
		Code:         consent.Code,
		CodeVerifier: verifier,
		RedirectURI:  redirect,
		Resource:     resource,
	}
	for _, tc := range []struct {
		name   string
		modify func(*session.ExchangeTokenRequest)
		want   error
	}{
		{"other registered client", func(in *session.ExchangeTokenRequest) { in.ClientID = otherClient.ClientID }, session.ErrInvalidGrant},
		{"other registered callback", func(in *session.ExchangeTokenRequest) { in.RedirectURI = otherRedirect }, session.ErrInvalidGrant},
		{"missing verifier", func(in *session.ExchangeTokenRequest) { in.CodeVerifier = "" }, session.ErrInvalidGrant},
		{"wider scope", func(in *session.ExchangeTokenRequest) { in.Scope = "fatsecret:diary offline_access" }, session.ErrInvalidGrant},
		{"wrong token audience", func(in *session.ExchangeTokenRequest) { in.Resource = "https://other.example/mcp" }, session.ErrInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := request
			tc.modify(&input)
			tokens, err := sessionUsecase.ExchangeToken(ctx, input)
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, tokens)
		})
	}

	// Both calls present the same valid authorization code. Only one may commit.
	type exchangeOutcome struct {
		tokens session.ExchangeTokenResponse
		err    error
	}
	start := make(chan struct{})
	outcomes := make(chan exchangeOutcome, 2)
	for range 2 {
		go func() {
			<-start
			result, err := sessionUsecase.ExchangeToken(ctx, request)
			outcomes <- exchangeOutcome{tokens: result, err: err}
		}()
	}
	close(start)

	var tokens session.ExchangeTokenResponse
	var successes int
	for range 2 {
		outcome := <-outcomes
		if outcome.err != nil {
			require.ErrorIs(t, outcome.err, session.ErrInvalidGrant)
			require.Zero(t, outcome.tokens)
			continue
		}
		successes++
		tokens = outcome.tokens
	}
	require.Equal(t, 1, successes)
	require.NotEmpty(t, tokens.AccessToken)
	require.Empty(t, tokens.RefreshToken)
	require.Equal(t, "fatsecret:diary", tokens.Scope)
	id, err := sessionUsecase.AuthenticateAccessToken(ctx, tokens.AccessToken)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, id)
	stored, err := sessionUsecase.GetSession(ctx, id)
	require.NoError(t, err)
	require.Equal(t, fatsecretcookie.Auth("test-ticket"), stored.AuthCookie)
	link, err := sessionUsecase.CreateCookieUpdateToken(ctx, id)
	require.NoError(t, err)
	for _, other := range []string{id.String(), flow, consent.Code, link} {
		otherID, err := sessionUsecase.AuthenticateAccessToken(ctx, other)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, otherID)
	}
}

func TestExpiredOAuthRegistrationIsReclaimed(t *testing.T) {
	postgresRepo, db := openTestPostgres(t)
	ctx := t.Context()
	sessionUsecase := session.NewUsecase(postgresRepo, nil, testCookieValidator{}, testOAuthResource)

	challengeHash := sha256.Sum256([]byte(testCodeVerifier))

	registration := session.RegisterClientRequest{RedirectURIs: []string{testOAuthRedirect}}
	unused, err := sessionUsecase.RegisterClient(ctx, registration)
	require.NoError(t, err)
	beginRequest := session.BeginAuthorizationRequest{
		ClientID:            unused.ClientID,
		RedirectURI:         testOAuthRedirect,
		ResponseType:        "code",
		CodeChallenge:       base64.RawURLEncoding.EncodeToString(challengeHash[:]),
		CodeChallengeMethod: "S256",
		State:               "expiry-state",
	}
	flow, err := sessionUsecase.BeginAuthorization(ctx, beginRequest)
	require.NoError(t, err)
	consent, err := sessionUsecase.CompleteAuthorization(ctx, session.CompleteAuthorizationRequest{
		InteractionToken: flow,
		CookieInput:      "expiry-ticket",
	})
	require.NoError(t, err)
	pendingFlow, err := sessionUsecase.BeginAuthorization(ctx, beginRequest)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE oauth_clients SET registration_expires_at=now() WHERE client_id=$1", unused.ClientID)
	require.NoError(t, err)

	_, err = sessionUsecase.BeginAuthorization(ctx, beginRequest)
	require.ErrorIs(t, err, session.ErrInvalidClient)
	_, err = sessionUsecase.ExchangeToken(ctx, session.ExchangeTokenRequest{
		GrantType:    "authorization_code",
		ClientID:     unused.ClientID,
		ClientSecret: unused.ClientSecret,
		AuthMethod:   "client_secret_basic",
		Code:         consent.Code,
		CodeVerifier: testCodeVerifier,
		RedirectURI:  testOAuthRedirect,
	})
	require.ErrorIs(t, err, session.ErrInvalidClient)
	_, err = sessionUsecase.CompleteAuthorization(ctx, session.CompleteAuthorizationRequest{
		InteractionToken: pendingFlow,
		CookieInput:      "expiry-ticket",
	})
	require.ErrorIs(t, err, session.ErrInvalidGrant)
	_, err = sessionUsecase.RegisterClient(ctx, registration)
	require.NoError(t, err)
	var exists bool
	err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM oauth_clients WHERE client_id=$1)", unused.ClientID).Scan(&exists)
	require.NoError(t, err)
	require.False(t, exists)
}

func TestExpiredCredentialsAreRejected(t *testing.T) {
	postgresRepo, db := openTestPostgres(t)
	ctx := t.Context()
	sessionUsecase := session.NewUsecase(postgresRepo, nil, testCookieValidator{}, testOAuthResource)
	client := registerTestOAuthClient(t, sessionUsecase)
	firstID, first := authorizeTestSession(t, sessionUsecase, client, "renewed")
	secondID, second := authorizeTestSession(t, sessionUsecase, client, "second")
	require.NotEqual(t, firstID, secondID)

	expire := func(query, credential string) {
		t.Helper()
		hash := sha256.Sum256([]byte(credential))
		result, err := db.ExecContext(ctx, query, hash[:])
		require.NoError(t, err)
		n, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
	}
	consentRequest := session.CompleteAuthorizationRequest{InteractionToken: beginTestOAuthAuthorization(t, sessionUsecase, client.ClientID), CookieInput: "expiry-ticket"}
	expire("UPDATE oauth_pending_authorizations SET expires_at=now() WHERE flow_hash=$1", consentRequest.InteractionToken)
	consent, err := sessionUsecase.CompleteAuthorization(ctx, consentRequest)
	require.ErrorIs(t, err, session.ErrInvalidGrant)
	require.Zero(t, consent)

	consentRequest.InteractionToken = beginTestOAuthAuthorization(t, sessionUsecase, client.ClientID)
	consent, err = sessionUsecase.CompleteAuthorization(ctx, consentRequest)
	require.NoError(t, err)
	expire("UPDATE oauth_codes SET expires_at=now() WHERE code_hash=$1", consent.Code)
	rejected, err := sessionUsecase.ExchangeToken(ctx, session.ExchangeTokenRequest{
		ClientID:     client.ClientID,
		ClientSecret: client.ClientSecret,
		AuthMethod:   "client_secret_post",
		GrantType:    "authorization_code",
		RedirectURI:  testOAuthRedirect,
		Code:         consent.Code,
		CodeVerifier: testCodeVerifier,
		Resource:     testOAuthResource,
	})
	require.ErrorIs(t, err, session.ErrInvalidGrant)
	require.Zero(t, rejected)

	link, err := sessionUsecase.CreateCookieUpdateToken(ctx, firstID)
	require.NoError(t, err)
	expire("UPDATE cookie_update_tokens SET expires_at=now() WHERE token_hash=$1", link)
	active, err := sessionUsecase.CheckCookieUpdateToken(ctx, link)
	require.NoError(t, err)
	require.False(t, active)
	err = sessionUsecase.UpdateCookie(ctx, session.UpdateCookieRequest{UpdateToken: link, CookieInput: "replacement"})
	require.ErrorIs(t, err, session.ErrInvalidCookieUpdateToken)
	requireStoredCookie(t, postgresRepo, firstID, "renewed")

	expire("UPDATE oauth_tokens SET expires_at=now() WHERE token_hash=$1", first.AccessToken)
	id, err := sessionUsecase.AuthenticateAccessToken(ctx, first.AccessToken)
	require.NoError(t, err)
	require.Equal(t, uuid.Nil, id)
	expire("UPDATE oauth_tokens SET expires_at=now() WHERE token_hash=$1", first.RefreshToken)
	tokens, err := sessionUsecase.ExchangeToken(ctx, session.ExchangeTokenRequest{
		GrantType:    "refresh_token",
		ClientID:     client.ClientID,
		ClientSecret: client.ClientSecret,
		AuthMethod:   "client_secret_post",
		RefreshToken: first.RefreshToken,
		Resource:     testOAuthResource,
	})
	require.ErrorIs(t, err, session.ErrInvalidGrant)
	require.Zero(t, tokens)
	stillActive, err := sessionUsecase.AuthenticateAccessToken(ctx, second.AccessToken)
	require.NoError(t, err)
	require.Equal(t, secondID, stillActive)
}

func TestCookieCiphertextIsBoundToSessionID(t *testing.T) {
	postgresRepo, db := openTestPostgres(t)
	ctx := t.Context()
	sessionUsecase := session.NewUsecase(postgresRepo, nil, testCookieValidator{}, testOAuthResource)
	client := registerTestOAuthClient(t, sessionUsecase)
	firstID, _ := authorizeTestSession(t, sessionUsecase, client, "renewed")

	var encrypted []byte
	err := db.QueryRowContext(ctx, "SELECT fatsecret_cookie FROM sessions WHERE session_id=$1", firstID).Scan(&encrypted)
	require.NoError(t, err)
	// Put the fixture ciphertext under a fresh UUID. A valid tag for the original UUID must fail here.
	other := uuid.New()
	_, err = db.ExecContext(ctx, "INSERT INTO sessions(session_id,fatsecret_cookie) VALUES($1,$2)", other, encrypted)
	require.NoError(t, err)
	stored, err := postgresRepo.GetSession(ctx, other)
	require.Error(t, err)
	require.Zero(t, stored)
	requireStoredCookie(t, postgresRepo, firstID, "renewed")
}

func TestMissingOrTruncatedCookieDoesNotYieldSession(t *testing.T) {
	postgresRepo, db := openTestPostgres(t)
	ctx := t.Context()
	sessionUsecase := session.NewUsecase(postgresRepo, nil, testCookieValidator{}, testOAuthResource)
	client := registerTestOAuthClient(t, sessionUsecase)
	secondID, _ := authorizeTestSession(t, sessionUsecase, client, "second")

	id := uuid.New()
	got, err := sessionUsecase.GetSession(ctx, id)
	require.ErrorIs(t, err, session.ErrCookieUnavailable)
	require.Zero(t, got)

	_, err = db.ExecContext(ctx, "INSERT INTO sessions(session_id,fatsecret_cookie) VALUES($1,$2)", id, []byte{1})
	require.NoError(t, err)
	got, err = sessionUsecase.GetSession(ctx, id)
	require.Error(t, err)
	require.Zero(t, got)
	requireStoredCookie(t, postgresRepo, secondID, "second")
}

func TestCookieRemovalPreservesOAuthSession(t *testing.T) {
	postgresRepo, _ := openTestPostgres(t)
	ctx := t.Context()
	sessionUsecase := session.NewUsecase(postgresRepo, nil, testCookieValidator{}, testOAuthResource)
	client := registerTestOAuthClient(t, sessionUsecase)
	firstID, first := authorizeTestSession(t, sessionUsecase, client, "renewed")
	secondID, _ := authorizeTestSession(t, sessionUsecase, client, "second")
	require.NotEqual(t, firstID, secondID)

	link, err := sessionUsecase.CreateCookieUpdateToken(ctx, firstID)
	require.NoError(t, err)
	request := session.UpdateCookieRequest{UpdateToken: link, RemoveCookie: true}
	err = sessionUsecase.UpdateCookie(ctx, request)
	require.NoError(t, err)
	err = sessionUsecase.UpdateCookie(ctx, request)
	require.ErrorIs(t, err, session.ErrInvalidCookieUpdateToken)

	stored, err := postgresRepo.GetSession(ctx, firstID)
	require.NoError(t, err)
	require.Equal(t, session.Session{ID: firstID}, stored)
	_, err = sessionUsecase.GetSession(ctx, firstID)
	require.ErrorIs(t, err, session.ErrCookieUnavailable)
	id, err := sessionUsecase.AuthenticateAccessToken(ctx, first.AccessToken)
	require.NoError(t, err)
	require.Equal(t, firstID, id)
	requireStoredCookie(t, postgresRepo, secondID, "second")

	link, err = sessionUsecase.CreateCookieUpdateToken(ctx, firstID)
	require.NoError(t, err)
	err = sessionUsecase.UpdateCookie(ctx, session.UpdateCookieRequest{UpdateToken: link, CookieInput: "renewed"})
	require.NoError(t, err)
	requireStoredCookie(t, postgresRepo, firstID, "renewed")
}

func TestCookieUpdateTokenAllowsOneConcurrentSubmission(t *testing.T) {
	postgresRepo, _ := openTestPostgres(t)
	ctx := t.Context()
	sessionUsecase := session.NewUsecase(postgresRepo, nil, testCookieValidator{}, testOAuthResource)
	client := registerTestOAuthClient(t, sessionUsecase)
	firstID, _ := authorizeTestSession(t, sessionUsecase, client, "renewed")
	secondID, _ := authorizeTestSession(t, sessionUsecase, client, "second")
	require.NotEqual(t, firstID, secondID)

	link, err := sessionUsecase.CreateCookieUpdateToken(ctx, firstID)
	require.NoError(t, err)
	type outcome struct {
		cookie string
		err    error
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	for _, cookie := range []string{"first-update", "second-update"} {
		go func() {
			<-start
			err := sessionUsecase.UpdateCookie(ctx, session.UpdateCookieRequest{UpdateToken: link, CookieInput: cookie})
			results <- outcome{cookie: cookie, err: err}
		}()
	}
	close(start)
	var winners []string
	for range 2 {
		result := <-results
		if result.err != nil {
			require.ErrorIs(t, result.err, session.ErrInvalidCookieUpdateToken)
			continue
		}
		winners = append(winners, result.cookie)
	}
	require.Len(t, winners, 1)
	requireStoredCookie(t, postgresRepo, firstID, winners[0])
	requireStoredCookie(t, postgresRepo, secondID, "second")
}

func openTestPostgres(t *testing.T) (*sessionpostgres.Repository, *sql.DB) {
	t.Helper()

	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set TEST_DATABASE_URL to use a disposable PostgreSQL database")
	}

	key := make([]byte, 32)
	rand.Read(key)
	ctx := t.Context()
	postgresRepo, err := sessionpostgres.OpenRepository(ctx, sessionpostgres.Config{
		DatabaseURL:    databaseURL,
		SessionKey:     base64.StdEncoding.EncodeToString(key),
		ConnectTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, postgresRepo.Close())
	})

	err = postgresRepo.InitializeSchema(ctx)
	require.NoError(t, err)
	db, err := sql.Open("pgx", databaseURL)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	return postgresRepo, db
}

func registerTestOAuthClient(t *testing.T, sessionUsecase *session.Usecase) session.RegisterClientResponse {
	t.Helper()

	client, err := sessionUsecase.RegisterClient(t.Context(), session.RegisterClientRequest{
		RedirectURIs:            []string{testOAuthRedirect},
		TokenEndpointAuthMethod: "client_secret_post",
	})
	require.NoError(t, err)

	return client
}

func beginTestOAuthAuthorization(t *testing.T, sessionUsecase *session.Usecase, clientID string) string {
	t.Helper()

	challengeHash := sha256.Sum256([]byte(testCodeVerifier))
	flow, err := sessionUsecase.BeginAuthorization(t.Context(), session.BeginAuthorizationRequest{
		ClientID:            clientID,
		ResponseType:        "code",
		RedirectURI:         testOAuthRedirect,
		CodeChallengeMethod: "S256",
		CodeChallenge:       base64.RawURLEncoding.EncodeToString(challengeHash[:]),
		State:               "browser-state",
		Resource:            testOAuthResource,
	})
	require.NoError(t, err)

	return flow
}

func authorizeTestSession(t *testing.T, sessionUsecase *session.Usecase, client session.RegisterClientResponse, cookie string) (uuid.UUID, session.ExchangeTokenResponse) {
	t.Helper()

	flow := beginTestOAuthAuthorization(t, sessionUsecase, client.ClientID)
	consent, err := sessionUsecase.CompleteAuthorization(t.Context(), session.CompleteAuthorizationRequest{
		InteractionToken: flow,
		CookieInput:      cookie,
	})
	require.NoError(t, err)
	tokens, err := sessionUsecase.ExchangeToken(t.Context(), session.ExchangeTokenRequest{
		ClientID:     client.ClientID,
		ClientSecret: client.ClientSecret,
		AuthMethod:   "client_secret_post",
		GrantType:    "authorization_code",
		RedirectURI:  testOAuthRedirect,
		Code:         consent.Code,
		CodeVerifier: testCodeVerifier,
		Resource:     testOAuthResource,
	})
	require.NoError(t, err)
	sessionID, err := sessionUsecase.AuthenticateAccessToken(t.Context(), tokens.AccessToken)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, sessionID)

	return sessionID, tokens
}

func requireStoredCookie(t *testing.T, postgresRepo *sessionpostgres.Repository, sessionID uuid.UUID, cookie string) {
	t.Helper()

	stored, err := postgresRepo.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, session.Session{ID: sessionID, AuthCookie: fatsecretcookie.Auth(cookie)}, stored)
}

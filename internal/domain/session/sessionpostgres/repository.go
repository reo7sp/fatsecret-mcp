package sessionpostgres

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/prometheus/client_golang/prometheus"

	"fatsecret-mcp/internal/domain/session"
	"fatsecret-mcp/internal/utils/fatsecretcookie"
)

type Config struct {
	DatabaseURL    string
	SessionKey     string
	ConnectTimeout time.Duration
}

type Repository struct {
	db            *sql.DB
	key           cipher.AEAD
	queryDuration *prometheus.HistogramVec
}

func OpenRepository(ctx context.Context, config Config) (*Repository, error) {
	if config.DatabaseURL == "" {
		return nil, errors.New("DATABASE_URL is required")
	}

	keyBytes, err := base64.StdEncoding.DecodeString(config.SessionKey)
	if err != nil || len(keyBytes) != 32 {
		return nil, errors.New("SESSION_KEY must be 32 bytes encoded as standard Base64")
	}
	block, err := aes.NewCipher(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("initialize AES for FatSecret sessions: %w", err)
	}
	key, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize GCM for FatSecret sessions: %w", err)
	}

	pgxConfig, err := pgx.ParseConfig(config.DatabaseURL)
	if err != nil {
		return nil, errors.New("invalid database configuration")
	}

	queryDuration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "fatsecret_mcp_postgres_query_duration_seconds",
		Help: "Duration of PostgreSQL queries including those that return errors.",
	}, []string{"outcome"})
	pgxConfig.Tracer = queryMetrics{duration: queryDuration}
	db := stdlib.OpenDB(*pgxConfig)

	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)

	pingCtx, cancel := context.WithTimeout(ctx, config.ConnectTimeout)
	defer cancel()

	err = db.PingContext(pingCtx)
	if err != nil {
		_ = db.Close()
		return nil, errors.New("cannot connect to PostgreSQL")
	}

	return &Repository{db: db, key: key, queryDuration: queryDuration}, nil
}

func (s *Repository) InitializeSchema(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin PostgreSQL session schema initialization: %w", err)
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(547351868277401)`)
	if err != nil {
		return fmt.Errorf("lock PostgreSQL session schema initialization: %w", err)
	}

	_, err = tx.ExecContext(ctx, schema)
	if err != nil {
		return fmt.Errorf("initialize PostgreSQL session and OAuth tables: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("commit PostgreSQL session schema initialization: %w", err)
	}

	return nil
}

func (s *Repository) Ping(ctx context.Context) error {
	err := s.db.PingContext(ctx)
	if err != nil {
		return fmt.Errorf("ping PostgreSQL: %w", err)
	}

	return nil
}

func (s *Repository) Close() error {
	err := s.db.Close()
	if err != nil {
		return fmt.Errorf("close PostgreSQL: %w", err)
	}

	return nil
}

const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	session_id uuid PRIMARY KEY,
	fatsecret_cookie bytea NOT NULL
);
CREATE TABLE IF NOT EXISTS cookie_update_tokens (
	token_hash bytea PRIMARY KEY,
	session_id uuid NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
	expires_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_clients (
	client_id text PRIMARY KEY,
	secret_hash bytea,
	redirect_uris jsonb NOT NULL,
	token_endpoint_auth_method text NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_pending_authorizations (
	flow_hash bytea PRIMARY KEY,
	client_id text NOT NULL REFERENCES oauth_clients(client_id),
	redirect_uri text NOT NULL,
	code_challenge text NOT NULL,
	state text NOT NULL,
	resource text NOT NULL,
	scope text NOT NULL,
	expires_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_grants (
	grant_id text PRIMARY KEY,
	client_id text NOT NULL REFERENCES oauth_clients(client_id),
	resource text NOT NULL,
	scope text NOT NULL,
	session_id uuid NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS oauth_codes (
	code_hash bytea PRIMARY KEY,
	grant_id text NOT NULL REFERENCES oauth_grants(grant_id) ON DELETE CASCADE,
	code_challenge text NOT NULL,
	redirect_uri text NOT NULL,
	expires_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_tokens (
	token_hash bytea PRIMARY KEY,
	grant_id text NOT NULL REFERENCES oauth_grants(grant_id) ON DELETE CASCADE,
	is_refresh boolean NOT NULL,
	expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS oauth_grants_session_id_idx ON oauth_grants(session_id);
`

func (s *Repository) GetSession(ctx context.Context, sessionID uuid.UUID) (session.Session, error) {
	var encrypted []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT fatsecret_cookie FROM sessions WHERE session_id = $1
	`, sessionID).Scan(&encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		return session.Session{}, session.ErrCookieUnavailable
	}
	if err != nil {
		return session.Session{}, fmt.Errorf("read encrypted cookie from PostgreSQL sessions: %w", err)
	}

	nonceSize := s.key.NonceSize()
	if len(encrypted) < nonceSize {
		return session.Session{}, errors.New("invalid encrypted FatSecret cookie length in PostgreSQL sessions")
	}
	cookie, err := s.key.Open(nil, encrypted[:nonceSize], encrypted[nonceSize:], sessionID[:])
	if err != nil {
		return session.Session{}, fmt.Errorf("decrypt FatSecret session cookie: %w", err)
	}

	if len(cookie) == 0 {
		return session.Session{ID: sessionID}, nil
	}

	authCookie, err := fatsecretcookie.Parse(string(cookie))

	if err != nil {
		return session.Session{}, fmt.Errorf("read .FSASPXAUTH from PostgreSQL session: %w", err)
	}

	return session.Session{
		ID:         sessionID,
		AuthCookie: authCookie,
	}, nil
}

func (s *Repository) encryptCookie(access session.Session) []byte {
	nonce := make([]byte, s.key.NonceSize())
	rand.Read(nonce)

	return s.key.Seal(nonce, nonce, []byte(access.AuthCookie), access.ID[:])
}

func (s *Repository) CreateCookieUpdateToken(ctx context.Context, token session.CookieUpdateToken) error {
	_, err := s.db.ExecContext(ctx, `
		WITH expired AS (
			DELETE FROM cookie_update_tokens WHERE expires_at <= now()
		)
		INSERT INTO cookie_update_tokens (token_hash, session_id, expires_at) VALUES ($1, $2, $3)
	`, token.Hash[:], token.SessionID, token.ExpiresAt)
	if err != nil {
		return fmt.Errorf("insert link into PostgreSQL cookie_update_tokens: %w", err)
	}

	return nil
}

func (s *Repository) HasCookieUpdateToken(ctx context.Context, tokenHash [32]byte) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM cookie_update_tokens WHERE token_hash = $1 AND expires_at > now()
		)
	`, tokenHash[:]).Scan(&pending)
	if err != nil {
		return false, fmt.Errorf("check link in PostgreSQL cookie_update_tokens: %w", err)
	}

	return pending, nil
}

func (s *Repository) ConsumeCookieUpdateToken(ctx context.Context, request session.ConsumeCookieUpdateTokenRequest) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin FatSecret cookie refresh transaction: %w", err)
	}
	defer tx.Rollback()

	var sessionID uuid.UUID
	err = tx.QueryRowContext(ctx, `
		DELETE FROM cookie_update_tokens WHERE token_hash = $1 AND expires_at > now() RETURNING session_id
	`, request.Hash[:]).Scan(&sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return session.ErrInvalidCookieUpdateToken
	}
	if err != nil {
		return fmt.Errorf("consume link in PostgreSQL cookie_update_tokens: %w", err)
	}

	_, err = tx.ExecContext(ctx, `UPDATE sessions SET fatsecret_cookie = $1 WHERE session_id = $2`,
		s.encryptCookie(session.Session{ID: sessionID, AuthCookie: request.AuthCookie}), sessionID)
	if err != nil {
		return fmt.Errorf("update cookie in PostgreSQL sessions: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("commit FatSecret cookie refresh transaction: %w", err)
	}

	return nil
}

func (s *Repository) CreateOAuthClient(ctx context.Context, client session.OAuthClient) error {
	redirectURIs, err := json.Marshal(client.RedirectURIs)
	if err != nil {
		return fmt.Errorf("encode redirect URIs for PostgreSQL oauth_clients: %w", err)
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO oauth_clients (client_id, secret_hash, redirect_uris, token_endpoint_auth_method)
		VALUES ($1, $2, $3, $4)
	`, client.ClientID, client.ClientSecretHash, redirectURIs, client.TokenEndpointAuthMethod)
	if err != nil {
		return fmt.Errorf("insert client into PostgreSQL oauth_clients: %w", err)
	}

	return nil
}

func (s *Repository) GetOAuthClient(ctx context.Context, clientID string) (session.OAuthClient, error) {
	client := session.OAuthClient{ClientID: clientID}
	var redirectURIs []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT secret_hash, redirect_uris, token_endpoint_auth_method
		FROM oauth_clients WHERE client_id = $1
	`, clientID).Scan(&client.ClientSecretHash, &redirectURIs, &client.TokenEndpointAuthMethod)
	if errors.Is(err, sql.ErrNoRows) {
		return session.OAuthClient{}, session.ErrInvalidClient
	}
	if err != nil {
		return session.OAuthClient{}, fmt.Errorf("select client from PostgreSQL oauth_clients: %w", err)
	}

	err = json.Unmarshal(redirectURIs, &client.RedirectURIs)
	if err != nil {
		return session.OAuthClient{}, fmt.Errorf("decode redirect URIs from PostgreSQL oauth_clients: %w", err)
	}

	return client, nil
}

func (s *Repository) CreateOAuthAuthorization(ctx context.Context, request session.CreateOAuthAuthorizationRequest) error {
	_, err := s.db.ExecContext(ctx, `
		WITH expired AS (
			DELETE FROM oauth_pending_authorizations WHERE expires_at <= now()
		)
		INSERT INTO oauth_pending_authorizations
			(flow_hash, client_id, redirect_uri, code_challenge, state, resource, scope, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, request.FlowHash[:], request.Authorization.ClientID, request.Authorization.RedirectURI, request.Authorization.CodeChallenge, request.Authorization.State, request.Authorization.Resource, request.Authorization.Scope, request.ExpiresAt)
	if err != nil {
		return fmt.Errorf("insert flow into PostgreSQL oauth_pending_authorizations: %w", err)
	}

	return nil
}

func (s *Repository) GetPendingOAuthAuthorization(ctx context.Context, flowHash [32]byte) (session.PendingAuthorization, error) {
	var auth session.PendingAuthorization
	err := s.db.QueryRowContext(ctx, `
		SELECT client_id, redirect_uri, code_challenge, state, resource, scope
		FROM oauth_pending_authorizations WHERE flow_hash = $1 AND expires_at > now()
	`, flowHash[:]).Scan(&auth.ClientID, &auth.RedirectURI, &auth.CodeChallenge, &auth.State, &auth.Resource, &auth.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return session.PendingAuthorization{}, session.ErrInvalidGrant
	}
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("select pending flow from PostgreSQL oauth_pending_authorizations: %w", err)
	}

	return auth, nil
}

func (s *Repository) CompleteOAuthAuthorization(ctx context.Context, request session.CompleteOAuthAuthorizationRequest) (session.PendingAuthorization, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("begin OAuth authorization transaction: %w", err)
	}
	defer tx.Rollback()

	var auth session.PendingAuthorization
	err = tx.QueryRowContext(ctx, `
		DELETE FROM oauth_pending_authorizations WHERE flow_hash = $1 AND expires_at > now()
		RETURNING client_id, redirect_uri, code_challenge, state, resource, scope
	`, request.Code.FlowHash[:]).Scan(&auth.ClientID, &auth.RedirectURI, &auth.CodeChallenge, &auth.State, &auth.Resource, &auth.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return session.PendingAuthorization{}, session.ErrInvalidGrant
	}
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("consume flow in PostgreSQL oauth_pending_authorizations: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO sessions (session_id, fatsecret_cookie) VALUES ($1, $2)
	`, request.Session.ID, s.encryptCookie(request.Session))
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("insert authorized FatSecret session into PostgreSQL sessions: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO oauth_grants (grant_id, client_id, resource, scope, session_id)
		VALUES ($1, $2, $3, $4, $5)
	`, request.Code.GrantID, auth.ClientID, auth.Resource, auth.Scope, request.Session.ID)
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("insert grant into PostgreSQL oauth_grants: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO oauth_codes (code_hash, grant_id, code_challenge, redirect_uri, expires_at)
		VALUES ($1, $2, $3, $4, $5)
	`, request.Code.CodeHash[:], request.Code.GrantID, auth.CodeChallenge, auth.RedirectURI, request.Code.ExpiresAt)
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("insert code into PostgreSQL oauth_codes: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("commit OAuth authorization transaction: %w", err)
	}

	return auth, nil
}

func (s *Repository) ExchangeOAuthToken(ctx context.Context, request session.ExchangeOAuthTokenRequest) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin OAuth token exchange transaction: %w", err)
	}
	defer tx.Rollback()

	credential, err := (tokenTransaction{tx}).consumeGrant(ctx, request.Exchange)
	if err != nil {
		return fmt.Errorf("consume grant for OAuth token exchange: %w", err)
	}

	pair, err := request.IssueTokens(credential)
	if err != nil {
		return fmt.Errorf("validate grant and issue OAuth tokens before PostgreSQL commit: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO oauth_tokens (token_hash, grant_id, is_refresh, expires_at) VALUES ($1, $2, false, $3)
	`, pair.AccessHash[:], credential.GrantID, pair.AccessExpiry)
	if err != nil {
		return fmt.Errorf("insert access token into PostgreSQL oauth_tokens: %w", err)
	}

	if pair.RefreshHash != nil {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO oauth_tokens (token_hash, grant_id, is_refresh, expires_at) VALUES ($1, $2, true, $3)
		`, pair.RefreshHash[:], credential.GrantID, pair.RefreshExpiry)
		if err != nil {
			return fmt.Errorf("insert refresh token into PostgreSQL oauth_tokens: %w", err)
		}
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("commit OAuth token exchange transaction: %w", err)
	}

	return nil
}

type tokenTransaction struct{ *sql.Tx }

func (tx tokenTransaction) consumeGrant(ctx context.Context, exchange session.TokenExchange) (session.OAuthCredential, error) {
	var credential session.OAuthCredential
	var err error
	if exchange.IsRefresh {
		err = tx.QueryRowContext(ctx, `
			DELETE FROM oauth_tokens AS t USING oauth_grants AS g
			WHERE t.token_hash = $1 AND t.is_refresh AND t.expires_at > now()
			AND t.grant_id = g.grant_id AND g.client_id = $2 AND g.resource = $3
			AND ($4 = '' OR g.scope = $4)
			RETURNING g.grant_id, g.session_id, g.scope, t.expires_at
		`, exchange.IDHash[:], exchange.ClientID, exchange.Resource, exchange.Scope).
			Scan(&credential.GrantID, &credential.SessionID, &credential.Scope, &credential.ExpiresAt)
	} else {
		err = tx.QueryRowContext(ctx, `
			DELETE FROM oauth_codes AS c USING oauth_grants AS g
			WHERE c.code_hash = $1 AND c.expires_at > now()
			AND c.grant_id = g.grant_id AND g.client_id = $2 AND g.resource = $3
			AND ($4 = '' OR g.scope = $4)
			RETURNING g.grant_id, g.session_id, g.scope, c.code_challenge, c.redirect_uri, c.expires_at
		`, exchange.IDHash[:], exchange.ClientID, exchange.Resource, exchange.Scope).
			Scan(&credential.GrantID, &credential.SessionID, &credential.Scope, &credential.CodeChallenge, &credential.RedirectURI, &credential.ExpiresAt)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return session.OAuthCredential{}, session.ErrInvalidGrant
	}
	if err != nil {
		return session.OAuthCredential{}, fmt.Errorf("delete consumed credential from PostgreSQL OAuth storage: %w", err)
	}

	return credential, nil
}

func (s *Repository) GetSessionIDForAccessToken(ctx context.Context, request session.GetSessionIDForAccessTokenRequest) (uuid.UUID, error) {
	var sessionID uuid.UUID
	err := s.db.QueryRowContext(ctx, `
		SELECT g.session_id FROM oauth_tokens AS t JOIN oauth_grants AS g USING (grant_id)
		WHERE t.token_hash = $1 AND NOT t.is_refresh AND t.expires_at > now() AND g.resource = $2
	`, request.AccessHash[:], request.Resource).Scan(&sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("read session ID for access token from PostgreSQL oauth_tokens: %w", err)
	}

	return sessionID, nil
}

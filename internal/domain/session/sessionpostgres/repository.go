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
	"github.com/prometheus/client_golang/prometheus/collectors"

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
		return nil, fmt.Errorf("PostgreSQL: initialize AES for FatSecret sessions: %w", err)
	}
	key, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("PostgreSQL: initialize GCM for FatSecret sessions: %w", err)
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
		return fmt.Errorf("PostgreSQL session schema: begin initialization: %w", err)
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(547351868277401)`)
	if err != nil {
		return fmt.Errorf("PostgreSQL session schema: acquire initialization lock: %w", err)
	}

	_, err = tx.ExecContext(ctx, schema)
	if err != nil {
		return fmt.Errorf("PostgreSQL session and OAuth tables: initialize schema: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("PostgreSQL session schema: commit initialization: %w", err)
	}

	return nil
}

func (s *Repository) Ping(ctx context.Context) error {
	err := s.db.PingContext(ctx)
	if err != nil {
		return fmt.Errorf("PostgreSQL: ping: %w", err)
	}

	return nil
}

func (s *Repository) Metrics() prometheus.Collector {
	registry := prometheus.NewRegistry()
	registry.MustRegister(s.queryDuration, collectors.NewDBStatsCollector(s.db, "fatsecret"))

	return registry
}

func (s *Repository) Close() error {
	err := s.db.Close()
	if err != nil {
		return fmt.Errorf("PostgreSQL: close connection pool: %w", err)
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
ALTER TABLE oauth_clients ADD COLUMN IF NOT EXISTS registration_expires_at timestamptz;
CREATE INDEX IF NOT EXISTS oauth_clients_registration_expiry_idx ON oauth_clients(registration_expires_at)
	WHERE registration_expires_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS oauth_pending_authorizations_client_idx ON oauth_pending_authorizations(client_id);
CREATE INDEX IF NOT EXISTS oauth_grants_client_idx ON oauth_grants(client_id);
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
		return session.Session{}, fmt.Errorf("PostgreSQL sessions: read encrypted cookie: %w", err)
	}

	nonceSize := s.key.NonceSize()
	if len(encrypted) < nonceSize {
		return session.Session{}, errors.New("invalid encrypted FatSecret cookie length in PostgreSQL sessions")
	}
	cookie, err := s.key.Open(nil, encrypted[:nonceSize], encrypted[nonceSize:], sessionID[:])
	if err != nil {
		return session.Session{}, fmt.Errorf("PostgreSQL: decrypt FatSecret session cookie: %w", err)
	}

	if len(cookie) == 0 {
		return session.Session{ID: sessionID}, nil
	}

	authCookie, err := fatsecretcookie.Parse(string(cookie))

	if err != nil {
		return session.Session{}, fmt.Errorf("PostgreSQL session: read .FSASPXAUTH: %w", err)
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
		return fmt.Errorf("PostgreSQL cookie_update_tokens: insert link: %w", err)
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
		return false, fmt.Errorf("PostgreSQL cookie_update_tokens: check link: %w", err)
	}

	return pending, nil
}

func (s *Repository) ConsumeCookieUpdateToken(ctx context.Context, request session.ConsumeCookieUpdateTokenRequest) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("PostgreSQL: begin FatSecret cookie refresh transaction: %w", err)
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
		return fmt.Errorf("PostgreSQL cookie_update_tokens: consume link: %w", err)
	}

	_, err = tx.ExecContext(ctx, `UPDATE sessions SET fatsecret_cookie = $1 WHERE session_id = $2`,
		s.encryptCookie(session.Session{ID: sessionID, AuthCookie: request.AuthCookie}), sessionID)
	if err != nil {
		return fmt.Errorf("PostgreSQL sessions: update cookie: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("PostgreSQL: commit FatSecret cookie refresh transaction: %w", err)
	}

	return nil
}

func (s *Repository) CreateOAuthClient(ctx context.Context, client session.OAuthClient) error {
	redirectURIs, err := json.Marshal(client.RedirectURIs)
	if err != nil {
		return fmt.Errorf("PostgreSQL oauth_clients: encode redirect URIs: %w", err)
	}

	_, err = s.db.ExecContext(ctx, `
		WITH expired AS (
			SELECT client_id FROM oauth_clients WHERE registration_expires_at <= now()
			ORDER BY registration_expires_at, client_id LIMIT 64 FOR UPDATE SKIP LOCKED
		), removed_flows AS (
			DELETE FROM oauth_pending_authorizations USING expired WHERE oauth_pending_authorizations.client_id = expired.client_id
		), removed_grants AS (
			DELETE FROM oauth_grants USING expired WHERE oauth_grants.client_id = expired.client_id
		), removed_clients AS (
			DELETE FROM oauth_clients USING expired WHERE oauth_clients.client_id = expired.client_id
		)
		INSERT INTO oauth_clients (client_id, secret_hash, redirect_uris, token_endpoint_auth_method, registration_expires_at)
		VALUES ($1, $2, $3, $4, now() + interval '24 hours')
	`, client.ClientID, client.ClientSecretHash, redirectURIs, client.TokenEndpointAuthMethod)
	if err != nil {
		return fmt.Errorf("PostgreSQL oauth_clients: insert client: %w", err)
	}

	return nil
}

func (s *Repository) GetOAuthClient(ctx context.Context, clientID string) (session.OAuthClient, error) {
	client := session.OAuthClient{ClientID: clientID}
	var redirectURIs []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT secret_hash, redirect_uris, token_endpoint_auth_method
		FROM oauth_clients WHERE client_id = $1 AND (registration_expires_at IS NULL OR registration_expires_at > now())
	`, clientID).Scan(&client.ClientSecretHash, &redirectURIs, &client.TokenEndpointAuthMethod)
	if errors.Is(err, sql.ErrNoRows) {
		return session.OAuthClient{}, session.ErrInvalidClient
	}
	if err != nil {
		return session.OAuthClient{}, fmt.Errorf("PostgreSQL oauth_clients: select client: %w", err)
	}

	err = json.Unmarshal(redirectURIs, &client.RedirectURIs)
	if err != nil {
		return session.OAuthClient{}, fmt.Errorf("PostgreSQL oauth_clients: decode redirect URIs: %w", err)
	}

	return client, nil
}

func (s *Repository) CreateOAuthAuthorization(ctx context.Context, request session.CreateOAuthAuthorizationRequest) error {
	var clientID string
	err := s.db.QueryRowContext(ctx, `
		WITH expired AS (
			DELETE FROM oauth_pending_authorizations WHERE expires_at <= now()
		)
		INSERT INTO oauth_pending_authorizations
			(flow_hash, client_id, redirect_uri, code_challenge, state, resource, scope, expires_at)
		SELECT $1, client_id, $3, $4, $5, $6, $7, $8 FROM oauth_clients
		WHERE client_id = $2 AND (registration_expires_at IS NULL OR registration_expires_at > now())
		FOR KEY SHARE RETURNING client_id
	`, request.FlowHash[:], request.Authorization.ClientID, request.Authorization.RedirectURI, request.Authorization.CodeChallenge, request.Authorization.State, request.Authorization.Resource, request.Authorization.Scope, request.ExpiresAt).Scan(&clientID)
	if errors.Is(err, sql.ErrNoRows) {
		return session.ErrInvalidClient
	}
	if err != nil {
		return fmt.Errorf("PostgreSQL oauth_pending_authorizations: insert flow: %w", err)
	}

	return nil
}

func (s *Repository) GetPendingOAuthAuthorization(ctx context.Context, flowHash [32]byte) (session.PendingAuthorization, error) {
	var auth session.PendingAuthorization
	err := s.db.QueryRowContext(ctx, `
		SELECT client_id, redirect_uri, code_challenge, state, resource, scope
		FROM oauth_pending_authorizations JOIN oauth_clients USING (client_id)
		WHERE flow_hash = $1 AND expires_at > now() AND (registration_expires_at IS NULL OR registration_expires_at > now())
	`, flowHash[:]).Scan(&auth.ClientID, &auth.RedirectURI, &auth.CodeChallenge, &auth.State, &auth.Resource, &auth.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return session.PendingAuthorization{}, session.ErrInvalidGrant
	}
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("PostgreSQL oauth_pending_authorizations: select pending flow: %w", err)
	}

	return auth, nil
}

func (s *Repository) CompleteOAuthAuthorization(ctx context.Context, request session.CompleteOAuthAuthorizationRequest) (session.PendingAuthorization, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("PostgreSQL: begin OAuth authorization transaction: %w", err)
	}
	defer tx.Rollback()

	var auth session.PendingAuthorization
	err = tx.QueryRowContext(ctx, `
		WITH active_client AS (
			SELECT c.client_id FROM oauth_clients c JOIN oauth_pending_authorizations p USING (client_id)
			WHERE p.flow_hash = $1 AND (c.registration_expires_at IS NULL OR c.registration_expires_at > now())
			FOR KEY SHARE OF c
		)
		DELETE FROM oauth_pending_authorizations p USING active_client c
		WHERE p.flow_hash = $1 AND p.expires_at > now() AND p.client_id = c.client_id
		RETURNING p.client_id, p.redirect_uri, p.code_challenge, p.state, p.resource, p.scope
	`, request.Code.FlowHash[:]).Scan(&auth.ClientID, &auth.RedirectURI, &auth.CodeChallenge, &auth.State, &auth.Resource, &auth.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return session.PendingAuthorization{}, session.ErrInvalidGrant
	}
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("PostgreSQL oauth_pending_authorizations: consume flow: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO sessions (session_id, fatsecret_cookie) VALUES ($1, $2)
	`, request.Session.ID, s.encryptCookie(request.Session))
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("PostgreSQL sessions: insert authorized FatSecret session: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO oauth_grants (grant_id, client_id, resource, scope, session_id)
		VALUES ($1, $2, $3, $4, $5)
	`, request.Code.GrantID, auth.ClientID, auth.Resource, auth.Scope, request.Session.ID)
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("PostgreSQL oauth_grants: insert grant: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO oauth_codes (code_hash, grant_id, code_challenge, redirect_uri, expires_at)
		VALUES ($1, $2, $3, $4, $5)
	`, request.Code.CodeHash[:], request.Code.GrantID, auth.CodeChallenge, auth.RedirectURI, request.Code.ExpiresAt)
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("PostgreSQL oauth_codes: insert code: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		return session.PendingAuthorization{}, fmt.Errorf("PostgreSQL: commit OAuth authorization transaction: %w", err)
	}

	return auth, nil
}

func (s *Repository) ExchangeOAuthToken(ctx context.Context, request session.ExchangeOAuthTokenRequest) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("PostgreSQL: begin OAuth token exchange transaction: %w", err)
	}
	defer tx.Rollback()

	if !request.Exchange.IsRefresh {
		var clientID string
		err = tx.QueryRowContext(ctx, `
			UPDATE oauth_clients SET registration_expires_at = NULL
			WHERE client_id = $1 AND (registration_expires_at IS NULL OR registration_expires_at > now())
			RETURNING client_id
		`, request.Exchange.ClientID).Scan(&clientID)
		if errors.Is(err, sql.ErrNoRows) {
			return session.ErrInvalidClient
		}
		if err != nil {
			return fmt.Errorf("PostgreSQL oauth_clients: activate registration: %w", err)
		}
	}

	credential, err := (tokenTransaction{tx}).consumeGrant(ctx, request.Exchange)
	if err != nil {
		return fmt.Errorf("PostgreSQL: consume grant for OAuth token exchange: %w", err)
	}

	pair, err := request.IssueTokens(credential)
	if err != nil {
		return fmt.Errorf("PostgreSQL OAuth transaction: validate grant and issue tokens before commit: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO oauth_tokens (token_hash, grant_id, is_refresh, expires_at) VALUES ($1, $2, false, $3)
	`, pair.AccessHash[:], credential.GrantID, pair.AccessExpiry)
	if err != nil {
		return fmt.Errorf("PostgreSQL oauth_tokens: insert access token: %w", err)
	}

	if pair.RefreshHash != nil {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO oauth_tokens (token_hash, grant_id, is_refresh, expires_at) VALUES ($1, $2, true, $3)
		`, pair.RefreshHash[:], credential.GrantID, pair.RefreshExpiry)
		if err != nil {
			return fmt.Errorf("PostgreSQL oauth_tokens: insert refresh token: %w", err)
		}
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("PostgreSQL: commit OAuth token exchange transaction: %w", err)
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
		return session.OAuthCredential{}, fmt.Errorf("PostgreSQL: delete consumed credential from PostgreSQL OAuth storage: %w", err)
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
		return uuid.Nil, fmt.Errorf("PostgreSQL oauth_tokens: read session ID for access token: %w", err)
	}

	return sessionID, nil
}

type queryMetrics struct {
	duration *prometheus.HistogramVec
}

type queryStartKey struct{}

func (m queryMetrics) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, queryStartKey{}, time.Now())
}

func (m queryMetrics) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	started, ok := ctx.Value(queryStartKey{}).(time.Time)
	if !ok {
		return
	}
	outcome := "success"
	if data.Err != nil {
		outcome = "error"
	}
	m.duration.WithLabelValues(outcome).Observe(time.Since(started).Seconds())
}

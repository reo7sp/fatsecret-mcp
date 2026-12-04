package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"time"

	"fatsecret-mcp/internal/clients/fatsecret"
	"fatsecret-mcp/internal/domain/session/sessionpostgres"
	"fatsecret-mcp/internal/domain/session/sessionredis"
	"fatsecret-mcp/internal/handlers"
)

const httpReadTimeout = 15 * time.Second

type Config struct {
	HTTPAddr   string
	FatSecret  fatsecret.Config
	PostgreSQL sessionpostgres.Config
	Redis      sessionredis.Config
	Handlers   handlers.Config
}

func loadConfig() (Config, error) {
	httpAddr := os.Getenv("HTTP_ADDR")
	if httpAddr == "" {
		httpAddr = "127.0.0.1:8000"
	}

	publicURL := os.Getenv("MCP_PUBLIC_URL")
	if publicURL == "" {
		publicURL = "https://fatsecret-mcp.oleg.rocks/mcp"
	}
	resource, err := mcpResourceURL(publicURL)
	if err != nil {
		return Config{}, fmt.Errorf("FatSecret MCP configuration: configure MCP_PUBLIC_URL: %w", err)
	}

	fatSecretHTTPTimeout, err := envDuration("FATSECRET_HTTP_TIMEOUT", 15*time.Second)
	if err != nil {
		return Config{}, fmt.Errorf("FatSecret MCP configuration: configure FatSecret HTTP client: %w", err)
	}

	fatSecretRequestsPerSecond, err := envPositiveInt("FATSECRET_HTTP_REQUESTS_PER_SECOND", 10)
	if err != nil {
		return Config{}, fmt.Errorf("FatSecret MCP configuration: configure FatSecret HTTP rate limit: %w", err)
	}

	tlsProfile := fatsecret.TLSProfile(os.Getenv("FATSECRET_TLS_PROFILE"))
	if tlsProfile == "" {
		tlsProfile = "chrome"
	}
	err = tlsProfile.Validate()
	if err != nil {
		return Config{}, fmt.Errorf("FatSecret MCP configuration: validate FATSECRET_TLS_PROFILE: %w", err)
	}

	mcpOperationTimeout, err := envDuration("MCP_OPERATION_TIMEOUT", 65*time.Second)
	if err != nil {
		return Config{}, fmt.Errorf("FatSecret MCP configuration: configure MCP operation timeout: %w", err)
	}
	if mcpOperationTimeout > math.MaxInt64-httpReadTimeout {
		return Config{}, errors.New("MCP_OPERATION_TIMEOUT is too large for the HTTP write timeout")
	}

	postgresConnectTimeout, err := envDuration("POSTGRES_CONNECT_TIMEOUT", 10*time.Second)
	if err != nil {
		return Config{}, fmt.Errorf("FatSecret MCP configuration: configure PostgreSQL connection: %w", err)
	}

	postgresHealthTimeout, err := envDuration("POSTGRES_HEALTH_TIMEOUT", 2*time.Second)
	if err != nil {
		return Config{}, fmt.Errorf("FatSecret MCP configuration: configure PostgreSQL health check: %w", err)
	}

	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		redisURL = "redis://127.0.0.1:6379/0"
	}
	redisTimeout, err := envDuration("REDIS_TIMEOUT", 2*time.Second)
	if err != nil {
		return Config{}, fmt.Errorf("FatSecret MCP configuration: configure Redis write locks: %w", err)
	}

	databaseURL := os.Getenv("DATABASE_URL")
	sessionKey := os.Getenv("SESSION_KEY")

	return Config{
		HTTPAddr: httpAddr,
		FatSecret: fatsecret.Config{
			HTTPTimeout:           fatSecretHTTPTimeout,
			HTTPRequestsPerSecond: fatSecretRequestsPerSecond,
			TLSProfile:            tlsProfile,
		},
		PostgreSQL: sessionpostgres.Config{
			DatabaseURL:    databaseURL,
			SessionKey:     sessionKey,
			ConnectTimeout: postgresConnectTimeout,
		},
		Redis: sessionredis.Config{
			URL:     redisURL,
			Timeout: redisTimeout,
			LockTTL: mcpOperationTimeout + httpReadTimeout,
		},
		Handlers: handlers.Config{
			PublicURL:             resource,
			MCPOperationTimeout:   mcpOperationTimeout,
			PostgresHealthTimeout: postgresHealthTimeout,
		},
	}, nil
}

func mcpResourceURL(value string) (string, error) {
	origin := handlers.OAuthIssuer(value)
	if origin == "" {
		return "", errors.New("expected an HTTPS origin or /mcp URL, or HTTP on 127.0.0.1")
	}

	return origin + "/mcp", nil
}

func envDuration(name string, fallback time.Duration) (time.Duration, error) {
	value, exists := os.LookupEnv(name)
	if !exists {
		return fallback, nil
	}

	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("FatSecret MCP configuration: parse %s: %w", name, err)
	}
	if duration <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", name)
	}

	return duration, nil
}

func envPositiveInt(name string, fallback int) (int, error) {
	value, exists := os.LookupEnv(name)
	if !exists {
		return fallback, nil
	}

	number, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("FatSecret MCP configuration: parse %s: %w", name, err)
	}
	if number <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}

	return number, nil
}

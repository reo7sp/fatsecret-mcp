package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/clients/fatsecret"
)

func TestLoadConfigUsesCanonicalMCPResourceAndSeparateTimeouts(t *testing.T) {
	t.Setenv("HTTP_ADDR", "127.0.0.1:8081")
	t.Setenv("MCP_PUBLIC_URL", "https://example.net/")
	t.Setenv("FATSECRET_HTTP_TIMEOUT", "3s")
	t.Setenv("FATSECRET_HTTP_REQUESTS_PER_SECOND", "20")
	t.Setenv("MCP_OPERATION_TIMEOUT", "12s")
	t.Setenv("POSTGRES_CONNECT_TIMEOUT", "5s")
	t.Setenv("POSTGRES_HEALTH_TIMEOUT", "1s")
	t.Setenv("REDIS_URL", "redis://example.net:6379/2")
	t.Setenv("REDIS_TIMEOUT", "750ms")

	config, err := loadConfig()
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:8081", config.HTTPAddr)
	assert.Equal(t, "https://example.net/mcp", config.Handlers.PublicURL)
	assert.Equal(t, 3*time.Second, config.FatSecret.HTTPTimeout)
	assert.Equal(t, 20, config.FatSecret.HTTPRequestsPerSecond)
	assert.Equal(t, 12*time.Second, config.Handlers.MCPOperationTimeout)
	assert.Equal(t, 5*time.Second, config.PostgreSQL.ConnectTimeout)
	assert.Equal(t, time.Second, config.Handlers.PostgresHealthTimeout)
	assert.Equal(t, "redis://example.net:6379/2", config.Redis.URL)
	assert.Equal(t, 750*time.Millisecond, config.Redis.Timeout)
	assert.Equal(t, 27*time.Second, config.Redis.LockTTL)
}

func TestLoadConfigUsesDefaultOrConfiguredTLSProfile(t *testing.T) {
	t.Setenv("FATSECRET_TLS_PROFILE", "")
	config, err := loadConfig()
	require.NoError(t, err)
	assert.Equal(t, fatsecret.TLSProfile("chrome"), config.FatSecret.TLSProfile)

	t.Setenv("FATSECRET_TLS_PROFILE", "firefox")
	config, err = loadConfig()
	require.NoError(t, err)
	assert.Equal(t, fatsecret.TLSProfile("firefox"), config.FatSecret.TLSProfile)
}

func TestLoadConfigRejectsInvalidTimeout(t *testing.T) {
	t.Setenv("MCP_PUBLIC_URL", "https://example.net/mcp")
	t.Setenv("FATSECRET_HTTP_TIMEOUT", "0s")

	_, err := loadConfig()
	require.ErrorContains(t, err, "FATSECRET_HTTP_TIMEOUT must be a positive duration")
}

func TestLoadConfigRejectsInvalidResourceAndTimeouts(t *testing.T) {
	for _, tc := range []struct{ setting, value string }{
		{"MCP_PUBLIC_URL", "http://example.test/mcp"},
		{"MCP_PUBLIC_URL", "http://127.0.0.1.example.test/mcp"},
		{"MCP_PUBLIC_URL", "https://example.test/mcp?token=private"},
		{"MCP_PUBLIC_URL", "https://example.test/wrong-endpoint"},
		{"MCP_OPERATION_TIMEOUT", "2562047h47m16.854775807s"},
		{"FATSECRET_HTTP_REQUESTS_PER_SECOND", "0"},
		{"FATSECRET_HTTP_REQUESTS_PER_SECOND", "invalid"},
		{"FATSECRET_TLS_PROFILE", "unknown"},
		{"POSTGRES_CONNECT_TIMEOUT", "-1s"},
		{"POSTGRES_HEALTH_TIMEOUT", "invalid"},
		{"REDIS_TIMEOUT", "0s"},
	} {
		t.Run(tc.setting+"="+tc.value, func(t *testing.T) {
			t.Setenv("MCP_PUBLIC_URL", "https://example.test/mcp")
			t.Setenv(tc.setting, tc.value)
			config, err := loadConfig()
			require.ErrorContains(t, err, tc.setting)
			require.Zero(t, config)
		})
	}
}

func TestMCPResourceURLAcceptsLoopbackHTTP(t *testing.T) {
	resource, err := mcpResourceURL("http://127.0.0.1:8000/mcp")
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:8000/mcp", resource)
}

package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMetricsUseRouteTemplate(t *testing.T) {
	handler := New(Config{PublicURL: "https://example.test/mcp"}, nil, nil, nil, &oauthSessionUsecase{})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/session/test-update-token", nil))

	metrics := httptest.NewRecorder()
	handler.ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, metrics.Code)
	require.Contains(t, metrics.Body.String(), "fatsecret_mcp_http_requests_total{route=\"/session/:updateToken\"")
	require.NotContains(t, metrics.Body.String(), "test-update-token")
	require.NotContains(t, metrics.Body.String(), "route=\"/metrics\"")
}

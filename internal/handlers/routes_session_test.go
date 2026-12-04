package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type unavailableRefreshSession struct{ sessionUsecase }

func (unavailableRefreshSession) CheckCookieUpdateToken(context.Context, string) (bool, error) {
	return false, errors.New("private database diagnostic")
}

func TestRefreshHTTPLogsCauseWithoutToken(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	app := New(Config{PublicURL: "https://example.test/mcp"}, nil, nil, nil, unavailableRefreshSession{})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/session/private-test-token", nil))

	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.NotContains(t, response.Body.String(), "private database diagnostic")
	require.Contains(t, logs.String(), "private database diagnostic")
	require.NotContains(t, logs.String(), "private-test-token")
}

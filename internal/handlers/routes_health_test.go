package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
)

func TestHealthReportsPostgreSQLAvailability(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		pingError  error
		wantStatus int
	}{
		{
			name:       "ready",
			wantStatus: http.StatusNoContent,
		},
		{
			name:       "unavailable",
			pingError:  context.DeadlineExceeded,
			wantStatus: http.StatusServiceUnavailable,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			postgresHealth := NewMockPostgresHealthChecker(gomock.NewController(t))
			postgresHealth.EXPECT().Ping(gomock.Any()).DoAndReturn(func(ctx context.Context) error {
				_, bounded := ctx.Deadline()
				assert.True(t, bounded)

				return testCase.pingError
			})
			handler := New(Config{PublicURL: testIssuer, PostgresHealthTimeout: time.Second}, postgresHealth, nil, nil, nil)
			request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			assert.Equal(t, testCase.wantStatus, response.Code)
			assert.NotContains(t, response.Body.String(), "deadline exceeded")
		})
	}
}

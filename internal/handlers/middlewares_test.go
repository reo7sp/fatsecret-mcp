package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/domain/diary"
	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/session"
	"fatsecret-mcp/internal/utils/diarydate"
)

func TestHTTPAccessLog(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	app := New(Config{PublicURL: testIssuer}, nil, nil, nil, &oauthSessionUsecase{})
	validBearer := strings.Repeat("x", 43)
	invalidBearer := strings.Repeat("z", 43)

	t.Run("metrics scrape is silent", func(t *testing.T) {
		response := httptest.NewRecorder()
		app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		require.Equal(t, http.StatusOK, response.Code)
		require.Contains(t, response.Body.String(), "go_goroutines")
		require.Empty(t, logs.String())
	})

	for _, tc := range []struct {
		name, method, target, body, bearer, route string
		status                                    int
		authenticated                             bool
	}{
		{
			name:          "authenticated",
			method:        http.MethodPost,
			target:        "/mcp",
			body:          `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`,
			bearer:        validBearer,
			route:         "/mcp",
			status:        http.StatusOK,
			authenticated: true,
		},
		{
			name:   "invalid bearer",
			method: http.MethodPost,
			target: "/mcp",
			bearer: invalidBearer,
			route:  "/mcp",
			status: http.StatusUnauthorized,
		},
		{
			name:   "cookie refresh",
			method: http.MethodPost,
			target: "/session/private-test-token?state=query-secret",
			body:   "cookie_header=.FSASPXAUTH%3Dform-secret",
			route:  "/session/:updateToken",
			status: http.StatusGone,
		},
		{
			name:   "unmatched",
			method: http.MethodGet,
			target: "/unknown/private-segment",
			route:  "unmatched",
			status: http.StatusNotFound,
		},
		{
			name:   "method rejected",
			method: http.MethodDelete,
			target: "/session/private-test-token",
			route:  "/session/:updateToken",
			status: http.StatusMethodNotAllowed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			request := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("Content-Type", "application/json")
			if tc.route == "/session/:updateToken" {
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			if tc.bearer != "" {
				request.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			request.Header.Set("X-Session-ID", "untrusted-session")
			request.Header.Set("Cookie", ".FSASPXAUTH=header-secret")

			response := httptest.NewRecorder()
			app.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code)

			var access map[string]any
			require.NoError(t, json.Unmarshal(logs.Bytes(), &access))
			require.Equal(t, "HTTP access", access["msg"])
			require.Equal(t, tc.method, access["method"])
			require.Equal(t, tc.route, access["route"])
			require.EqualValues(t, response.Code, access["status"])
			require.Regexp(t, `"duration_ms":[0-9]+[,}]`, logs.String())
			if tc.authenticated {
				require.Equal(t, authenticatedSessionID.String(), access["session_id"])
			} else {
				require.NotContains(t, access, "session_id")
			}
			for _, secret := range []string{validBearer, invalidBearer, "untrusted-session", "private-test-token", "query-secret", "form-secret", "header-secret", "private-segment"} {
				require.NotContains(t, logs.String(), secret)
			}
		})
	}
}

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

type unavailableAuthUsecase struct{ sessionUsecase }

func (unavailableAuthUsecase) AuthenticateAccessToken(context.Context, string) (uuid.UUID, error) {
	return uuid.Nil, errors.New("private storage diagnostic")
}

func TestMCPUnavailableTokenStoreStopsBeforeToolDispatch(t *testing.T) {
	app := New(Config{PublicURL: testIssuer}, nil, nil, nil, unavailableAuthUsecase{})
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_diary_entry","arguments":{"entry_id":1,"day":"2026-01-01"}}}`,
	))
	request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)

	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Equal(t, "authentication unavailable\n", response.Body.String())
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
}

func TestSessionFormsWithNoReferrer(t *testing.T) {
	for _, path := range []string{"/authorize", "/session/test-refresh-link"} {
		for _, testCase := range []struct {
			name   string
			site   string
			status int
		}{
			{name: "same-origin form", site: "same-origin", status: http.StatusUnprocessableEntity},
			{name: "cross-site form", site: "cross-site", status: http.StatusForbidden},
			{name: "missing provenance", status: http.StatusForbidden},
		} {
			t.Run(path+"/"+testCase.name, func(t *testing.T) {
				app := New(Config{PublicURL: testIssuer}, nil, nil, nil, &oauthSessionUsecase{})
				form := url.Values{"cookie_header": {"invalid-preview-cookie"}}
				request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				request.Header.Set("Origin", "null")
				request.Header.Set("Sec-Fetch-Site", testCase.site)
				request.Header.Set("Sec-Fetch-Mode", "navigate")
				request.Header.Set("Sec-Fetch-Dest", "document")

				response := httptest.NewRecorder()
				app.ServeHTTP(response, request)
				require.Equal(t, testCase.status, response.Code)
			})
		}
	}
}

func TestSessionFormsRejectInvalidSubmissionsBeforeUsingSession(t *testing.T) {
	// No session implementation: every case must be rejected before reaching the usecase.
	app := New(Config{PublicURL: testIssuer}, nil, nil, nil, nil)
	for _, route := range []string{"/authorize", "/session/test-link"} {
		for _, tc := range []struct {
			name, origin, media, body string
			status                    int
		}{
			{"foreign origin", "https://elsewhere.example", "application/x-www-form-urlencoded", "cookie_header=test-cookie", http.StatusForbidden},
			{"ambiguous form", testIssuer, "application/x-www-form-urlencoded", "cookie_header=first&cookie_header=second", http.StatusBadRequest},
			{"wrong media type", testIssuer, "application/json", "{}", http.StatusBadRequest},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				request := httptest.NewRequest(http.MethodPost, route, strings.NewReader(tc.body))
				request.Header.Set("Origin", tc.origin)
				request.Header.Set("Content-Type", tc.media)
				response := httptest.NewRecorder()
				app.ServeHTTP(response, request)
				require.Equal(t, tc.status, response.Code)
				require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
				require.Empty(t, response.Header().Get("Location"))
			})
		}
	}
}

const testMCPAuthCookie = "fake-auth-ticket"

func TestMCPToolSessionMiddleware(t *testing.T) {
	const day = "2026-12-04"
	const deleteEntryArguments = `{"name":"delete_diary_entry","arguments":{"day":"2026-12-04","entry_id":7}}`
	access := session.Session{ID: authenticatedSessionID, AuthCookie: testMCPAuthCookie}

	t.Run("discovery", func(t *testing.T) {
		controller := gomock.NewController(t)
		sessionUsecase := NewMockSessionUsecase(controller)
		sessionUsecase.EXPECT().AuthenticateAccessToken(gomock.Any(), strings.Repeat("x", 43)).Return(authenticatedSessionID, nil)

		app := New(Config{PublicURL: testIssuer}, nil, nil, nil, sessionUsecase)
		serveTestMCPRequest(t, app, "tools/list", "{}")
	})

	t.Run("unknown tool", func(t *testing.T) {
		controller := gomock.NewController(t)
		sessionUsecase := NewMockSessionUsecase(controller)
		sessionUsecase.EXPECT().AuthenticateAccessToken(gomock.Any(), strings.Repeat("x", 43)).Return(authenticatedSessionID, nil)

		app := New(Config{PublicURL: testIssuer}, nil, nil, nil, sessionUsecase)
		serveTestMCPRequest(t, app, "tools/call", `{"name":"arbitrary-user-input","arguments":{}}`)
		requireToolCounter(t, app, "undispatched", "request_error", 1)
	})

	t.Run("read", func(t *testing.T) {
		controller := gomock.NewController(t)
		sessionUsecase := NewMockSessionUsecase(controller)
		diaryUsecase := NewMockDiaryUsecase(controller)
		foodUsecase := NewMockFoodUsecase(controller)
		authenticate := sessionUsecase.EXPECT().AuthenticateAccessToken(gomock.Any(), strings.Repeat("x", 43)).Return(authenticatedSessionID, nil)

		epochDay, err := diarydate.EpochDay(day)
		require.NoError(t, err)

		load := sessionUsecase.EXPECT().GetSession(gomock.Any(), access.ID).Return(access, nil).After(authenticate)
		diaryUsecase.EXPECT().SearchDiaryFoods(gomock.Any(), diary.SearchDiaryFoodsRequest{
			Session: access,
			Day:     day,
			Query:   "Burger",
		}).Return(diary.SearchDiaryFoodsResponse{}, nil).After(load)
		foodUsecase.EXPECT().SearchCustomFoods(gomock.Any(), food.SearchCustomFoodsRequest{
			Session: access,
			Day:     epochDay,
			Query:   "Burger",
		}).Return(nil, nil).After(load)

		app := New(Config{PublicURL: testIssuer}, nil, diaryUsecase, foodUsecase, sessionUsecase)
		serveTestMCPRequest(t, app, "tools/call", `{"name":"search_foods","arguments":{"day":"2026-12-04","query":"Burger"}}`)
		requireToolCounter(t, app, "search_foods", "success", 1)
	})

	t.Run("write", func(t *testing.T) {
		controller := gomock.NewController(t)
		sessionUsecase := NewMockSessionUsecase(controller)
		diaryUsecase := NewMockDiaryUsecase(controller)
		authenticate := sessionUsecase.EXPECT().AuthenticateAccessToken(gomock.Any(), strings.Repeat("x", 43)).Return(authenticatedSessionID, nil)

		unlocks := 0
		unlock := func() { unlocks++ }
		gomock.InOrder(
			authenticate,
			sessionUsecase.EXPECT().AcquireWriteLock(gomock.Any(), access.ID).Return(unlock, nil),
			sessionUsecase.EXPECT().GetSession(gomock.Any(), access.ID).Return(access, nil),
			diaryUsecase.EXPECT().DeleteDiaryEntry(gomock.Any(), diary.DeleteDiaryEntryRequest{
				Session: access,
				EntryID: 7,
				Day:     day,
			}).DoAndReturn(func(context.Context, diary.DeleteDiaryEntryRequest) (bool, error) {
				require.Zero(t, unlocks)

				return true, nil
			}),
		)

		app := New(Config{PublicURL: testIssuer}, nil, diaryUsecase, nil, sessionUsecase)
		serveTestMCPRequest(t, app, "tools/call", deleteEntryArguments)
		require.Equal(t, 1, unlocks)
		requireToolCounter(t, app, "delete_diary_entry", "success", 1)
	})

	t.Run("session load fails", func(t *testing.T) {
		controller := gomock.NewController(t)
		sessionUsecase := NewMockSessionUsecase(controller)
		diaryUsecase := NewMockDiaryUsecase(controller)
		authenticate := sessionUsecase.EXPECT().AuthenticateAccessToken(gomock.Any(), strings.Repeat("x", 43)).Return(authenticatedSessionID, nil)

		unlocks := 0
		unlock := func() { unlocks++ }
		gomock.InOrder(
			authenticate,
			sessionUsecase.EXPECT().AcquireWriteLock(gomock.Any(), access.ID).Return(unlock, nil),
			sessionUsecase.EXPECT().GetSession(gomock.Any(), access.ID).Return(session.Session{}, session.ErrCookieUnavailable),
			sessionUsecase.EXPECT().CreateCookieUpdateToken(gomock.Any(), access.ID).DoAndReturn(func(context.Context, uuid.UUID) (string, error) {
				require.Zero(t, unlocks)

				return "test-refresh-link", nil
			}),
		)

		app := New(Config{PublicURL: testIssuer}, nil, diaryUsecase, nil, sessionUsecase)
		serveTestMCPRequest(t, app, "tools/call", deleteEntryArguments)
		require.Equal(t, 1, unlocks)
		requireToolCounter(t, app, "delete_diary_entry", "request_error", 1)
	})

	t.Run("lock busy", func(t *testing.T) {
		controller := gomock.NewController(t)
		sessionUsecase := NewMockSessionUsecase(controller)
		diaryUsecase := NewMockDiaryUsecase(controller)
		authenticate := sessionUsecase.EXPECT().AuthenticateAccessToken(gomock.Any(), strings.Repeat("x", 43)).Return(authenticatedSessionID, nil)

		sessionUsecase.EXPECT().AcquireWriteLock(gomock.Any(), access.ID).Return(nil, context.DeadlineExceeded).After(authenticate)

		app := New(Config{PublicURL: testIssuer}, nil, diaryUsecase, nil, sessionUsecase)
		serveTestMCPRequest(t, app, "tools/call", deleteEntryArguments)
		requireToolCounter(t, app, "delete_diary_entry", "internal_error", 1)
	})
}

func serveTestMCPRequest(t *testing.T, app http.Handler, method string, params string) {
	t.Helper()

	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":%s}`, method, params)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))

	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, response.Body.String(), testMCPAuthCookie)
}

func requireToolCounter(t *testing.T, app http.Handler, tool, outcome string, count int) {
	t.Helper()
	response := httptest.NewRecorder()
	app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), fmt.Sprintf("fatsecret_mcp_tool_calls_total{status=%q,tool=%q} %d\n", outcome, tool, count))
}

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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/domain/diary"
	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/session"
	"fatsecret-mcp/internal/utils/fatsecretcookie"
	"fatsecret-mcp/internal/utils/foodfields"
	"fatsecret-mcp/internal/utils/requesterror"
)

var authenticatedSessionID = uuid.MustParse("9dd4686a-b666-45df-affa-3439e79c81ed")

type testSessionUsecase struct {
	sessionUsecase
}

func (testSessionUsecase) AuthenticateAccessToken(context.Context, string) (uuid.UUID, error) {
	return authenticatedSessionID, nil
}

func (testSessionUsecase) GetSession(_ context.Context, id uuid.UUID) (session.Session, error) {
	return session.Session{ID: id, AuthCookie: "fake-auth-ticket"}, nil
}

func (testSessionUsecase) AcquireWriteLock(context.Context, uuid.UUID) (func(), error) {
	return func() {}, nil
}

type observedSession struct {
	testSessionUsecase
	events  []string
	loadErr error
	lockErr error
}

func (s *observedSession) GetSession(ctx context.Context, id uuid.UUID) (session.Session, error) {
	s.events = append(s.events, "load")
	if s.loadErr != nil {
		return session.Session{}, fmt.Errorf("test session load: %w", s.loadErr)
	}

	return s.testSessionUsecase.GetSession(ctx, id)
}

func (s *observedSession) AcquireWriteLock(context.Context, uuid.UUID) (func(), error) {
	s.events = append(s.events, "lock")
	if s.lockErr != nil {
		return nil, fmt.Errorf("test session lock: %w", s.lockErr)
	}

	return func() { s.events = append(s.events, "unlock") }, nil
}

func (s *observedSession) CreateCookieUpdateToken(context.Context, uuid.UUID) (string, error) {
	s.events = append(s.events, "create cookie update link")

	return "test-refresh-link", nil
}

func TestMCPToolSessionMiddleware(t *testing.T) {

	for _, tc := range []struct {
		name    string
		method  string
		params  string
		loadErr error
		lockErr error
		want    []string
		tool    string
		outcome string
	}{
		{name: "unknown tool", method: "tools/call", params: `{"name":"arbitrary-user-input","arguments":{}}`, tool: "undispatched", outcome: "request_error"},
		{name: "discovery", method: "tools/list", params: "{}"},
		{name: "read", tool: "search_foods", outcome: "success", method: "tools/call", params: `{"name":"search_foods","arguments":{"day":"2026-12-04","query":"Burger"}}`, want: []string{"load", "search"}},
		{name: "write", tool: "delete_diary_entry", outcome: "success", method: "tools/call", params: `{"name":"delete_diary_entry","arguments":{"day":"2026-12-04","entry_id":7}}`, want: []string{"lock", "load", "delete", "unlock"}},
		{name: "session load fails", tool: "delete_diary_entry", outcome: "request_error", method: "tools/call", params: `{"name":"delete_diary_entry","arguments":{"day":"2026-12-04","entry_id":7}}`, loadErr: session.ErrCookieUnavailable, want: []string{"lock", "load", "create cookie update link", "unlock"}},
		{name: "lock busy", tool: "delete_diary_entry", outcome: "internal_error", method: "tools/call", params: `{"name":"delete_diary_entry","arguments":{"day":"2026-12-04","entry_id":7}}`, lockErr: context.DeadlineExceeded, want: []string{"lock"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionUsecase := &observedSession{loadErr: tc.loadErr, lockErr: tc.lockErr}
			diaryUsecase := testDiaryUsecase{
				searchDiaryFoods: func(input diary.SearchDiaryFoodsRequest) diary.SearchDiaryFoodsResponse {
					require.Equal(t, fatsecretcookie.Auth("fake-auth-ticket"), input.Session.AuthCookie)
					sessionUsecase.events = append(sessionUsecase.events, "search")

					return diary.SearchDiaryFoodsResponse{}
				},
				deleteDiaryEntry: func(input diary.DeleteDiaryEntryRequest) bool {
					require.Equal(t, authenticatedSessionID, input.Session.ID)
					sessionUsecase.events = append(sessionUsecase.events, "delete")

					return true
				},
			}
			foodUsecase := testFoodUsecase{searchCustomFoods: func(food.SearchCustomFoodsRequest) []food.FoodItem { return nil }}
			handler := New(Config{PublicURL: testIssuer}, nil, diaryUsecase, foodUsecase, sessionUsecase)
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":%s}`, tc.method, tc.params)
			request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))

			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, tc.want, sessionUsecase.events)
			if tc.tool != "" {
				requireToolCounter(t, handler, tc.tool, tc.outcome, 1)
			}
			require.NotContains(t, response.Body.String(), "fake-auth-ticket")
		})
	}
}

type testDiaryUsecase struct {
	diaryUsecase
	createDiaryEntry func(context.Context, diary.CreateDiaryEntryRequest) diary.CreateDiaryEntryResponse
	updateDiaryEntry func(diary.UpdateDiaryEntryRequest) diary.DiaryEntry
	deleteDiaryEntry func(diary.DeleteDiaryEntryRequest) bool

	searchDiaryFoods func(diary.SearchDiaryFoodsRequest) diary.SearchDiaryFoodsResponse
}

func (u testDiaryUsecase) CreateDiaryEntry(ctx context.Context, input diary.CreateDiaryEntryRequest) (diary.CreateDiaryEntryResponse, error) {
	return u.createDiaryEntry(ctx, input), nil
}

func (u testDiaryUsecase) UpdateDiaryEntry(_ context.Context, input diary.UpdateDiaryEntryRequest) (diary.DiaryEntry, error) {
	return u.updateDiaryEntry(input), nil
}

type testFoodUsecase struct {
	foodUsecase
	searchCustomFoods func(food.SearchCustomFoodsRequest) []food.FoodItem
	listPortions      func(food.ListPortionsRequest) []food.Portion
	updateCustomFood  func(food.UpdateCustomFoodRequest) food.CustomFoodDetails
	deleteCustomFood  func(food.DeleteCustomFoodRequest) bool
}

func (u testFoodUsecase) SearchCustomFoods(_ context.Context, request food.SearchCustomFoodsRequest) ([]food.FoodItem, error) {
	return u.searchCustomFoods(request), nil
}

func (u testFoodUsecase) ListPortions(_ context.Context, request food.ListPortionsRequest) ([]food.Portion, error) {
	return u.listPortions(request), nil
}

func (u testFoodUsecase) DeleteCustomFood(_ context.Context, input food.DeleteCustomFoodRequest) (bool, error) {
	return u.deleteCustomFood(input), nil
}

func (u testFoodUsecase) UpdateCustomFood(_ context.Context, input food.UpdateCustomFoodRequest) (food.CustomFoodDetails, error) {
	return u.updateCustomFood(input), nil
}

func (u testDiaryUsecase) DeleteDiaryEntry(_ context.Context, input diary.DeleteDiaryEntryRequest) (bool, error) {
	return u.deleteDiaryEntry(input), nil
}

func (u testDiaryUsecase) SearchDiaryFoods(_ context.Context, input diary.SearchDiaryFoodsRequest) (diary.SearchDiaryFoodsResponse, error) {
	return u.searchDiaryFoods(input), nil
}

func TestMCPToolSchemas(t *testing.T) {
	handler := New(Config{PublicURL: testIssuer}, nil, testDiaryUsecase{}, nil, testSessionUsecase{})
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`,
	))
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, "tools/list response: %s", response.Body.String())

	var result struct {
		Result struct {
			Tools []struct {
				Name        string
				Annotations struct {
					ReadOnlyHint    bool  `json:"readOnlyHint"`
					DestructiveHint *bool `json:"destructiveHint"`
				}
				OutputSchema json.RawMessage
				InputSchema  struct {
					Properties map[string]json.RawMessage
					Required   []string
				}
			}
		}
	}
	err := json.Unmarshal(response.Body.Bytes(), &result)
	require.NoError(t, err)

	fields := []string{"brand", "brand_type", "sharing", "serving_amount", "serving_unit", "saturated_fat", "trans_fat", "polyunsaturated_fat", "monounsaturated_fat", "cholesterol", "sodium", "fiber", "sugar", "added_sugars", "vitamin_d", "vitamin_d_unit", "calcium", "calcium_unit", "iron", "iron_unit", "potassium", "potassium_unit", "vitamin_a", "vitamin_c", "tags", "notes"}
	toolNames := make([]string, 0, len(result.Result.Tools))
	for _, tool := range result.Result.Tools {
		toolNames = append(toolNames, tool.Name)
		switch tool.Name {
		case "create_diary_entry":
			assert.ElementsMatch(t, []string{"name", "meal", "day"}, tool.InputSchema.Required)
			for _, field := range []string{"food_id", "portion_id", "amount", "custom_food"} {
				assert.Contains(t, tool.InputSchema.Properties, field)
			}
			for _, field := range fields {
				assert.Contains(t, string(tool.InputSchema.Properties["custom_food"]), strconv.Quote(field))
			}
		case "list_diary_entries":
			for _, field := range []string{"portion", "calories", "fat", "carbs", "protein"} {
				assert.Contains(t, string(tool.OutputSchema), strconv.Quote(field))
			}
		case "search_foods":
			assert.Contains(t, string(tool.OutputSchema), strconv.Quote("brand"))
			assert.ElementsMatch(t, []string{"query", "day"}, tool.InputSchema.Required)
			assert.True(t, tool.Annotations.ReadOnlyHint)
		case "update_diary_entry", "delete_diary_entry":
			assert.ElementsMatch(t, []string{"entry_id", "day"}, tool.InputSchema.Required)
			require.NotNil(t, tool.Annotations.DestructiveHint)
			assert.True(t, *tool.Annotations.DestructiveHint)
		case "update_custom_food", "delete_custom_food":
			if tool.Name == "update_custom_food" {
				for _, field := range fields {
					assert.Contains(t, tool.InputSchema.Properties, field)
					assert.Contains(t, string(tool.OutputSchema), strconv.Quote(field))
				}
			}
			assert.ElementsMatch(t, []string{"food_id", "day"}, tool.InputSchema.Required)
			require.NotNil(t, tool.Annotations.DestructiveHint)
			assert.True(t, *tool.Annotations.DestructiveHint)

		}
	}

	assert.ElementsMatch(t, []string{
		"create_diary_entry",
		"search_foods",
		"list_diary_entries",
		"update_diary_entry",
		"delete_diary_entry",
		"update_custom_food",
		"delete_custom_food",
		"get_cookie_update_link",
	}, toolNames)
}

func TestMCPCreateDiaryEntry(t *testing.T) {
	const arguments = `{"food_id":42,"name":"Burger","meal":"dinner","amount":2,"portion_id":3,"day":"2026-12-04"}`
	const responseJSON = `{"status":"logged","food_id":42,"day":"2026-12-04","meal":"dinner","entry":{"entry_id":7,"food_id":42,"name":"Burger","meal":"dinner","amount":2,"portion_id":3,"day":"2026-12-04"}}`

	diaryUsecase := testDiaryUsecase{
		createDiaryEntry: func(ctx context.Context, input diary.CreateDiaryEntryRequest) diary.CreateDiaryEntryResponse {
			require.Equal(t, authenticatedSessionID, input.Session.ID)
			require.Equal(t, fatsecretcookie.Auth("fake-auth-ticket"), input.Session.AuthCookie)
			deadline, ok := ctx.Deadline()
			assert.True(t, ok)
			assert.WithinDuration(t, time.Now().Add(10*time.Second), deadline, time.Second)

			portionID := int64(3)
			assert.Equal(t, diary.CreateDiaryEntryRequest{Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"},
				FoodID:    42,
				Name:      "Burger",
				Meal:      "dinner",
				Amount:    2,
				PortionID: &portionID,
				Day:       "2026-12-04",
			}, input)

			entry := diary.DiaryEntry{
				EntryID:   7,
				FoodID:    input.FoodID,
				Name:      input.Name,
				Day:       input.Day,
				Meal:      input.Meal,
				Amount:    input.Amount,
				PortionID: portionID,
			}

			return diary.CreateDiaryEntryResponse{
				Status: "logged",
				FoodID: entry.FoodID,
				Meal:   entry.Meal,
				Day:    entry.Day,
				Entry:  &entry,
			}
		},
	}
	handler := New(Config{PublicURL: testIssuer, MCPOperationTimeout: 10 * time.Second}, nil, diaryUsecase, nil, testSessionUsecase{})
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_diary_entry","arguments":`+arguments+`}}`,
	))
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())

	var envelope struct {
		Result struct {
			StructuredContent json.RawMessage `json:"structuredContent"`
		}
	}
	err := json.Unmarshal(response.Body.Bytes(), &envelope)
	require.NoError(t, err)
	assert.JSONEq(t, responseJSON, string(envelope.Result.StructuredContent))
}

func TestMCPFoodAndDiaryOperations(t *testing.T) {
	const day = "2026-12-04"
	diaryUsecase := testDiaryUsecase{
		deleteDiaryEntry: func(input diary.DeleteDiaryEntryRequest) bool {
			assert.Equal(t, diary.DeleteDiaryEntryRequest{Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"}, Day: day, EntryID: 7}, input)

			return true
		},
		createDiaryEntry: func(_ context.Context, input diary.CreateDiaryEntryRequest) diary.CreateDiaryEntryResponse {
			assert.Equal(t, diary.CreateDiaryEntryRequest{Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"},
				Name: "Burger",
				Meal: "dinner",
				Day:  day,
				CustomFood: &food.CustomFood{
					Fields: foodfields.Details{
						BrandName: new("Burger Heroes"),
						Sharing:   new("private"),
						Tags:      []string{"meat_fish"},
					},
					Calories:       210,
					Fat:            5,
					Protein:        12,
					Carbs:          30,
					NutritionBasis: "estimated",
				},
			}, input)

			return diary.CreateDiaryEntryResponse{Status: "food_created", FoodID: 42, Detail: "Check portions"}
		},
		searchDiaryFoods: func(input diary.SearchDiaryFoodsRequest) diary.SearchDiaryFoodsResponse {
			assert.Equal(t, diary.SearchDiaryFoodsRequest{Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"}, Day: day, Query: "Burger"}, input)

			return diary.SearchDiaryFoodsResponse{Foods: []food.FoodItem{
				{FoodID: 42, Name: "Burger"},
				{FoodID: 43, Name: "BURGER"},
				{FoodID: 45, Name: "Large burger"},
				{FoodID: 46, Name: "Double burger"},
				{FoodID: 47, Name: "Triple burger"},
			}}
		},
		updateDiaryEntry: func(input diary.UpdateDiaryEntryRequest) diary.DiaryEntry {
			amount := 2.0
			assert.Equal(t, diary.UpdateDiaryEntryRequest{Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"},
				Day:     day,
				EntryID: 7,
				Amount:  &amount,
			}, input)

			return diary.DiaryEntry{
				EntryID:   7,
				FoodID:    42,
				Name:      "Burger",
				Day:       day,
				Meal:      "dinner",
				Amount:    amount,
				PortionID: 3,
			}
		},
	}
	foodUsecase := testFoodUsecase{
		searchCustomFoods: func(request food.SearchCustomFoodsRequest) []food.FoodItem {
			assert.Equal(t, authenticatedSessionID, request.Session.ID)
			assert.Equal(t, "Burger", request.Query)

			return []food.FoodItem{{FoodID: 44, Name: "Mini burger"}, {FoodID: 42, Name: "Burger"}}
		},
		listPortions: func(request food.ListPortionsRequest) []food.Portion {
			return []food.Portion{{ID: request.FoodID * 10, Label: "serving"}}
		},
		deleteCustomFood: func(input food.DeleteCustomFoodRequest) bool {
			assert.Equal(t, food.DeleteCustomFoodRequest{
				Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"},
				FoodID:  42,
				Day:     day,
			}, input)

			return true
		},
		updateCustomFood: func(input food.UpdateCustomFoodRequest) food.CustomFoodDetails {
			fat := 0.0
			assert.Equal(t, food.UpdateCustomFoodRequest{Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"},
				Day:    day,
				FoodID: 42,
				Fat:    &fat,
				Fields: foodfields.Details{Notes: new("Example"), VitaminC: new(2.5)},
			}, input)

			return food.CustomFoodDetails{
				FoodID:   42,
				Name:     "Burger",
				Serving:  "burger",
				Calories: 210,
				Protein:  12,
				Fat:      fat,
				Carbs:    30,
			}
		},
	}

	handler := New(Config{PublicURL: testIssuer}, nil, diaryUsecase, foodUsecase, testSessionUsecase{})
	tests := []struct {
		toolName  string
		arguments string
		response  string
	}{
		{
			toolName:  "search_foods",
			arguments: `{"query":"Burger","day":"2026-12-04"}`,
			response:  `{"foods":[{"food_id":42,"name":"Burger","source":"custom","portions":[{"id":420,"label":"serving","grams":false}]},{"food_id":43,"name":"BURGER","source":"history","portions":[{"id":430,"label":"serving","grams":false}]},{"food_id":44,"name":"Mini burger","source":"custom","portions":[{"id":440,"label":"serving","grams":false}]},{"food_id":45,"name":"Large burger","source":"history","portions":[{"id":450,"label":"serving","grams":false}]},{"food_id":46,"name":"Double burger","source":"history","portions":[{"id":460,"label":"serving","grams":false}]}],"has_more":true}`,
		},
		{
			toolName:  "create_diary_entry",
			arguments: `{"day":"2026-12-04","meal":"dinner","name":"Burger","custom_food":{"calories":210,"fat":5,"protein":12,"carbs":30,"nutrition_basis":"estimated","brand":"Burger Heroes","sharing":"private","tags":["meat_fish"]}}`,
			response:  `{"status":"food_created","food_id":42,"detail":"Check portions"}`,
		},
		{
			toolName:  "update_diary_entry",
			arguments: `{"day":"2026-12-04","entry_id":7,"amount":2}`,
			response:  `{"entry_id":7,"food_id":42,"name":"Burger","meal":"dinner","day":"2026-12-04","amount":2,"portion_id":3}`,
		},
		{
			toolName:  "update_custom_food",
			arguments: `{"day":"2026-12-04","food_id":42,"fat":0,"notes":"Example","vitamin_c":2.5}`,
			response:  `{"food_id":42,"name":"Burger","serving":"burger","calories":210,"protein":12,"fat":0,"carbs":30}`,
		},
		{
			toolName:  "delete_custom_food",
			arguments: `{"day":"2026-12-04","food_id":42}`,
			response:  `{"deleted":true}`,
		},
		{
			toolName:  "delete_diary_entry",
			arguments: `{"day":"2026-12-04","entry_id":7}`,
			response:  `{"deleted":true}`,
		},
	}

	for _, test := range tests {
		t.Run(test.toolName, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + test.toolName + `","arguments":` + test.arguments + `}}`
			request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))

			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())

			var envelope struct {
				Result struct {
					StructuredContent json.RawMessage `json:"structuredContent"`
				}
			}
			err := json.Unmarshal(response.Body.Bytes(), &envelope)
			require.NoError(t, err)
			assert.JSONEq(t, test.response, string(envelope.Result.StructuredContent))
		})
	}
}

func TestMCPCreateDiaryEntryReturnsAvailablePortions(t *testing.T) {
	diaryUsecase := testDiaryUsecase{
		createDiaryEntry: func(_ context.Context, input diary.CreateDiaryEntryRequest) diary.CreateDiaryEntryResponse {
			require.EqualValues(t, 42, input.FoodID)
			require.Nil(t, input.PortionID)
			require.Zero(t, input.Amount)

			return diary.CreateDiaryEntryResponse{
				Status: "portion_required",
				FoodID: 42,
				Portions: []food.Portion{
					{ID: 1, Label: "serving"},
					{ID: 2, Label: "grams", Grams: true},
				},
			}
		},
	}
	handler := New(Config{PublicURL: testIssuer}, nil, diaryUsecase, nil, testSessionUsecase{})
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_diary_entry","arguments":{"name":"Burger","day":"2026-12-04","meal":"dinner","food_id":42}}}`
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var envelope struct {
		Result struct {
			StructuredContent json.RawMessage `json:"structuredContent"`
		}
	}
	err := json.Unmarshal(response.Body.Bytes(), &envelope)
	require.NoError(t, err)
	requireToolCounter(t, handler, "create_diary_entry", "partial", 1)
	require.JSONEq(t, `{"status":"portion_required","food_id":42,"portions":[{"id":1,"label":"serving","grams":false},{"id":2,"label":"grams","grams":true}]}`, string(envelope.Result.StructuredContent))
}

func TestMCPCreateDiaryEntryRejectsAmbiguousInputs(t *testing.T) {
	handler := New(Config{PublicURL: testIssuer}, nil, nil, nil, testSessionUsecase{})
	for _, fields := range []string{
		"",
		`,"portion_id":3`,
		`,"food_id":42,"portion_id":3,"amount":0`,
		`,"food_id":42,"portion_id":3,"custom_food":{"calories":9,"protein":0,"fat":1,"carbs":0,"nutrition_basis":"estimated"}`,
		`,"custom_food":{"calories":9,"nutrition_basis":"estimated"}`,
	} {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_diary_entry","arguments":{"name":"Burger","day":"2026-12-04","meal":"dinner"` + fields + `}}}`
		request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))

		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		var envelope struct {
			Result struct{ IsError bool }
			Error  *struct{ Code int }
		}
		err := json.Unmarshal(response.Body.Bytes(), &envelope)
		require.NoError(t, err)
		assert.True(t, envelope.Result.IsError || envelope.Error != nil, response.Body.String())
	}

	requireToolCounter(t, handler, "create_diary_entry", "request_error", 5)
}

type testPostgresHealth struct {
	ping func(context.Context) error
}

func (s testPostgresHealth) Ping(ctx context.Context) error {
	return s.ping(ctx)
}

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
			postgresHealth := testPostgresHealth{ping: func(ctx context.Context) error {
				_, bounded := ctx.Deadline()
				assert.True(t, bounded)

				return testCase.pingError
			}}
			handler := New(Config{PublicURL: testIssuer, PostgresHealthTimeout: time.Second}, postgresHealth, nil, nil, nil)
			request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			assert.Equal(t, testCase.wantStatus, response.Code)
			assert.NotContains(t, response.Body.String(), "deadline exceeded")
		})
	}
}

const testDiaryCookieHeader = "Cookie: ASP.NET_SessionId=test-session; .FSASPXAUTH=valid-test-cookie; locale=en"

const testIssuer = "https://fatsecret-mcp.example.com"

type oauthSessionUsecase struct {
	testSessionUsecase
	usedRefreshLink bool
	removedCookie   bool
}

func (u *oauthSessionUsecase) AuthenticateAccessToken(_ context.Context, token string) (uuid.UUID, error) {
	if token != strings.Repeat("x", 43) {
		return uuid.Nil, nil
	}

	return authenticatedSessionID, nil
}

func (u *oauthSessionUsecase) RegisterClient(_ context.Context, input session.RegisterClientRequest) (session.RegisterClientResponse, error) {
	return session.RegisterClientResponse{
		ClientID:                "test-client",
		RedirectURIs:            input.RedirectURIs,
		TokenEndpointAuthMethod: input.TokenEndpointAuthMethod,
	}, nil
}

func (u *oauthSessionUsecase) BeginAuthorization(_ context.Context, input session.BeginAuthorizationRequest) (string, error) {
	if input.ClientID != "client" || input.Resource != testIssuer+"/mcp" {
		return "", session.ErrInvalidRequest
	}

	return "test-interaction", nil
}

func (u *oauthSessionUsecase) CompleteAuthorization(_ context.Context, request session.CompleteAuthorizationRequest) (session.CompleteAuthorizationResponse, error) {
	if request.InteractionToken != "test-interaction" || request.CookieInput != testDiaryCookieHeader {
		return session.CompleteAuthorizationResponse{}, session.ErrInvalidCookie
	}

	return session.CompleteAuthorizationResponse{
		Code:        "test-code",
		RedirectURI: "https://chatgpt.com/connector_platform_oauth_redirect",
		State:       "test&state",
	}, nil
}

func (u *oauthSessionUsecase) CreateCookieUpdateToken(context.Context, uuid.UUID) (string, error) {
	return "test-refresh-link", nil
}

func (u *oauthSessionUsecase) CheckCookieUpdateToken(_ context.Context, refreshToken string) (bool, error) {
	return refreshToken == "test-refresh-link" && !u.usedRefreshLink, nil
}

func (u *oauthSessionUsecase) UpdateCookie(_ context.Context, request session.UpdateCookieRequest) error {
	if request.UpdateToken != "test-refresh-link" || u.usedRefreshLink {
		return session.ErrInvalidCookieUpdateToken
	}
	if !request.RemoveCookie && request.CookieInput != testDiaryCookieHeader {
		return session.ErrInvalidCookie
	}

	u.usedRefreshLink = true
	u.removedCookie = request.RemoveCookie

	return nil
}

type expiredDiaryUsecase struct {
	diaryUsecase
}

func (expiredDiaryUsecase) ListDiaryEntries(context.Context, diary.ListDiaryEntriesRequest) (diary.ListDiaryEntriesResponse, error) {
	return diary.ListDiaryEntriesResponse{}, fmt.Errorf("list diary: %w", session.ErrCookieExpired)
}

func TestMCPAuthorizationDiscovery(t *testing.T) {
	handler := New(Config{PublicURL: testIssuer + "/mcp"}, nil, nil, nil, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.Equal(t, `Bearer resource_metadata="`+testIssuer+resourceMetadataPath+`"`, response.Header().Get("WWW-Authenticate"))

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, resourceMetadataPath, nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{
		"resource":"`+testIssuer+`/mcp",
		"authorization_servers":["`+testIssuer+`"],
		"bearer_methods_supported":["header"],
		"scopes_supported":["fatsecret:diary","offline_access"]
	}`, response.Body.String())

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), `"registration_endpoint":"`+testIssuer+`/register"`)
	assert.Contains(t, response.Body.String(), `"code_challenge_methods_supported":["S256"]`)

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodHead, resourceMetadataPath, nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Empty(t, response.Body.String())
}

func TestOAuthRegistrationBindsOneJSONRequest(t *testing.T) {
	handler := New(Config{PublicURL: testIssuer}, nil, nil, nil, &oauthSessionUsecase{})
	const metadata = `{"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"token_endpoint_auth_method":"none","client_name":"ChatGPT"}`
	tests := []struct {
		name       string
		body       string
		statusCode int
	}{
		{
			name:       "valid metadata with an extension",
			body:       metadata,
			statusCode: http.StatusCreated,
		},
		{
			name:       "second JSON value",
			body:       metadata + "{}",
			statusCode: http.StatusBadRequest,
		},
		{
			name:       "body over limit",
			body:       metadata + strings.Repeat(" ", oauthMaxBody),
			statusCode: http.StatusBadRequest,
		},
		{
			name:       "empty body",
			statusCode: http.StatusBadRequest,
		},
		{
			name:       "null metadata",
			body:       "null",
			statusCode: http.StatusBadRequest,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			require.Equal(t, test.statusCode, response.Code, response.Body.String())
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			if test.statusCode == http.StatusCreated {
				assert.JSONEq(t, `{
					"client_id":"test-client",
					"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],
					"token_endpoint_auth_method":"none",
					"grant_types":["authorization_code","refresh_token"],
					"response_types":["code"]
				}`, response.Body.String())
				return
			}

			assert.JSONEq(t, `{"error":"invalid_client_metadata"}`, response.Body.String())
		})
	}
}

func TestOAuthCookieSubmission(t *testing.T) {
	handler := New(Config{PublicURL: testIssuer}, nil, nil, nil, &oauthSessionUsecase{})
	query := url.Values{
		"client_id": {"client"},
		"resource":  {testIssuer + "/mcp"},
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/authorize?"+query.Encode(), nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), `name="interaction_token" value="test-interaction"`)
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))

	form := url.Values{
		"interaction_token": {"test-interaction"},
		"cookie_header":     {"invalid-test-cookie"},
	}
	response = submitSessionForm(handler, "/authorize", form)
	require.Equal(t, http.StatusUnprocessableEntity, response.Code)
	assert.Contains(t, response.Body.String(), `name="interaction_token" value="test-interaction"`)
	assert.NotContains(t, response.Body.String(), "invalid-test-cookie")

	form.Set("cookie_header", testDiaryCookieHeader)
	response = submitSessionForm(handler, "/authorize", form)
	require.Equal(t, http.StatusSeeOther, response.Code)
	assert.Equal(t, "https://chatgpt.com/connector_platform_oauth_redirect?code=test-code&state=test%26state", response.Header().Get("Location"))
	assert.NotContains(t, response.Body.String(), "valid-test-cookie")
}

func TestMCPExpiredSessionRefresh(t *testing.T) {
	handler := New(Config{PublicURL: testIssuer}, nil, expiredDiaryUsecase{}, nil, &oauthSessionUsecase{})
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_diary_entries","arguments":{"day":"2026-12-04"}}}`,
	))
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))

	const path = "/session/test-refresh-link"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), `"isError":true`)
	assert.Contains(t, response.Body.String(), testIssuer+path)

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Equal(t, "no-referrer", response.Header().Get("Referrer-Policy"))

	form := url.Values{"cookie_header": {"invalid-test-cookie"}}
	response = submitSessionForm(handler, path, form)
	require.Equal(t, http.StatusUnprocessableEntity, response.Code)
	assert.NotContains(t, response.Body.String(), "invalid-test-cookie")

	form.Set("cookie_header", testDiaryCookieHeader)
	response = submitSessionForm(handler, path, form)
	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), "FatSecret session updated")

	response = submitSessionForm(handler, path, form)
	require.Equal(t, http.StatusGone, response.Code)
}

func TestMCPRequestedCookieLinkSupportsSignOut(t *testing.T) {
	sessionUsecase := &oauthSessionUsecase{}
	handler := New(Config{PublicURL: testIssuer}, nil, nil, nil, sessionUsecase)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_cookie_update_link","arguments":{}}}`,
	))
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Content-Type", "application/json")

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, request.Clone(request.Context()))
	require.Equal(t, http.StatusUnauthorized, unauthorized.Code)

	request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	const path = "/session/test-refresh-link"
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), testIssuer+path)
	assert.NotContains(t, response.Body.String(), `"isError":true`)

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), "Remove cookie and sign out")
	assert.False(t, sessionUsecase.removedCookie)

	form := url.Values{"action": {"remove"}}
	response = submitSessionForm(handler, path, form)
	require.Equal(t, http.StatusOK, response.Code)
	assert.Contains(t, response.Body.String(), "Signed out of FatSecret in ChatGPT")
	assert.True(t, sessionUsecase.removedCookie)

	response = submitSessionForm(handler, path, form)
	require.Equal(t, http.StatusGone, response.Code)
}

func submitSessionForm(
	handler http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", testIssuer)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	return response
}

type failingDiary struct {
	diaryUsecase
	result diary.CreateDiaryEntryResponse
	err    error
}

func (d failingDiary) CreateDiaryEntry(context.Context, diary.CreateDiaryEntryRequest) (diary.CreateDiaryEntryResponse, error) {
	return d.result, d.err
}

func requireToolCounter(t *testing.T, app http.Handler, tool, outcome string, count int) {
	t.Helper()
	response := httptest.NewRecorder()
	app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), fmt.Sprintf("fatsecret_mcp_tool_calls_total{outcome=%q,tool=%q} %d\n", outcome, tool, count))
}

func TestMCPPublicErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cause   error
		partial diary.CreateDiaryEntryResponse
		public  string
		logged  bool
		outcome string
	}{
		{name: "request", outcome: "request_error", cause: requesterror.Message("choose a valid portion"), public: "choose a valid portion"},
		{name: "internal", outcome: "internal_error", cause: context.DeadlineExceeded, public: internalErrorMessage, logged: true},
		{name: "partial", outcome: "internal_error", cause: context.DeadlineExceeded, partial: diary.CreateDiaryEntryResponse{Status: "food_created", FoodID: 42}, public: internalErrorMessage, logged: true},
		{name: "uncertain write", outcome: "unconfirmed", cause: diary.ErrWriteUnconfirmed, public: diary.ErrWriteUnconfirmed.Error(), logged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			app := New(Config{PublicURL: testIssuer}, nil, failingDiary{
				result: tc.partial,
				err:    fmt.Errorf("private-diagnostic: %w", tc.cause),
			}, nil, testSessionUsecase{})
			request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_diary_entry","arguments":{"day":"2026-03-01","meal":"dinner","name":"Burger","food_id":42,"portion_id":1}}}`))
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 43))
			response := httptest.NewRecorder()
			app.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code)
			require.Contains(t, response.Body.String(), tc.public)
			require.NotContains(t, response.Body.String(), "private-diagnostic")
			if tc.partial.FoodID != 0 {
				require.Contains(t, response.Body.String(), `"food_id":42`)
				require.Contains(t, response.Body.String(), "food_created")
			}
			requireToolCounter(t, app, "create_diary_entry", tc.outcome, 1)
			require.Equal(t, tc.logged, strings.Contains(logs.String(), "private-diagnostic"))
		})
	}
}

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

func TestHTTPAccessLog(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	app := New(Config{PublicURL: testIssuer}, nil, nil, nil, &oauthSessionUsecase{})
	validBearer := strings.Repeat("x", 43)
	invalidBearer := strings.Repeat("z", 43)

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
			require.Contains(t, access, "duration")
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

type tokenSession struct {
	sessionUsecase
	exchange func(session.ExchangeTokenRequest) (session.ExchangeTokenResponse, error)
}

func (s tokenSession) ExchangeToken(_ context.Context, input session.ExchangeTokenRequest) (session.ExchangeTokenResponse, error) {
	return s.exchange(input)
}

func TestOAuthTokenEndpointAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name, form, basicUser, basicSecret string
		method                             string
		cause                              error
		status                             int
		oauthError                         string
	}{
		{"public", "client_id=test-client", "", "", "none", nil, 200, ""},
		{"secret in body", "client_id=test-client&client_secret=test-secret", "", "", "client_secret_post", session.ErrInvalidClient, 400, "invalid_client"},
		{"basic challenge", "", "test-client", "test-secret", "client_secret_basic", session.ErrInvalidClient, 401, "invalid_client"},
		{"mixed credentials", "client_id=test-client", "test-client", "test-secret", "", nil, 400, "invalid_request"},
		{"duplicate client", "client_id=first&client_id=second", "", "", "", nil, 400, "invalid_request"},
		{"rejected grant", "client_id=test-client", "", "", "none", session.ErrInvalidGrant, 400, "invalid_grant"},
		{"invalid scope", "client_id=test-client", "", "", "none", session.ErrInvalidRequest, 400, "invalid_request"},
		{"unsupported grant", "client_id=test-client", "", "", "none", session.ErrUnsupportedGrantType, 400, "unsupported_grant_type"},
		{"internal error", "client_id=test-client", "", "", "none", errors.New("private diagnostic"), 503, "temporarily_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			app := New(Config{PublicURL: testIssuer}, nil, nil, nil, tokenSession{exchange: func(input session.ExchangeTokenRequest) (session.ExchangeTokenResponse, error) {
				calls++
				require.Equal(t, tc.method, input.AuthMethod)
				require.Equal(t, "test-client", input.ClientID)
				if tc.method == "none" {
					require.Empty(t, input.ClientSecret)
				} else {
					require.Equal(t, "test-secret", input.ClientSecret)
				}
				if tc.cause != nil {
					return session.ExchangeTokenResponse{}, tc.cause
				}
				return session.ExchangeTokenResponse{AccessToken: "issued-for-test", TokenType: "Bearer"}, nil
			}})
			request := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(tc.form))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if tc.basicUser != "" {
				request.SetBasicAuth(tc.basicUser, tc.basicSecret)
			}
			response := httptest.NewRecorder()
			app.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code)
			require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			if tc.method == "" {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			if tc.status == 401 {
				require.Equal(t, "Basic", response.Header().Get("WWW-Authenticate"))
			}
			if tc.oauthError != "" {
				require.JSONEq(t, fmt.Sprintf(`{"error":%q}`, tc.oauthError), response.Body.String())
			} else {
				var token oauthTokenResponse
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &token))
				require.Equal(t, "issued-for-test", token.AccessToken)
				require.Equal(t, "Bearer", token.TokenType)
			}
		})
	}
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

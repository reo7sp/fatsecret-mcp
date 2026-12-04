package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/domain/diary"
	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/session"
	"fatsecret-mcp/internal/utils/fatsecretcookie"
	"fatsecret-mcp/internal/utils/foodfields"
	"fatsecret-mcp/internal/utils/requesterror"
)

type testDiaryUsecase struct {
	diaryUsecase
	createDiaryEntry func(context.Context, diary.CreateDiaryEntryRequest) diary.CreateDiaryEntryResponse
	listDiaryEntries func(diary.ListDiaryEntriesRequest) diary.ListDiaryEntriesResponse
	updateDiaryEntry func(diary.UpdateDiaryEntryRequest) diary.DiaryEntry
	deleteDiaryEntry func(diary.DeleteDiaryEntryRequest) bool

	searchDiaryFoods func(diary.SearchDiaryFoodsRequest) diary.SearchDiaryFoodsResponse
}

func (u testDiaryUsecase) CreateDiaryEntry(ctx context.Context, input diary.CreateDiaryEntryRequest) (diary.CreateDiaryEntryResponse, error) {
	return u.createDiaryEntry(ctx, input), nil
}

func (u testDiaryUsecase) ListDiaryEntries(_ context.Context, input diary.ListDiaryEntriesRequest) (diary.ListDiaryEntriesResponse, error) {
	return u.listDiaryEntries(input), nil
}

func (u testDiaryUsecase) UpdateDiaryEntry(_ context.Context, input diary.UpdateDiaryEntryRequest) (diary.DiaryEntry, error) {
	return u.updateDiaryEntry(input), nil
}

func (u testDiaryUsecase) DeleteDiaryEntry(_ context.Context, input diary.DeleteDiaryEntryRequest) (bool, error) {
	return u.deleteDiaryEntry(input), nil
}

func (u testDiaryUsecase) SearchDiaryFoods(_ context.Context, input diary.SearchDiaryFoodsRequest) (diary.SearchDiaryFoodsResponse, error) {
	return u.searchDiaryFoods(input), nil
}

type testFoodUsecase struct {
	foodUsecase
	updateCustomFood func(food.UpdateCustomFoodRequest) food.CustomFoodDetails
	deleteCustomFood func(food.DeleteCustomFoodRequest) bool

	searchCustomFoods func(food.SearchCustomFoodsRequest) []food.FoodItem
	listPortions      func(food.ListPortionsRequest) []food.Portion
}

func (u testFoodUsecase) UpdateCustomFood(_ context.Context, input food.UpdateCustomFoodRequest) (food.CustomFoodDetails, error) {
	return u.updateCustomFood(input), nil
}

func (u testFoodUsecase) DeleteCustomFood(_ context.Context, input food.DeleteCustomFoodRequest) (bool, error) {
	return u.deleteCustomFood(input), nil
}

func (u testFoodUsecase) SearchCustomFoods(_ context.Context, request food.SearchCustomFoodsRequest) ([]food.FoodItem, error) {
	return u.searchCustomFoods(request), nil
}

func (u testFoodUsecase) ListPortions(_ context.Context, request food.ListPortionsRequest) ([]food.Portion, error) {
	return u.listPortions(request), nil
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
				Description string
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
			assert.Contains(t, tool.Description, "$brand $product_name")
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
			if tool.Name == "update_diary_entry" {
				assert.Contains(t, tool.Description, "Do not insert punctuation as a separator")
			}
			assert.ElementsMatch(t, []string{"entry_id", "day"}, tool.InputSchema.Required)
			require.NotNil(t, tool.Annotations.DestructiveHint)
			assert.True(t, *tool.Annotations.DestructiveHint)
		case "update_custom_food", "delete_custom_food":
			if tool.Name == "update_custom_food" {
				assert.Contains(t, tool.Description, "call this tool with sharing set to collaborative")
				assert.Contains(t, tool.Description, "in the same update")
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

func TestMCPFoodAndDiaryOperations(t *testing.T) {
	const day = "2026-12-04"
	diaryUsecase := testDiaryUsecase{
		deleteDiaryEntry: func(input diary.DeleteDiaryEntryRequest) bool {
			assert.Equal(t, diary.DeleteDiaryEntryRequest{Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"}, Day: day, EntryID: 7}, input)

			return true
		},
		createDiaryEntry: func(_ context.Context, input diary.CreateDiaryEntryRequest) diary.CreateDiaryEntryResponse {
			assert.Equal(t, diary.CreateDiaryEntryRequest{Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"},
				Name: "Burger Heroes Burger",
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
		listDiaryEntries: func(input diary.ListDiaryEntriesRequest) diary.ListDiaryEntriesResponse {
			assert.Equal(t, day, input.Day)

			return diary.ListDiaryEntriesResponse{
				Day: day,
				Entries: []diary.DiaryEntry{
					{
						EntryID:  12,
						Name:     "Bread",
						Day:      day,
						Meal:     "lunch",
						Portion:  "2 slices",
						Calories: new(120.0),
					},
					{
						EntryID: 13,
						FoodID:  53,
						Name:    "Soup",
						Day:     day,
						Meal:    "lunch",
						Amount:  1,
					},
				},
			}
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
			fields := foodfields.Details{
				BrandName: new("Burger Heroes"),
				Sharing:   new("collaborative"),
				VitaminC:  new(2.5),
				Notes:     new("Example"),
			}
			assert.Equal(t, food.UpdateCustomFoodRequest{Session: session.Session{ID: authenticatedSessionID, AuthCookie: "fake-auth-ticket"},
				Day:    day,
				FoodID: 42,
				Name:   new("Burger Heroes Burger"),
				Fat:    &fat,
				Fields: fields,
			}, input)

			return food.CustomFoodDetails{
				FoodID:   42,
				Name:     "Burger Heroes Burger",
				Serving:  "burger",
				Calories: 210,
				Protein:  12,
				Fat:      fat,
				Carbs:    30,
				Fields:   &fields,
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
			toolName:  "create_diary_entry",
			arguments: `{"day":"2026-12-04","meal":"dinner","name":"Burger Heroes Burger","custom_food":{"calories":210,"fat":5,"protein":12,"carbs":30,"nutrition_basis":"estimated","brand":"Burger Heroes","sharing":"private","tags":["meat_fish"]}}`,
			response:  `{"status":"food_created","food_id":42,"detail":"Check portions"}`,
		},
		{
			toolName:  "list_diary_entries",
			arguments: `{"day":"2026-12-04"}`,
			response:  `{"day":"2026-12-04","entries":[{"entry_id":12,"name":"Bread","day":"2026-12-04","meal":"lunch","portion":"2 slices","calories":120},{"entry_id":13,"food_id":53,"name":"Soup","day":"2026-12-04","meal":"lunch","amount":1,"portion_id":0}]}`,
		},
		{
			toolName:  "update_diary_entry",
			arguments: `{"day":"2026-12-04","entry_id":7,"amount":2}`,
			response:  `{"entry_id":7,"food_id":42,"name":"Burger","meal":"dinner","day":"2026-12-04","amount":2,"portion_id":3}`,
		},
		{
			toolName:  "delete_diary_entry",
			arguments: `{"day":"2026-12-04","entry_id":7}`,
			response:  `{"deleted":true}`,
		},
		{
			toolName:  "update_custom_food",
			arguments: `{"day":"2026-12-04","food_id":42,"name":"Burger Heroes Burger","brand":"Burger Heroes","sharing":"collaborative","fat":0,"notes":"Example","vitamin_c":2.5}`,
			response:  `{"food_id":42,"name":"Burger Heroes Burger","serving":"burger","calories":210,"protein":12,"fat":0,"carbs":30,"brand":"Burger Heroes","sharing":"collaborative","vitamin_c":2.5,"notes":"Example"}`,
		},
		{
			toolName:  "delete_custom_food",
			arguments: `{"day":"2026-12-04","food_id":42}`,
			response:  `{"deleted":true}`,
		},
		{
			toolName:  "search_foods",
			arguments: `{"query":"Burger","day":"2026-12-04"}`,
			response:  `{"foods":[{"food_id":42,"name":"Burger","source":"custom","portions":[{"id":420,"label":"serving","grams":false}]},{"food_id":43,"name":"BURGER","source":"history","portions":[{"id":430,"label":"serving","grams":false}]},{"food_id":44,"name":"Mini burger","source":"custom","portions":[{"id":440,"label":"serving","grams":false}]},{"food_id":45,"name":"Large burger","source":"history","portions":[{"id":450,"label":"serving","grams":false}]},{"food_id":46,"name":"Double burger","source":"history","portions":[{"id":460,"label":"serving","grams":false}]}],"has_more":true}`,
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

type expiredDiaryUsecase struct {
	diaryUsecase
}

func (expiredDiaryUsecase) ListDiaryEntries(context.Context, diary.ListDiaryEntriesRequest) (diary.ListDiaryEntriesResponse, error) {
	return diary.ListDiaryEntriesResponse{}, fmt.Errorf("list diary: %w", session.ErrCookieExpired)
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
			toolLog := ""
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, `msg="MCP tool call"`) {
					toolLog = line
					break
				}
			}
			require.Contains(t, toolLog, `msg="MCP tool call" tool=create_diary_entry status=`+tc.outcome)
			require.Regexp(t, ` duration_ms=[0-9]+( |$)`, toolLog)
			require.Contains(t, toolLog, "session_id="+authenticatedSessionID.String())
			require.NotContains(t, logs.String(), "Bearer "+strings.Repeat("x", 43))
			require.Equal(t, tc.logged, strings.Contains(logs.String(), "private-diagnostic"))
		})
	}
}

package diaryfatsecret_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/clients/fatsecret"
	"fatsecret-mcp/internal/domain/diary"
	"fatsecret-mcp/internal/domain/diary/diaryfatsecret"
	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/food/foodfatsecret"
	"fatsecret-mcp/internal/domain/session"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := f(req)
	if err != nil {
		return response, fmt.Errorf("send test request: %w", err)
	}

	return response, nil
}

func TestCreateEntryWithCustomFood(t *testing.T) {
	access := session.Session{ID: uuid.New(), AuthCookie: "test-ticket"}
	createdFoods, diaryWrites := 0, 0
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		require.Equal(t, "foods.fatsecret.com", request.URL.Host)
		require.Equal(t, "/Diary.aspx", request.URL.Path)
		require.Equal(t, ".FSASPXAUTH="+string(access.AuthCookie), request.Header.Get("Cookie"))

		day := request.URL.Query().Get("dt")
		response := ""
		switch request.URL.Query().Get("pa") {
		case "fj":
			if createdFoods > 0 {
				response += `<table><tr><td><a href="/Diary.aspx?pa=fjrd&amp;rid=123&amp;entryname=Test+burger">Test burger</a>
					<a href="/Diary.aspx?pa=fjcr&amp;rid=123&amp;dt=` + day + `">[edit]</a></td></tr></table>`
			}
			for i := range diaryWrites {
				response += fmt.Sprintf(`<a href="/Diary.aspx?pa=fjrd&amp;eid=%d&amp;dt=%s">Test burger</a>`, 456+i, day)
			}
		case "fjcr":
			if request.Method == http.MethodPost {
				err := request.ParseForm()
				require.NoError(t, err)

				require.Equal(t, "2", request.PostForm.Get("sharing"))
				require.Equal(t, "0", request.PostForm.Get("manufacturerType"))
				require.Equal(t, "Test burger", request.PostForm.Get("title"))
				require.Equal(t, "Save", request.PostForm.Get("action"))

				createdFoods++
			}
			response = `<form id="foodForm" action="/Diary.aspx?pa=fjcr&amp;dt=` + day + `">
				<input type="radio" name="manufacturerType" value="0">
				<input type="radio" name="sharing" value="0" checked>
				<input type="radio" name="sharing" id="sharing_private" value="2">
			</form>`
			if request.URL.Query().Get("rid") == "123" {
				response = `<form id="foodForm"><input name="title" value="Test burger">
					<input type="radio" id="sharing_private" checked>
					<input name="energyPerPortion" value="480"><input name="fatPerPortion" value="20">
					<input name="carbohydratePerPortion" value="50"><input name="proteinPerPortion" value="25">
				</form>`
			}
		case "fjrd":
			if request.Method == http.MethodPost {
				err := request.ParseForm()
				require.NoError(t, err)

				require.Equal(t, "3", request.PostForm.Get("meal"))
				require.Equal(t, "8", request.PostForm.Get("portionid"))
				require.Equal(t, "1", request.PostForm.Get("portionamount"))
				require.Equal(t, "Test burger", request.PostForm.Get("entryname"))

				diaryWrites++
			}
			entryQuery := ""
			eid := request.URL.Query().Get("eid")
			if eid != "" {
				entryQuery = "&amp;eid=" + eid
			}
			response = fmt.Sprintf(`<form id="updateForm" action="/Diary.aspx?pa=fjrd&amp;dt=%s&amp;rid=123%s">
				<input name="entryname" value="Test burger">
				<input name="portionamount" value="1">
				<select name="meal"><option value="3" selected>Dinner</option></select>
				<select name="portionid"><option value="8" selected>1 serving</option><option value="-1">g</option></select>
			</form>`, day, entryQuery)
		default:
			require.FailNow(t, "unexpected FatSecret page")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    request,
			Body:       io.NopCloser(strings.NewReader(response)),
		}, nil
	})
	client := fatsecret.NewClient(fatsecret.Config{HTTPTimeout: time.Second}, transport)
	foodUsecase := foodfatsecret.NewUsecase(client)
	diaryUsecase := diaryfatsecret.NewUsecase(client, foodUsecase)
	input := diary.CreateDiaryEntryRequest{
		Session: access,
		Name:    "Test burger",
		CustomFood: &food.CustomFood{
			Serving:        "serving",
			Calories:       480,
			Protein:        25,
			Fat:            20,
			Carbs:          50,
			NutritionBasis: "estimated",
		},
		Meal: "dinner",
		Day:  "2026-12-03",
	}
	result, err := diaryUsecase.CreateDiaryEntry(context.Background(), input)
	require.NoError(t, err)
	require.Equal(t, "logged", result.Status)
	require.NotNil(t, result.Entry)
	require.Equal(t, int64(456), result.Entry.EntryID)

	_, err = diaryUsecase.CreateDiaryEntry(t.Context(), input)
	require.ErrorContains(t, err, "already exists (food_id 123)")

	access.AuthCookie = "fresh-ticket"
	choice, err := diaryUsecase.CreateDiaryEntry(t.Context(), diary.CreateDiaryEntryRequest{
		Session: access,
		FoodID:  result.FoodID,
		Name:    input.Name,
		Meal:    input.Meal,
		Day:     input.Day,
	})
	require.NoError(t, err)
	require.Equal(t, "portion_required", choice.Status)
	require.Len(t, choice.Portions, 2)

	entry, err := diaryUsecase.CreateDiaryEntry(t.Context(), diary.CreateDiaryEntryRequest{
		Session:   access,
		FoodID:    result.FoodID,
		Name:      input.Name,
		Meal:      input.Meal,
		Amount:    1,
		PortionID: &choice.Portions[0].ID,
		Day:       input.Day,
	})
	require.NoError(t, err)
	require.Equal(t, int64(457), entry.Entry.EntryID)
	require.Equal(t, 1, createdFoods)

	listed, err := diaryUsecase.ListDiaryEntries(t.Context(), diary.ListDiaryEntriesRequest{Session: access, Day: input.Day})
	require.NoError(t, err)
	require.Equal(t, input.Day, listed.Day)
	require.Equal(t, []diary.DiaryEntry{*result.Entry, *entry.Entry}, listed.Entries)

	meal := "lunch"
	_, err = diaryUsecase.UpdateDiaryEntry(t.Context(), diary.UpdateDiaryEntryRequest{
		Session: access,
		Day:     input.Day,
		EntryID: 999,
		Meal:    &meal,
	})
	require.ErrorIs(t, err, diary.ErrEntryNotFound)
	deleted, err := diaryUsecase.DeleteDiaryEntry(t.Context(), diary.DeleteDiaryEntryRequest{Session: access, Day: input.Day, EntryID: 999})
	require.NoError(t, err)
	require.False(t, deleted)
	require.Equal(t, 2, diaryWrites)
}

func TestExpiredCookieIsReportedByDiaryOperations(t *testing.T) {
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		require.Equal(t, ".FSASPXAUTH=test-ticket", request.Header.Get("Cookie"))
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Request:    request,
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})
	client := fatsecret.NewClient(fatsecret.Config{HTTPTimeout: time.Second}, transport)
	foodUsecase := foodfatsecret.NewUsecase(client)
	diaryUsecase := diaryfatsecret.NewUsecase(client, foodUsecase)
	access := session.Session{ID: uuid.New(), AuthCookie: "test-ticket"}
	const day = "2026-03-01"
	t.Run("list", func(t *testing.T) {
		result, err := diaryUsecase.ListDiaryEntries(t.Context(), diary.ListDiaryEntriesRequest{Session: access, Day: day})
		require.ErrorIs(t, err, session.ErrCookieExpired)
		require.Zero(t, result)
	})
	t.Run("update", func(t *testing.T) {
		meal := "dinner"
		result, err := diaryUsecase.UpdateDiaryEntry(t.Context(), diary.UpdateDiaryEntryRequest{Session: access, Day: day, EntryID: 5, Meal: &meal})
		require.ErrorIs(t, err, session.ErrCookieExpired)
		require.Zero(t, result)
	})
	t.Run("delete", func(t *testing.T) {
		deleted, err := diaryUsecase.DeleteDiaryEntry(t.Context(), diary.DeleteDiaryEntryRequest{Session: access, Day: day, EntryID: 5})
		require.ErrorIs(t, err, session.ErrCookieExpired)
		require.False(t, deleted)
	})
	t.Run("update private food", func(t *testing.T) {
		serving := "portion"
		result, err := foodUsecase.UpdateCustomFood(t.Context(), food.UpdateCustomFoodRequest{Session: access, Day: day, FoodID: 42, Serving: &serving})
		require.ErrorIs(t, err, session.ErrCookieExpired)
		require.Zero(t, result)
	})
}

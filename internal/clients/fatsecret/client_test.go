package fatsecret

import (
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/utils/foodfields"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func htmlResponse(request *http.Request, page string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(page)),
		Request:    request,
	}
}

func TestSearchDiaryFoodsMatchesSeparateBrandAndName(t *testing.T) {
	client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
		query := request.URL.Query()
		require.Equal(t, ".FSASPXAUTH=test-ticket", request.Header.Get("Cookie"))
		switch query.Get("pa") {
		case "fj":
			return htmlResponse(request, `
                <a href="/Diary.aspx?pa=fjrd&amp;eid=23&amp;dt=100">Soup</a>
                <a href="/Diary.aspx?pa=fjrd&amp;eid=24&amp;dt=100">Спецагент</a>
                <a href="/Diary.aspx?pa=fjrd&amp;eid=25&amp;dt=100">Double Burger</a>`), nil
		case "fjrd":
			eid := query.Get("eid")
			brand := ""
			if eid == "24" {
				brand = "<a>Burger Heroes</a>"
			}
			return htmlResponse(request, fmt.Sprintf(`
            <div><h2 class="manufacturer">%s</h2><h1>Food</h1></div>
            <form id="updateForm" action="/Diary.aspx?pa=fjrd&amp;eid=%s&amp;dt=100&amp;rid=55">
            <input name="entryname" value="Спецагент"><input name="portionamount" value="1">
            <select name="meal"><option value="3" selected>Dinner</option></select></form>`, brand, eid)), nil
		default:
			t.Fatalf("unexpected diary action: %s", query.Get("pa"))

			return nil, nil
		}
	}))
	result, err := client.SearchDiaryFoods(t.Context(), SearchDiaryFoodsRequest{
		AuthCookie: "test-ticket",
		Query:      "burger",
		StartDay:   100,
		EndDay:     100,
		Limit:      1,
	})
	require.NoError(t, err)
	require.True(t, result.HasMore)
	require.Equal(t, []Food{{FoodID: 55, Name: "Спецагент", Brand: "Burger Heroes"}}, result.Foods)
}

func TestListDiaryEntriesReadsConsumedPortionAndShownNutrients(t *testing.T) {
	client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.Query().Get("pa") == "fj" {
			return htmlResponse(request, `
                <table class="foodsNutritionTbl"><tr><td class="main">Cals</td><td class="main">Carbs</td><td class="main">Prot</td><td class="main">Fat</td></tr></table>
                <table class="foodsNutritionTbl"><tr><td><div><a href="/Diary.aspx?pa=fjrd&amp;eid=24&amp;dt=100">Burger</a><div class="smallText">1 бургер, 250 g</div></div></td>
                <td class="normal">350</td><td class="normal">0</td><td class="normal">-</td><td class="normal">26</td></tr></table>`), nil
		}

		return htmlResponse(request, `<form id="updateForm" action="/Diary.aspx?pa=fjrd&amp;eid=24&amp;dt=100&amp;rid=55">
            <input name="entryname" value="Burger"><input name="portionamount" value="1">
            <select name="meal"><option value="3" selected>Dinner</option></select></form>`), nil
	}))
	result, err := client.ListDiaryEntries(t.Context(), ListDiaryEntriesRequest{Day: 100})
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	entry := result.Entries[0]
	require.Equal(t, "1 бургер, 250 g", entry.Portion)
	require.Equal(t, new(350.0), entry.Calories)
	require.Equal(t, new(0.0), entry.Carbs)
	require.Nil(t, entry.Protein)
	require.Equal(t, new(26.0), entry.Fat)
}

func TestDeleteCustomFoodRequiresPrivateEditorAndReadback(t *testing.T) {
	const foodLink = `<a href="/Diary.aspx?pa=fjcr&amp;dt=100&amp;rid=55">[edit]</a>`
	const signedIn = `<a href="/Default.aspx?pa=so">Sign out</a>`
	const deleteLink = `<a href="#" onclick="submitForm('foodForm', 'delete'); return false;">Delete</a>`
	for _, testCase := range []struct {
		name      string
		owned     bool
		private   bool
		action    string
		deleted   bool
		afterAuth bool
		wantError error
	}{
		{name: "verified deletion", owned: true, private: true, action: deleteLink, deleted: true, afterAuth: true},
		{name: "food still present", owned: true, private: true, action: deleteLink, afterAuth: true, wantError: ErrWriteUnconfirmed},
		{name: "readback not authenticated", owned: true, private: true, action: deleteLink, deleted: true, wantError: ErrWriteUnconfirmed},
		{name: "unowned food", wantError: ErrCustomFoodNotFound},
		{name: "nonprivate editor", owned: true, action: deleteLink, wantError: errUnexpectedPage},
		{name: "missing delete control", owned: true, private: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var writes int
			client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
				query := request.URL.Query()
				require.Equal(t, "100", query.Get("dt"))
				switch query.Get("pa") {
				case "fj":
					require.Equal(t, http.MethodGet, request.Method)
					page := ""
					if writes == 0 || testCase.afterAuth {
						page += signedIn
					}
					if testCase.owned && (writes == 0 || !testCase.deleted) {
						page += foodLink
					}

					return htmlResponse(request, page), nil
				case "fjcr":
					require.Equal(t, "55", query.Get("rid"))
					if request.Method == http.MethodPost {
						writes++
						require.NoError(t, request.ParseForm())
						require.Equal(t, "delete", request.PostForm.Get("action"))
						require.Equal(t, "2", request.PostForm.Get("sharing"))
						require.Equal(t, "Burger", request.PostForm.Get("title"))

						return htmlResponse(request, ""), nil
					}
					private := ""
					if testCase.private {
						private = "checked"
					}
					page := `<form id="foodForm" method="POST" action="/Diary.aspx?pa=fjcr&amp;dt=100&amp;rid=55">
						<input type="radio" name="sharing" id="sharing_private" value="2" ` + private + `>
						<input name="title" value="Burger"><input type="hidden" name="action">` + testCase.action + `</form>`

					return htmlResponse(request, page), nil
				default:
					t.Fatalf("unexpected FatSecret page: %q", query.Get("pa"))

					return nil, nil
				}
			}))

			result, err := client.DeleteCustomFood(t.Context(), DeleteCustomFoodRequest{
				AuthCookie: "test-ticket",
				Day:        100,
				FoodID:     55,
			})
			switch {
			case testCase.wantError != nil:
				require.ErrorIs(t, err, testCase.wantError)
			case testCase.action == "":
				require.ErrorContains(t, err, "does not offer a delete action")
			default:
				require.NoError(t, err)
				require.True(t, result.Deleted)
			}
			if testCase.owned && testCase.private && testCase.action != "" {
				require.Equal(t, 1, writes)
			} else {
				require.Zero(t, writes)
			}
		})
	}
}

func TestDeleteEntryRequiresExactActionAndReadback(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		deletable bool
		removed   bool
		wantError error
	}{
		{
			name:      "verified deletion",
			deletable: true,
			removed:   true,
		},
		{
			name:      "entry still present",
			deletable: true,
			wantError: ErrWriteUnconfirmed,
		},
		{
			name:      "no matching action",
			wantError: errUnexpectedPage,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var deleteRequests int
			client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
				query := request.URL.Query()
				require.Equal(t, "fj", query.Get("pa"))
				require.Equal(t, "100", query.Get("dt"))
				if query.Get("action") == "deleteentry" {
					require.Equal(t, http.MethodGet, request.Method)
					require.Equal(t, "24", query.Get("eid"))
					deleteRequests++
				}

				page := `<a href="/Diary.aspx?pa=fjrd&amp;eid=23&amp;dt=100">Soup</a>`
				if deleteRequests == 0 || !testCase.removed {
					page += `<a href="/Diary.aspx?pa=fjrd&amp;eid=24&amp;dt=100">Burger</a>`
					if testCase.deletable {
						page += `<a href="/Diary.aspx?pa=fj&amp;action=deleteentry&amp;eid=24&amp;dt=100">Delete</a>`
					}
				}
				return htmlResponse(request, page), nil
			}))

			response, err := client.DeleteDiaryEntry(context.Background(), DeleteDiaryEntryRequest{
				AuthCookie: "test-ticket",
				Day:        100,
				EntryID:    24,
			})
			if testCase.wantError != nil {
				require.ErrorIs(t, err, testCase.wantError)
			} else {
				require.NoError(t, err)
				require.True(t, response.Deleted)
			}
			if testCase.deletable {
				require.Equal(t, 1, deleteRequests)
			} else {
				require.Zero(t, deleteRequests)
			}
		})
	}
}

func TestListCustomFoodsIncludesOnlyOwnedFoods(t *testing.T) {
	client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
		query := request.URL.Query()
		require.Equal(t, ".FSASPXAUTH=test-ticket", request.Header.Get("Cookie"))
		switch query.Get("pa") {
		case "fj":
			return htmlResponse(request, `
				<table><tr><td>
				<a href="/Diary.aspx?pa=fjrd&amp;dt=100&amp;rid=55&amp;entryname=Test+Burger">Test Burger</a>
				<a href="/Diary.aspx?pa=fjcr&amp;dt=100&amp;rid=55">[edit]</a>
				</td></tr><tr><td>
				<a href="/Diary.aspx?pa=fjrd&amp;dt=100&amp;rid=99&amp;entryname=Public+Burger">Public Burger</a>
				</td></tr></table>`), nil
		case "fjcr":
			require.Equal(t, "55", query.Get("rid"))

			return htmlResponse(request, `<form id="foodForm"><input name="manufacturerName" value="Heroes"></form>`), nil
		default:
			t.Fatalf("unexpected private food action: %s", query.Get("pa"))
			return nil, nil
		}
	}))

	list, err := client.ListCustomFoods(context.Background(), ListCustomFoodsRequest{
		AuthCookie:   "test-ticket",
		Day:          100,
		Query:        "heroes",
		IncludeBrand: true,
	})
	require.NoError(t, err)
	require.Equal(t, []Food{{FoodID: 55, Name: "Test Burger", Brand: "Heroes"}}, list.Foods)

}

func TestValidateSession(t *testing.T) {
	for _, test := range []struct {
		name     string
		page     string
		signedIn bool
	}{
		{
			name:     "signed-in diary",
			page:     `<a href="/Default.aspx?pa=so">Sign out</a>`,
			signedIn: true,
		},
		{
			name: "diary without an authenticated session",
			page: "<main>Food Diary</main>",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
				require.Equal(t, "foods.fatsecret.com", request.URL.Host)
				require.Equal(t, "/Diary.aspx", request.URL.Path)
				require.Equal(t, "fj", request.URL.Query().Get("pa"))
				require.Equal(t, ".FSASPXAUTH=example", request.Header.Get("Cookie"))

				return htmlResponse(request, test.page), nil
			}))

			err := client.ValidateSession(context.Background(), "example")
			if test.signedIn {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrSessionExpired)
			}
		})
	}
}

func TestUpdateEntryPreservesEditorDefaultsAndReadsBack(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		editorDay string
		save      bool
		wantError error
	}{
		{
			name:      "saved fields",
			editorDay: "100",
			save:      true,
		},
		{
			name:      "save did not persist",
			editorDay: "100",
			wantError: ErrWriteUnconfirmed,
		},
		{
			name:      "wrong editor day",
			editorDay: "101",
			wantError: errUnexpectedPage,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var writes int
			amount := "1"
			client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
				query := request.URL.Query()
				require.Equal(t, "100", query.Get("dt"))
				if query.Get("pa") == "fj" {
					require.Equal(t, http.MethodGet, request.Method)
					return htmlResponse(request, `<a href="/Diary.aspx?pa=fjrd&amp;dt=100&amp;eid=24">Burger</a>`), nil
				}
				require.Equal(t, "fjrd", query.Get("pa"))
				require.Equal(t, "24", query.Get("eid"))
				if request.Method == http.MethodPost {
					writes++
					require.Equal(t, "55", query.Get("rid"))
					err := request.ParseForm()
					require.NoError(t, err)
					require.Equal(t, "Save", request.PostForm.Get("action"))
					require.Equal(t, "100", request.PostForm.Get("dtb"))
					require.Equal(t, "3", request.PostForm.Get("meal"))
					require.Equal(t, "Burger", request.PostForm.Get("entryname"))
					require.Equal(t, "7", request.PostForm.Get("portionid"))
					require.Equal(t, "2", request.PostForm.Get("portionamount"))
					if testCase.save {
						amount = request.PostForm.Get("portionamount")
					}
				}

				page := fmt.Sprintf(`
					<form id="updateForm" method="post" action="/Diary.aspx?pa=fjrd&amp;dt=%s&amp;rid=55&amp;eid=24">
					<input type="hidden" name="dtb" value="100">
					<input type="hidden" name="action" value="">
					<input name="entryname" value="Burger">
					<input name="portionamount" value="%s">
					<select name="meal"><option value="3" selected>Dinner</option></select>
					<select name="portionid"><option value="7" selected>burger</option></select>
					</form>`, testCase.editorDay, amount)

				return htmlResponse(request, page), nil
			}))

			newAmount := 2.0
			response, err := client.UpdateDiaryEntry(context.Background(), UpdateDiaryEntryRequest{
				AuthCookie: "test-ticket",
				Day:        100,
				EntryID:    24,
				Amount:     &newAmount,
			})
			if testCase.wantError != nil {
				require.ErrorIs(t, err, testCase.wantError)
			} else {
				require.NoError(t, err)
				require.Equal(t, newAmount, response.Entry.Amount)
			}
			if testCase.editorDay == "100" {
				require.Equal(t, 1, writes)
			} else {
				require.Zero(t, writes)
			}
		})
	}
}

func TestUpdateCustomFoodPreservesPortionAndOtherNutrients(t *testing.T) {
	var calories = "400"
	client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
		query := request.URL.Query()
		require.Equal(t, "100", query.Get("dt"))
		switch query.Get("pa") {
		case "fj":
			require.Equal(t, http.MethodGet, request.Method)
			return htmlResponse(request, `<a href="/Diary.aspx?pa=fjcr&amp;dt=100&amp;rid=55">[edit]</a>`), nil
		case "fjcr":
			require.Equal(t, "55", query.Get("rid"))
			if request.Method == http.MethodPost {
				err := request.ParseForm()
				require.NoError(t, err)
				require.Equal(t, "2", request.PostForm.Get("sharing"))
				require.Equal(t, "0", request.PostForm.Get("manufacturerType"))
				require.Equal(t, "Burger", request.PostForm.Get("title"))
				require.Equal(t, "burger", request.PostForm.Get("servingSize"))
				require.Equal(t, "20", request.PostForm.Get("proteinPerPortion"))

				require.Equal(t, "Save", request.PostForm.Get("action"))
				calories = request.PostForm.Get("energyPerPortion")
			}

			page := fmt.Sprintf(`
				<form id="foodForm" method="POST" action="/Diary.aspx?pa=fjcr&amp;dt=100&amp;rid=55">
				<input type="hidden" name="action">
				<input type="radio" name="sharing" id="sharing_private" value="2" checked>
				<input type="radio" name="manufacturerType" value="0" checked>
				<input name="title" value="Burger">
				<input name="servingSize" value="burger">
				<input name="servingAmount" value="200">
				<input name="servingAmountUnit" value="g">
				<input name="energyPerPortion" value="%s">
				<input name="proteinPerPortion" value="20">
				<input name="fatPerPortion" value="19">
				<input name="carbohydratePerPortion" value="40">
				</form>`, calories)

			return htmlResponse(request, page), nil
		default:
			t.Fatalf("unexpected private food action: %s", query.Get("pa"))

			return nil, nil
		}
	}))

	newCalories := 440.0
	updated, err := client.UpdateCustomFood(context.Background(), UpdateCustomFoodRequest{
		AuthCookie: "test-ticket",
		Day:        100,
		FoodID:     55,
		Calories:   &newCalories,
	})
	require.NoError(t, err)
	require.Equal(t, newCalories, updated.Food.Calories)
	require.Equal(t, 20.0, updated.Food.Protein)
	require.NotNil(t, updated.Food.Grams)
	require.Equal(t, 200.0, *updated.Food.Grams)

}

func TestListFoodPortionsClassifiesGrams(t *testing.T) {
	client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
		require.Equal(t, "42", request.URL.Query().Get("rid"))

		return htmlResponse(request, `
			<form id="updateForm" action="/Diary.aspx?pa=fjrd&amp;dt=100&amp;rid=42">
			<input name="entryname" value="Soup">
			<select name="portionid"><option value="3">Bowl</option><option value="-1"> Grams </option></select>
			</form>`), nil
	}))

	response, err := client.ListFoodPortions(context.Background(), ListFoodPortionsRequest{
		Day:    100,
		FoodID: 42,
	})
	require.NoError(t, err)
	require.Equal(t, "Soup", response.Name)
	require.Equal(t, []Portion{
		{ID: 3, Label: "Bowl"},
		{ID: -1, Label: "Grams", Grams: true},
	}, response.Portions)
}

func TestFatSecretRejectsOversizedDiaryResponse(t *testing.T) {
	client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
		return htmlResponse(request, strings.Repeat(" ", maxPageBytes+1)), nil
	}))

	_, err := client.ListDiaryEntries(context.Background(), ListDiaryEntriesRequest{Day: 100})
	require.ErrorIs(t, err, errUnexpectedPage)
	require.ErrorContains(t, err, "exceeds")
}

func TestParseAmountAcceptsFractionsAndRejectsNonFiniteValues(t *testing.T) {
	amount, err := parseAmount("1 1/2")
	require.NoError(t, err)
	require.Equal(t, 1.5, amount)

	for _, input := range []string{"1/0", "NaN", "+Inf", "NaN/2"} {
		t.Run(input, func(t *testing.T) {
			_, err := parseAmount(input)
			require.ErrorIs(t, err, errUnexpectedPage)
		})
	}
}

func TestCreateEntryDiaryRequests(t *testing.T) {
	const portionForm = `<form id="updateForm" action="/Diary.aspx?pa=fjrd&amp;dt=100&amp;rid=55">
		<input name="entryname" value="Soup"></form>`
	const entryLink = `<a href="/Diary.aspx?pa=fjrd&amp;dt=100&amp;eid=24">Soup</a>`
	const savedForm = `<form id="updateForm" action="/Diary.aspx?pa=fjrd&amp;dt=100&amp;eid=24&amp;rid=55">
		<input name="entryname" value="Soup"><input name="portionamount" value="1">
		<select name="meal"><option value="2" selected>Lunch</option></select></form>`

	var requests []string
	pages := []string{"", portionForm, "", entryLink, savedForm}
	client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
		require.Less(t, len(requests), len(pages))
		page := pages[len(requests)]
		requests = append(requests, request.Method+" "+request.URL.Path+"?"+request.URL.Query().Encode())
		if request.Method == http.MethodPost {
			require.Equal(t, "Save", request.PostFormValue("action"))
			require.Equal(t, "Soup", request.PostFormValue("entryname"))
		}

		return htmlResponse(request, page), nil
	}))

	response, err := client.CreateDiaryEntry(t.Context(), CreateDiaryEntryRequest{
		Day:    100,
		FoodID: 55,
		Name:   "Soup",
		Meal:   "lunch",
		Amount: 1,
	})
	require.NoError(t, err)
	require.Equal(t, int64(24), response.Entry.EntryID)
	require.Equal(t, []string{
		"GET /Diary.aspx?dt=100&pa=fj",
		"GET /Diary.aspx?dt=100&pa=fjrd&rid=55",
		"POST /Diary.aspx?dt=100&pa=fjrd&rid=55",
		"GET /Diary.aspx?dt=100&pa=fj",
		"GET /Diary.aspx?dt=100&eid=24&pa=fjrd",
	}, requests)
}

func TestCreateCustomFoodDiaryRequests(t *testing.T) {
	const createForm = `<form id="foodForm" method="post" action="/Diary.aspx?pa=fjcr&amp;dt=100">
		<input name="manufacturerType" value="0">
		<input name="sharing" id="sharing_private" value="2"></form>`
	const privateFoodLink = `<a href="/Diary.aspx?pa=fjcr&amp;dt=100&amp;rid=55">[edit]</a>`
	const savedForm = `<form id="foodForm"><input name="title" value="Soup">
		<input id="sharing_private" checked><input name="energyPerPortion" value="0">
		<input name="proteinPerPortion" value="0"><input name="fatPerPortion" value="0">
		<input name="carbohydratePerPortion" value="0"></form>`

	var requests []string
	pages := []string{"", createForm, "", privateFoodLink, savedForm}
	client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
		require.Less(t, len(requests), len(pages))
		page := pages[len(requests)]
		requests = append(requests, request.Method+" "+request.URL.Path+"?"+request.URL.Query().Encode())
		if request.Method == http.MethodPost {
			require.Equal(t, "Save", request.PostFormValue("action"))
			require.Equal(t, "2", request.PostFormValue("sharing"))
		}

		return htmlResponse(request, page), nil
	}))

	response, err := client.CreateCustomFood(t.Context(), CreateCustomFoodRequest{
		Day:     100,
		Name:    "Soup",
		Serving: "bowl",
	})
	require.NoError(t, err)
	require.Equal(t, int64(55), response.FoodID)
	require.Equal(t, []string{
		"GET /Diary.aspx?dt=100&pa=fj",
		"GET /Diary.aspx?dt=100&pa=fjcr",
		"POST /Diary.aspx?dt=100&pa=fjcr",
		"GET /Diary.aspx?dt=100&pa=fj",
		"GET /Diary.aspx?dt=100&pa=fjcr&rid=55",
	}, requests)
}

func TestUpdateEntryRejectsInvalidRequestBeforeOpeningEditor(t *testing.T) {
	client := NewClient(Config{}, testTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid update reached FatSecret")
		return nil, nil
	}))
	name := "   "
	_, err := client.UpdateDiaryEntry(t.Context(), UpdateDiaryEntryRequest{Name: &name})
	require.ErrorContains(t, err, "entry name")
	require.Equal(t, "   ", name)
}

func TestCreateEntryRejectsAmbiguousDiaryReadback(t *testing.T) {
	const portionForm = `<form id="updateForm" action="/Diary.aspx?pa=fjrd&amp;dt=100&amp;rid=55">
		<input name="entryname" value="Soup"></form>`
	const oldEntry = `<a href="/Diary.aspx?pa=fjrd&amp;dt=100&amp;eid=23">Tea</a>`
	const firstNewEntry = `<a href="/Diary.aspx?pa=fjrd&amp;dt=100&amp;eid=24">Soup</a>`
	const secondNewEntry = `<a href="/Diary.aspx?pa=fjrd&amp;dt=100&amp;eid=25">Soup</a>`

	for _, tc := range []struct {
		name  string
		after string
	}{
		{name: "no new entry", after: oldEntry},
		{name: "two new entries", after: oldEntry + firstNewEntry + secondNewEntry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := []string{oldEntry, portionForm, "", tc.after}
			var methods []string
			client := NewClient(Config{}, testTransport(func(request *http.Request) (*http.Response, error) {
				require.Less(t, len(methods), len(pages))
				page := pages[len(methods)]
				methods = append(methods, request.Method)

				return htmlResponse(request, page), nil
			}))

			result, err := client.CreateDiaryEntry(t.Context(), CreateDiaryEntryRequest{
				Day:    100,
				FoodID: 55,
				Name:   "Soup",
				Meal:   "dinner",
				Amount: 1,
			})

			require.ErrorIs(t, err, ErrWriteUnconfirmed)
			require.Zero(t, result)
			require.Equal(t, []string{"GET", "GET", "POST", "GET"}, methods)
		})
	}
}

func TestValidateSessionRedirectPolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		location string
		follow   bool
	}{
		{"diary on same host", "/Diary.aspx?pa=fj", true},
		{"different host", "https://example.test/Diary.aspx?pa=fj", false},
		{"insecure scheme", "http://foods.fatsecret.com/Diary.aspx?pa=fj", false},
		{"state changing link", "/Diary.aspx?pa=fj&action=deleteentry&eid=1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			client := NewClient(Config{}, testTransport(func(request *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					response := htmlResponse(request, "")
					response.StatusCode = http.StatusFound
					response.Header = http.Header{"Location": {tc.location}}
					return response, nil
				}
				require.True(t, tc.follow, "unexpected follow-up request")
				require.Equal(t, "foods.fatsecret.com", request.URL.Host)
				require.Equal(t, ".FSASPXAUTH=test-ticket", request.Header.Get("Cookie"))
				return htmlResponse(request, `<a href="/Default.aspx?pa=so">Sign out</a>`), nil
			}))
			err := client.ValidateSession(t.Context(), "test-ticket")
			if tc.follow {
				require.NoError(t, err)
				require.Equal(t, 2, calls)
				return
			}
			require.Error(t, err)
			require.Equal(t, 1, calls)
		})
	}
}

func TestTransportUsesFreshConnectionsForDiaryWrites(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test-Peer", r.RemoteAddr)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	client := NewClient(Config{HTTPTimeout: time.Second}, nil)
	peer := func(method, path string) string {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, nil)
		require.NoError(t, err)
		response, err := client.http.Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusNoContent, response.StatusCode)
		address := response.Header.Get("X-Test-Peer")
		require.NotEmpty(t, address)

		return address
	}

	const diary = "/Diary.aspx?pa=fj"
	readPeer := peer(http.MethodGet, diary)
	require.Equal(t, readPeer, peer(http.MethodGet, diary))
	savePeer := peer(http.MethodPost, "/Diary.aspx?pa=fjrd")
	deletePeer := peer(http.MethodGet, diary+"&action=deleteentry&eid=1")
	require.NotEqual(t, readPeer, savePeer)
	require.NotEqual(t, readPeer, deletePeer)
	require.NotEqual(t, savePeer, deletePeer)
}

func TestCustomFoodWritesAllEditorFields(t *testing.T) {
	details := foodfields.Details{
		BrandName:          new("Test Brand"),
		BrandType:          new("restaurant"),
		Sharing:            new("collaborative"),
		ServingAmount:      new(250.0),
		ServingUnit:        new("ml"),
		SaturatedFat:       new(1.0),
		TransFat:           new(2.0),
		PolyunsaturatedFat: new(3.0),
		MonounsaturatedFat: new(4.0),
		Cholesterol:        new(5.0),
		Sodium:             new(6.0),
		Fiber:              new(7.0),
		Sugar:              new(8.0),
		AddedSugars:        new(9.0),
		VitaminD:           new(10.0),
		VitaminDUnit:       new("mg"),
		Calcium:            new(11.0),
		CalciumUnit:        new("mcg"),
		Iron:               new(12.0),
		IronUnit:           new("mcg"),
		Potassium:          new(13.0),
		PotassiumUnit:      new("mcg"),
		VitaminA:           new(14.0),
		VitaminC:           new(15.0),
		Tags:               []string{"beverages", "meat_fish"},
		Notes:              new("Package notes <example>"),
	}
	wantFields := map[string]string{
		"manufacturerType":             "2",
		"manufacturerName":             "Test Brand",
		"sharing":                      "0",
		"servingAmount":                "250",
		"servingAmountUnit":            "ml",
		"saturatedFatPerPortion":       "1",
		"transFatPerPortion":           "2",
		"polyunsaturatedFatPerPortion": "3",
		"monounsaturatedFatPerPortion": "4",
		"cholesterolPerPortion":        "5",
		"sodiumPerPortion":             "6",
		"fiberPerPortion":              "7",
		"sugarPerPortion":              "8",
		"addedSugarsPerPortion":        "9",
		"vitaminDPerPortion":           "10",
		"vitaminDUnit":                 "mg",
		"calciumMgPerPortion":          "11",
		"calciumUnit":                  "mcg",
		"ironMgPerPortion":             "12",
		"ironUnit":                     "mcg",
		"potassiumPerPortion":          "13",
		"potassiumUnit":                "mcg",
		"vitaminAMcgPerPortion":        "14",
		"vitaminCMgPerPortion":         "15",
		"foodGroup7":                   "true",
		"foodGroup13":                  "true",
		"longDescription":              "Package notes <example>",
	}
	for _, testCase := range []struct {
		name   string
		create bool
	}{
		{name: "create", create: true},
		{name: "update"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			current := url.Values{
				"manufacturerType":       {"0"},
				"sharing":                {"2"},
				"title":                  {"Soup"},
				"servingSize":            {"bowl"},
				"servingAmount":          {"200"},
				"servingAmountUnit":      {"g"},
				"energyPerPortion":       {"300"},
				"proteinPerPortion":      {"20"},
				"fatPerPortion":          {"10"},
				"carbohydratePerPortion": {"30"},
				"foodGroup4":             {"true"},
			}
			readablePage := func(action string) string {
				var form strings.Builder
				fmt.Fprintf(&form, "<form id='foodForm' method='post' action='%s'>", html.EscapeString(action))
				for name, options := range map[string][]string{
					"sharing":          {"2", "0"},
					"manufacturerType": {"0", "1", "2", "3", "4"},
				} {
					for _, option := range options {
						var id, checked string
						if name == "sharing" && option == "2" {
							id = " id='sharing_private'"
						}
						if current.Get(name) == option {
							checked = " checked"
						}
						fmt.Fprintf(&form, "<input type='radio' name='%s' value='%s'%s%s>", name, option, id, checked)
					}
				}
				for name, options := range map[string][]string{
					"servingAmountUnit": {"g", "ml", "oz"},
					"vitaminDUnit":      {"mcg", "mg"},
					"calciumUnit":       {"mcg", "mg"},
					"ironUnit":          {"mcg", "mg"},
					"potassiumUnit":     {"mcg", "mg"},
				} {
					fmt.Fprintf(&form, "<select name='%s'>", name)
					for _, option := range options {
						var selected string
						if current.Get(name) == option {
							selected = " selected"
						}
						fmt.Fprintf(&form, "<option value='%s'%s>%s</option>", option, selected, option)
					}
					form.WriteString("</select>")
				}
				for group := 3; group <= 13; group++ {
					name := fmt.Sprintf("foodGroup%d", group)
					var checked string
					if current.Has(name) {
						checked = " checked"
					}
					fmt.Fprintf(&form, "<input type='checkbox' name='%s' value='true'%s>", name, checked)
				}
				for _, name := range []string{
					"title", "servingSize", "servingAmount", "manufacturerName", "energyPerPortion",
					"proteinPerPortion", "fatPerPortion", "carbohydratePerPortion", "saturatedFatPerPortion",
					"transFatPerPortion", "polyunsaturatedFatPerPortion", "monounsaturatedFatPerPortion",
					"cholesterolPerPortion", "sodiumPerPortion", "fiberPerPortion", "sugarPerPortion",
					"addedSugarsPerPortion", "vitaminDPerPortion", "calciumMgPerPortion", "ironMgPerPortion",
					"potassiumPerPortion", "vitaminAMcgPerPortion", "vitaminCMgPerPortion",
				} {
					fmt.Fprintf(&form, "<input name='%s' value='%s'>", name, html.EscapeString(current.Get(name)))
				}
				fmt.Fprintf(&form, "<textarea name='longDescription'>%s</textarea></form>", html.EscapeString(current.Get("longDescription")))

				return form.String()
			}
			writes := 0
			client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
				switch request.URL.Query().Get("pa") {
				case "fj":
					if testCase.create || writes > 0 {
						return htmlResponse(request, ""), nil
					}

					return htmlResponse(request, "<a href='/Diary.aspx?pa=fjcr&amp;dt=100&amp;rid=55'>Edit</a>"), nil
				case "fjcr":
					if request.Method == http.MethodPost {
						writes++
						err := request.ParseForm()
						require.NoError(t, err)
						for name, want := range wantFields {
							require.Equal(t, want, request.PostForm.Get(name), name)
						}
						require.False(t, request.PostForm.Has("foodGroup4"), "omitted tags must be unchecked")
						current = request.PostForm
						response := htmlResponse(request, "")
						if testCase.create {
							response.StatusCode = http.StatusFound
							response.Header = http.Header{"Location": {"/Diary.aspx?pa=fjrd&dt=100&rid=55"}}
						}

						return response, nil
					}

					return htmlResponse(request, readablePage(request.URL.RequestURI())), nil
				case "fjrd":
					return htmlResponse(request, ""), nil
				default:
					t.Fatalf("unexpected FatSecret request: %s", request.URL)

					return nil, nil
				}
			}))
			if testCase.create {
				created, err := client.CreateCustomFood(t.Context(), CreateCustomFoodRequest{
					Day:      100,
					Name:     "Soup",
					Serving:  "bowl",
					Calories: 300,
					Protein:  20,
					Fat:      10,
					Carbs:    30,
					Fields:   details,
				})
				require.NoError(t, err)
				require.Equal(t, int64(55), created.FoodID)
			} else {
				updated, err := client.UpdateCustomFood(t.Context(), UpdateCustomFoodRequest{
					Day:    100,
					FoodID: 55,
					Fields: details,
				})
				require.NoError(t, err)
				require.Equal(t, int64(55), updated.Food.FoodID)
				require.Nil(t, updated.Food.Grams)
				require.Equal(t, &details, updated.Food.Fields)
			}
			require.Equal(t, 1, writes)
		})
	}
}

func TestCreateCustomFoodRequiresBrandForCollaborativeSharing(t *testing.T) {
	client := NewClient(Config{HTTPTimeout: time.Second}, testTransport(func(request *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, request.Method)
		if request.URL.Query().Get("pa") == "fj" {
			return htmlResponse(request, ""), nil
		}

		return htmlResponse(request, `<form id="foodForm" method="post" action="/Diary.aspx?pa=fjcr&amp;dt=100">
			<input name="manufacturerType" value="0">
			<input name="sharing" id="sharing_private" value="2"></form>`), nil
	}))
	_, err := client.CreateCustomFood(t.Context(), CreateCustomFoodRequest{
		Day:     100,
		Name:    "Soup",
		Serving: "bowl",
		Fields:  foodfields.Details{Sharing: new("collaborative")},
	})
	require.ErrorContains(t, err, "collaborative sharing requires a branded food with a brand name")
}

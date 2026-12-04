package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/errgroup"

	"fatsecret-mcp/internal/clients/fatsecret"
	"fatsecret-mcp/internal/domain/diary"
	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/session"
	"fatsecret-mcp/internal/utils/foodfields"
	"fatsecret-mcp/internal/utils/requesterror"
)

func (h handler) mcpHandler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "fatsecret-mcp",
		Version: "0.1.0",
	}, nil)
	server.AddReceivingMiddleware(h.mcpAccessLog, mcpProtocolErrors, mcpRequestDeadline)

	nondestructive := false
	destructive := true
	write := &mcp.ToolAnnotations{DestructiveHint: &nondestructive}
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	overwriteOrDelete := &mcp.ToolAnnotations{DestructiveHint: &destructive}
	addSessionTool(h, server, &mcp.Tool{
		Name: "create_diary_entry",
		Description: "Record food in a meal. Search first with search_foods. For a match, pass food_id and, if known, portion_id. " +
			"If a portion is required, use the returned options before retrying. " +
			"To add an existing FatSecret catalog food whose food_id is unknown, tell the user to log it manually in the FatSecret app. " +
			"For a new food, pass custom_food with nutrition per serving and any optional fields you know. Leave unknown optional nutrients unset. " +
			"For branded foods, set name to $brand $product_name with one space and no added punctuation. Use the same full name for the custom food and the diary entry. " +
			"For a new branded food, also set custom_food.brand to the brand alone. Preserve punctuation in the original product name and omit marketing text. Sharing defaults to private (Don't share). " +
			"Use collaborative sharing only at the user's explicit request and mention the intended sharing setting when presenting a confirmation. " +
			"Check the returned status before retrying.",
		Annotations: write,
	}, h.mcpCreateDiaryEntry)

	addSessionTool(h, server, &mcp.Tool{
		Name:        "list_diary_entries",
		Description: "Read a day's FatSecret diary entries, IDs, meals, and portions. When an entry editor is unavailable, the diary still provides its display portion and any shown nutrition. Calories, protein, fat, and carbs are totals for the amount eaten.",
		Annotations: readOnly,
	}, h.mcpListDiaryEntries)

	addSessionTool(h, server, &mcp.Tool{
		Name:        "update_diary_entry",
		Description: "Change a diary entry's name, meal, amount, or portion for a given date. For a branded entry join the brand and product name with one space. Do not insert punctuation as a separator. Preserve punctuation within the actual brand or product name. Omitted fields keep their current values.",
		Annotations: overwriteOrDelete,
	}, h.mcpUpdateDiaryEntry)

	addSessionTool(h, server, &mcp.Tool{
		Name:        "delete_diary_entry",
		Description: "Delete a specific FatSecret diary entry by its entry ID and date.",
		Annotations: overwriteOrDelete,
	}, h.mcpDeleteDiaryEntry)

	addSessionTool(h, server, &mcp.Tool{
		Name: "search_foods",
		Description: "Find a food by name or brand in your private FatSecret foods and diary history. " +
			"Returns each match with its food ID, brand when available, and portions for reuse. Prefer a matching private food. " +
			"This tool does not search the public catalog. If the user wants to add a catalog food whose food_id is unknown and the search did not identify it, " +
			"tell them to add it manually in the FatSecret app.",
		Annotations: readOnly,
	}, h.mcpSearchDiaryFoods)

	addSessionTool(h, server, &mcp.Tool{
		Name: "update_custom_food",
		Description: "Edit an existing private food in place by ID, including its brand, sharing, serving, nutrition, tags, and notes. " +
			"For branded foods, set name to $brand $product_name with one space and no added punctuation. Set the top-level brand field to the brand alone. When correcting both fields, pass them in the same update. " +
			"Omitted fields keep their current values. When the user explicitly asks to share a private food, call this tool with sharing set to collaborative. " +
			"Mention the visibility change when presenting a confirmation. Collaborative sharing submits the food to FatSecret for review. Returns the saved food details.",
		Annotations: overwriteOrDelete,
	}, h.mcpUpdateCustomFood)

	addSessionTool(h, server, &mcp.Tool{
		Name: "delete_custom_food",
		Description: "Permanently remove a private product from My Custom Foods by food ID. " +
			"Use only when the user explicitly asks to delete the product itself. " +
			"For a name or nutrition correction, use update_custom_food. For removal from a meal, use delete_diary_entry.",
		Annotations: overwriteOrDelete,
	}, h.mcpDeleteCustomFood)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_cookie_update_link",
		Description: "Get a one-time browser link when the user asks to update, replace, or remove the saved FatSecret cookie or sign out of FatSecret. Works even if the cookie is missing or expired. Give the user the link.",
		Annotations: write,
	}, h.mcpCookieUpdateLink)

	return mcp.NewStreamableHTTPHandler(

		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{
			Stateless:           true,
			JSONResponse:        true,
			MaxRequestBodyBytes: 64 << 10,
		},
	)
}

type mcpCookieUpdateLinkResponse struct {
	URL string `json:"url"`
}

func (h handler) mcpCookieUpdateLink(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpCookieUpdateLinkResponse, error) {
	const tool = "get_cookie_update_link"

	link, err := h.cookieUpdateURL(ctx)
	if err != nil {
		return nil, mcpCookieUpdateLinkResponse{}, h.mcpToolError(ctx, toolFailure{Tool: tool, Cause: err})
	}

	return nil, mcpCookieUpdateLinkResponse{URL: link}, nil
}

func (h handler) cookieUpdateURL(ctx context.Context) (string, error) {
	id := sessionIDFromRequest(ctx)
	if id == uuid.Nil {
		return "", errors.New("missing authenticated MCP session")
	}

	token, err := h.sessionUsecase.CreateCookieUpdateToken(ctx, id)
	if err != nil {
		return "", fmt.Errorf("MCP: create FatSecret cookie update link: %w", err)
	}

	return h.issuer + "/session/" + url.PathEscape(token), nil
}

type toolRequest[T any] struct {
	Session session.Session
	Input   T
}

func addSessionTool[In, Out any](h handler, server *mcp.Server, tool *mcp.Tool, call func(context.Context, toolRequest[In]) (Out, error)) {
	mcp.AddTool(server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, input In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		id := sessionIDFromRequest(ctx)
		if id == uuid.Nil {
			return nil, zero, h.mcpToolError(ctx, toolFailure{Tool: tool.Name, Cause: errors.New("missing authenticated MCP session")})
		}
		if !tool.Annotations.ReadOnlyHint {
			unlock, err := h.sessionUsecase.AcquireWriteLock(ctx, id)
			if err != nil {
				return nil, zero, h.mcpToolError(ctx, toolFailure{Tool: tool.Name, Cause: err})
			}
			defer unlock()
		}

		access, err := h.sessionUsecase.GetSession(ctx, id)
		if err != nil {
			return nil, zero, h.mcpToolError(ctx, toolFailure{Tool: tool.Name, Cause: err})
		}
		result, err := call(ctx, toolRequest[In]{
			Session: access,
			Input:   input,
		})
		if err != nil {
			return nil, zero, h.mcpToolError(ctx, toolFailure{Tool: tool.Name, Cause: err})
		}

		return nil, result, nil
	})
}

type mcpDiaryEntry struct {
	EntryID   int64    `json:"entry_id"`
	FoodID    int64    `json:"food_id"`
	Name      string   `json:"name"`
	Day       string   `json:"day"`
	Meal      string   `json:"meal"`
	Amount    float64  `json:"amount"`
	PortionID int64    `json:"portion_id"`
	Portion   string   `json:"portion,omitempty"`
	Calories  *float64 `json:"calories,omitempty"`
	Protein   *float64 `json:"protein,omitempty"`
	Fat       *float64 `json:"fat,omitempty"`
	Carbs     *float64 `json:"carbs,omitempty"`
}

type mcpFoodFields struct {
	BrandName          *string  `json:"brand,omitempty" jsonschema:"Separate manufacturer or brand name. An empty value clears it on a private food"`
	BrandType          *string  `json:"brand_type,omitempty" jsonschema:"custom, manufacturer, restaurant, supermarket, or brewer. Defaults to manufacturer when a brand is supplied for a new food"`
	Sharing            *string  `json:"sharing,omitempty" jsonschema:"private (Don't share) or collaborative (submit a branded product for review). Supply a separate brand in the same update if missing. Omit to preserve the setting or create a private food"`
	ServingAmount      *float64 `json:"serving_amount,omitempty" jsonschema:"Metric amount per serving. Use with serving_unit, or use grams instead"`
	ServingUnit        *string  `json:"serving_unit,omitempty" jsonschema:"Metric serving unit: g, ml, or oz"`
	SaturatedFat       *float64 `json:"saturated_fat,omitempty" jsonschema:"Grams of saturated fat per serving"`
	TransFat           *float64 `json:"trans_fat,omitempty" jsonschema:"Grams of trans fat per serving"`
	PolyunsaturatedFat *float64 `json:"polyunsaturated_fat,omitempty" jsonschema:"Grams of polyunsaturated fat per serving"`
	MonounsaturatedFat *float64 `json:"monounsaturated_fat,omitempty" jsonschema:"Grams of monounsaturated fat per serving"`
	Cholesterol        *float64 `json:"cholesterol,omitempty" jsonschema:"Milligrams of cholesterol per serving"`
	Sodium             *float64 `json:"sodium,omitempty" jsonschema:"Milligrams of sodium per serving"`
	Fiber              *float64 `json:"fiber,omitempty" jsonschema:"Grams of dietary fiber per serving"`
	Sugar              *float64 `json:"sugar,omitempty" jsonschema:"Grams of sugars per serving"`
	AddedSugars        *float64 `json:"added_sugars,omitempty" jsonschema:"Grams of added sugars per serving"`
	VitaminD           *float64 `json:"vitamin_d,omitempty" jsonschema:"Vitamin D per serving in vitamin_d_unit, or in mcg by default"`
	VitaminDUnit       *string  `json:"vitamin_d_unit,omitempty" jsonschema:"mcg or mg"`
	Calcium            *float64 `json:"calcium,omitempty" jsonschema:"Calcium per serving in calcium_unit, or in mg by default"`
	CalciumUnit        *string  `json:"calcium_unit,omitempty" jsonschema:"mcg or mg"`
	Iron               *float64 `json:"iron,omitempty" jsonschema:"Iron per serving in iron_unit, or in mg by default"`
	IronUnit           *string  `json:"iron_unit,omitempty" jsonschema:"mcg or mg"`
	Potassium          *float64 `json:"potassium,omitempty" jsonschema:"Potassium per serving in potassium_unit, or in mg by default"`
	PotassiumUnit      *string  `json:"potassium_unit,omitempty" jsonschema:"mcg or mg"`
	VitaminA           *float64 `json:"vitamin_a,omitempty" jsonschema:"Micrograms of vitamin A per serving"`
	VitaminC           *float64 `json:"vitamin_c,omitempty" jsonschema:"Milligrams of vitamin C per serving"`
	Tags               []string `json:"tags,omitempty" jsonschema:"Food groups: grains, meat_fish, fruit, vegetables_legumes, dairy, eggs, nuts_seeds, fats_oils, herbs_spices_sauces, beverages, other. An empty list clears all tags"`
	Notes              *string  `json:"notes,omitempty" jsonschema:"Additional description or notes. An empty value clears them"`
}

type mcpCustomFoodInput struct {
	Serving        string   `json:"serving,omitempty" jsonschema:"Name for the consumed portion, defaults to serving"`
	Grams          *float64 `json:"grams,omitempty" jsonschema:"Optional known or estimated weight of that portion in grams"`
	Calories       float64  `json:"calories" jsonschema:"Kilocalories in the serving"`
	Protein        float64  `json:"protein" jsonschema:"Protein grams in the serving"`
	Fat            float64  `json:"fat" jsonschema:"Fat grams in the serving"`
	Carbs          float64  `json:"carbs" jsonschema:"Carbohydrate grams in the serving"`
	NutritionBasis string   `json:"nutrition_basis" jsonschema:"published, user_provided, or estimated"`
	mcpFoodFields
}

type mcpCreateDiaryEntryRequest struct {
	Name       string              `json:"name" jsonschema:"Full food name. For branded foods use $brand $product_name with one space and no added punctuation. Also set custom_food.brand when creating a branded food"`
	Meal       string              `json:"meal" jsonschema:"breakfast, lunch, dinner, or other"`
	Day        string              `json:"day" jsonschema:"Diary date as YYYY-MM-DD in the user's local calendar"`
	Amount     *float64            `json:"amount,omitempty" jsonschema:"Number of units in the chosen portion. Defaults to 1"`
	FoodID     *int64              `json:"food_id,omitempty" jsonschema:"Existing FatSecret food ID"`
	PortionID  *int64              `json:"portion_id,omitempty" jsonschema:"Optional portion ID for an existing food. If required, use a returned option"`
	CustomFood *mcpCustomFoodInput `json:"custom_food,omitempty" jsonschema:"Supply only for a new food. Give nutrition for one serving"`
}

type mcpCreateDiaryEntryResponse struct {
	Status         string         `json:"status"`
	FoodID         int64          `json:"food_id,omitempty"`
	Day            string         `json:"day,omitempty"`
	Meal           string         `json:"meal,omitempty"`
	NutritionBasis string         `json:"nutrition_basis,omitempty"`
	Entry          *mcpDiaryEntry `json:"entry,omitempty"`
	Portions       []mcpPortion   `json:"portions,omitempty"`
	Detail         string         `json:"detail,omitempty"`
}

func (input mcpCreateDiaryEntryRequest) Validate() error {
	if (input.FoodID == nil) == (input.CustomFood == nil) {
		return requesterror.Message("create_diary_entry requires exactly one of food_id or custom_food")
	}
	if input.FoodID == nil && input.PortionID != nil {
		return requesterror.Message("create_diary_entry accepts portion_id only with food_id")
	}
	if input.Amount != nil && *input.Amount <= 0 {
		return requesterror.Message("create_diary_entry requires a positive amount")
	}

	return nil
}

func (h handler) mcpCreateDiaryEntry(ctx context.Context, call toolRequest[mcpCreateDiaryEntryRequest]) (mcpCreateDiaryEntryResponse, error) {
	err := call.Input.Validate()
	if err != nil {
		return mcpCreateDiaryEntryResponse{}, fmt.Errorf("MCP create_diary_entry: validate arguments: %w", err)
	}
	var amount float64
	if call.Input.Amount != nil {
		amount = *call.Input.Amount
	}

	input := diary.CreateDiaryEntryRequest{
		Session:   call.Session,
		Name:      call.Input.Name,
		Day:       call.Input.Day,
		Meal:      call.Input.Meal,
		Amount:    amount,
		PortionID: call.Input.PortionID,
	}
	if call.Input.FoodID != nil {
		input.FoodID = *call.Input.FoodID
	} else {
		input.CustomFood = &food.CustomFood{
			Serving:        call.Input.CustomFood.Serving,
			Grams:          call.Input.CustomFood.Grams,
			Calories:       call.Input.CustomFood.Calories,
			Protein:        call.Input.CustomFood.Protein,
			Fat:            call.Input.CustomFood.Fat,
			Carbs:          call.Input.CustomFood.Carbs,
			NutritionBasis: call.Input.CustomFood.NutritionBasis,
			Fields:         foodfields.Details(call.Input.CustomFood.mcpFoodFields),
		}
	}

	result, err := h.diaryUsecase.CreateDiaryEntry(ctx, input)
	if err != nil {
		if result.Status == "" {
			return mcpCreateDiaryEntryResponse{}, fmt.Errorf("MCP create_diary_entry: execute tool: %w", err)
		}

		message := h.mcpToolError(ctx, toolFailure{Tool: "create_diary_entry", Cause: err})
		result.Detail = strings.TrimSpace(message.Error() + " " + result.Detail)
	} else if result.Status != "logged" {
		setToolOutcome(ctx, "partial")
	}

	var entry *mcpDiaryEntry
	if result.Entry != nil {
		entryResponse := mcpDiaryEntry(*result.Entry)
		entry = &entryResponse
	}

	portions := make([]mcpPortion, 0, len(result.Portions))
	for _, portion := range result.Portions {
		portions = append(portions, mcpPortion(portion))
	}

	response := mcpCreateDiaryEntryResponse{
		Status:         result.Status,
		FoodID:         result.FoodID,
		Day:            result.Day,
		Meal:           result.Meal,
		NutritionBasis: result.NutritionBasis,
		Entry:          entry,
		Portions:       portions,
		Detail:         result.Detail,
	}

	return response, nil
}

type mcpListDiaryEntriesRequest struct {
	Day string `json:"day" jsonschema:"Diary date as YYYY-MM-DD. Resolve relative dates using the user's local date before calling this tool"`
}

type mcpListedDiaryEntry struct {
	EntryID   int64    `json:"entry_id"`
	FoodID    *int64   `json:"food_id,omitempty"`
	Name      string   `json:"name"`
	Day       string   `json:"day"`
	Meal      string   `json:"meal"`
	Amount    *float64 `json:"amount,omitempty"`
	PortionID *int64   `json:"portion_id,omitempty"`
	Portion   string   `json:"portion,omitempty"`
	Calories  *float64 `json:"calories,omitempty"`
	Protein   *float64 `json:"protein,omitempty"`
	Fat       *float64 `json:"fat,omitempty"`
	Carbs     *float64 `json:"carbs,omitempty"`
}

type mcpListDiaryEntriesResponse struct {
	Day     string                `json:"day"`
	Entries []mcpListedDiaryEntry `json:"entries"`
}

func (h handler) mcpListDiaryEntries(ctx context.Context, call toolRequest[mcpListDiaryEntriesRequest]) (mcpListDiaryEntriesResponse, error) {
	result, err := h.diaryUsecase.ListDiaryEntries(ctx, diary.ListDiaryEntriesRequest{
		Session: call.Session,
		Day:     call.Input.Day,
	})
	if err != nil {
		return mcpListDiaryEntriesResponse{}, fmt.Errorf("MCP list_diary_entries: execute tool: %w", err)
	}

	entries := make([]mcpListedDiaryEntry, 0, len(result.Entries))
	for _, entry := range result.Entries {
		listedEntry := mcpListedDiaryEntry{
			EntryID:  entry.EntryID,
			Name:     entry.Name,
			Day:      entry.Day,
			Meal:     entry.Meal,
			Portion:  entry.Portion,
			Calories: entry.Calories,
			Protein:  entry.Protein,
			Fat:      entry.Fat,
			Carbs:    entry.Carbs,
		}
		if entry.FoodID > 0 {
			listedEntry.FoodID = new(entry.FoodID)
			listedEntry.Amount = new(entry.Amount)
			listedEntry.PortionID = new(entry.PortionID)
		}
		entries = append(entries, listedEntry)
	}

	response := mcpListDiaryEntriesResponse{
		Day:     result.Day,
		Entries: entries,
	}

	return response, nil
}

type mcpUpdateDiaryEntryRequest struct {
	Day       string   `json:"day" jsonschema:"Diary date as YYYY-MM-DD"`
	EntryID   int64    `json:"entry_id" jsonschema:"Diary entry ID from the selected date"`
	Name      *string  `json:"name,omitempty" jsonschema:"Full diary name. For branded foods use $brand $product_name with one space and no added punctuation"`
	Meal      *string  `json:"meal,omitempty" jsonschema:"New meal: breakfast, lunch, dinner, or other"`
	Amount    *float64 `json:"amount,omitempty" jsonschema:"New number of units in the chosen portion"`
	PortionID *int64   `json:"portion_id,omitempty" jsonschema:"New portion ID from search_foods"`
}

func (h handler) mcpUpdateDiaryEntry(ctx context.Context, call toolRequest[mcpUpdateDiaryEntryRequest]) (mcpDiaryEntry, error) {
	result, err := h.diaryUsecase.UpdateDiaryEntry(ctx, diary.UpdateDiaryEntryRequest{
		Session:   call.Session,
		Day:       call.Input.Day,
		EntryID:   call.Input.EntryID,
		Name:      call.Input.Name,
		Meal:      call.Input.Meal,
		Amount:    call.Input.Amount,
		PortionID: call.Input.PortionID,
	})
	if err != nil {
		return mcpDiaryEntry{}, fmt.Errorf("MCP update_diary_entry: entry %d: %w", call.Input.EntryID, err)
	}

	return mcpDiaryEntry(result), nil
}

type mcpDeleteDiaryEntryRequest struct {
	EntryID int64  `json:"entry_id" jsonschema:"Diary entry ID from the selected date"`
	Day     string `json:"day" jsonschema:"Diary date as YYYY-MM-DD"`
}

type mcpDeleteDiaryEntryResponse struct {
	Deleted bool `json:"deleted"`
}

func (h handler) mcpDeleteDiaryEntry(ctx context.Context, call toolRequest[mcpDeleteDiaryEntryRequest]) (mcpDeleteDiaryEntryResponse, error) {
	deleted, err := h.diaryUsecase.DeleteDiaryEntry(ctx, diary.DeleteDiaryEntryRequest{
		Session: call.Session,
		Day:     call.Input.Day,
		EntryID: call.Input.EntryID,
	})
	if err != nil {
		return mcpDeleteDiaryEntryResponse{}, fmt.Errorf("MCP delete_diary_entry: entry %d: %w", call.Input.EntryID, err)
	}

	return mcpDeleteDiaryEntryResponse{Deleted: deleted}, nil
}

type mcpSearchDiaryFoodsRequest struct {
	Query        string `json:"query" jsonschema:"Food name or brand, up to 50 characters"`
	Day          string `json:"day" jsonschema:"End of the diary search as YYYY-MM-DD in the user's local calendar"`
	HistoryStart string `json:"history_start,omitempty" jsonschema:"First diary date. Defaults to the last seven days inclusive, maximum range 31 days"`
}

type mcpPortion struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
	Grams bool   `json:"grams"`
}

type mcpFoodMatch struct {
	FoodID   int64        `json:"food_id"`
	Name     string       `json:"name"`
	Brand    string       `json:"brand,omitempty"`
	Source   string       `json:"source"`
	Portions []mcpPortion `json:"portions"`
}

type mcpSearchDiaryFoodsResponse struct {
	Foods   []mcpFoodMatch `json:"foods"`
	HasMore bool           `json:"has_more" jsonschema:"More matches may exist. Narrow the name or brand"`
}

func (input *mcpSearchDiaryFoodsRequest) ValidateAndNormalize() error {
	input.Query = strings.TrimSpace(input.Query)
	if input.Query == "" || utf8.RuneCountInString(input.Query) > 50 {
		return requesterror.Message("food search requires a name or brand of 1–50 characters")
	}

	return nil
}

func (h handler) mcpSearchDiaryFoods(ctx context.Context, call toolRequest[mcpSearchDiaryFoodsRequest]) (mcpSearchDiaryFoodsResponse, error) {
	const limit = 5

	err := call.Input.ValidateAndNormalize()
	if err != nil {
		return mcpSearchDiaryFoodsResponse{}, fmt.Errorf("MCP search_foods: validate query: %w", err)
	}

	diaryRequest := diary.SearchDiaryFoodsRequest{
		Session:      call.Session,
		Day:          call.Input.Day,
		HistoryStart: call.Input.HistoryStart,
		Query:        call.Input.Query,
	}
	day, err := diaryRequest.EpochDay()
	if err != nil {
		return mcpSearchDiaryFoodsResponse{}, fmt.Errorf("MCP search_foods: validate diary date: %w", err)
	}

	var customFoods []food.FoodItem
	var history diary.SearchDiaryFoodsResponse
	search, searchCtx := errgroup.WithContext(ctx)
	search.Go(func() error {
		result, err := h.diaryUsecase.SearchDiaryFoods(searchCtx, diaryRequest)
		if err != nil {
			return fmt.Errorf("MCP search_foods: search diary history: %w", err)
		}
		history = result

		return nil
	})
	search.Go(func() error {
		result, err := h.foodUsecase.SearchCustomFoods(searchCtx, food.SearchCustomFoodsRequest{
			Session: call.Session,
			Day:     day,
			Query:   call.Input.Query,
		})
		if err != nil {
			return fmt.Errorf("MCP search_foods: search private foods: %w", err)
		}
		customFoods = result

		return nil
	})
	err = search.Wait()
	if err != nil {
		return mcpSearchDiaryFoodsResponse{}, fmt.Errorf("MCP: find matching FatSecret foods: %w", err)
	}

	response := mcpSearchDiaryFoodsResponse{
		Foods:   make([]mcpFoodMatch, 0, len(customFoods)+len(history.Foods)),
		HasMore: history.HasMore,
	}
	seen := make(map[int64]bool)
	addFoods := func(foods []food.FoodItem, source string) {
		for _, item := range foods {
			if item.FoodID <= 0 || seen[item.FoodID] {
				continue
			}
			seen[item.FoodID] = true
			response.Foods = append(response.Foods, mcpFoodMatch{
				FoodID: item.FoodID,
				Name:   item.Name,
				Brand:  item.Brand,
				Source: source,
			})
		}
	}
	addFoods(customFoods, "custom")
	addFoods(history.Foods, "history")

	// Exact names rank first. Among equal matches, keep private foods first.
	slices.SortStableFunc(response.Foods, func(a, b mcpFoodMatch) int {
		aExact := strings.EqualFold(a.Name, call.Input.Query)
		bExact := strings.EqualFold(b.Name, call.Input.Query)
		if aExact == bExact {
			return 0
		}
		if aExact {
			return -1
		}

		return 1
	})
	if len(response.Foods) > limit {
		response.HasMore = true
		response.Foods = response.Foods[:limit]
	}

	lookups, lookupCtx := errgroup.WithContext(ctx)
	for i := range response.Foods {
		foodID := response.Foods[i].FoodID
		lookups.Go(func() error {
			portions, err := h.foodUsecase.ListPortions(lookupCtx, food.ListPortionsRequest{
				Session: call.Session,
				Day:     day,
				FoodID:  foodID,
			})
			if err != nil {
				return fmt.Errorf("MCP: load portions for food search result %d: %w", foodID, err)
			}
			response.Foods[i].Portions = make([]mcpPortion, 0, len(portions))
			for _, portion := range portions {
				response.Foods[i].Portions = append(response.Foods[i].Portions, mcpPortion(portion))
			}

			return nil
		})
	}
	err = lookups.Wait()
	if err != nil {
		return mcpSearchDiaryFoodsResponse{}, fmt.Errorf("MCP: complete FatSecret food search: %w", err)
	}

	return response, nil
}

type mcpUpdateCustomFoodRequest struct {
	Day      string   `json:"day" jsonschema:"Diary date as YYYY-MM-DD"`
	FoodID   int64    `json:"food_id" jsonschema:"ID of the private FatSecret food"`
	Name     *string  `json:"name,omitempty" jsonschema:"Full food name. For branded foods use $brand $product_name with one space and no added punctuation"`
	Serving  *string  `json:"serving,omitempty" jsonschema:"New name for one serving"`
	Grams    *float64 `json:"grams,omitempty" jsonschema:"New weight of one serving in grams"`
	Calories *float64 `json:"calories,omitempty" jsonschema:"New kilocalories in one serving"`
	Protein  *float64 `json:"protein,omitempty" jsonschema:"New grams of protein in one serving"`
	Fat      *float64 `json:"fat,omitempty" jsonschema:"New grams of fat in one serving"`
	Carbs    *float64 `json:"carbs,omitempty" jsonschema:"New grams of carbohydrates in one serving"`
	mcpFoodFields
}

type mcpUpdateCustomFoodResponse struct {
	FoodID   int64    `json:"food_id"`
	Name     string   `json:"name"`
	Serving  string   `json:"serving"`
	Grams    *float64 `json:"grams,omitempty"`
	Calories float64  `json:"calories"`
	Protein  float64  `json:"protein"`
	Fat      float64  `json:"fat"`
	Carbs    float64  `json:"carbs"`
	mcpFoodFields
}

func (h handler) mcpUpdateCustomFood(ctx context.Context, call toolRequest[mcpUpdateCustomFoodRequest]) (mcpUpdateCustomFoodResponse, error) {
	result, err := h.foodUsecase.UpdateCustomFood(ctx, food.UpdateCustomFoodRequest{
		Session:  call.Session,
		Day:      call.Input.Day,
		FoodID:   call.Input.FoodID,
		Name:     call.Input.Name,
		Serving:  call.Input.Serving,
		Grams:    call.Input.Grams,
		Calories: call.Input.Calories,
		Protein:  call.Input.Protein,
		Fat:      call.Input.Fat,
		Carbs:    call.Input.Carbs,
		Fields:   foodfields.Details(call.Input.mcpFoodFields),
	})
	if err != nil {
		return mcpUpdateCustomFoodResponse{}, fmt.Errorf("MCP update_custom_food: food %d: %w", call.Input.FoodID, err)
	}

	response := mcpUpdateCustomFoodResponse{
		FoodID:   result.FoodID,
		Name:     result.Name,
		Serving:  result.Serving,
		Grams:    result.Grams,
		Calories: result.Calories,
		Protein:  result.Protein,
		Fat:      result.Fat,
		Carbs:    result.Carbs,
	}
	if result.Fields != nil {
		response.mcpFoodFields = mcpFoodFields(*result.Fields)
	}

	return response, nil
}

type mcpDeleteCustomFoodRequest struct {
	Day    string `json:"day" jsonschema:"Diary date as YYYY-MM-DD"`
	FoodID int64  `json:"food_id" jsonschema:"ID of the private FatSecret food to delete"`
}

type mcpDeleteCustomFoodResponse struct {
	Deleted bool `json:"deleted"`
}

func (h handler) mcpDeleteCustomFood(ctx context.Context, call toolRequest[mcpDeleteCustomFoodRequest]) (mcpDeleteCustomFoodResponse, error) {
	deleted, err := h.foodUsecase.DeleteCustomFood(ctx, food.DeleteCustomFoodRequest{
		Session: call.Session,
		Day:     call.Input.Day,
		FoodID:  call.Input.FoodID,
	})
	if err != nil {
		return mcpDeleteCustomFoodResponse{}, fmt.Errorf("MCP delete_custom_food: food %d: %w", call.Input.FoodID, err)
	}

	return mcpDeleteCustomFoodResponse{Deleted: deleted}, nil
}

const internalErrorMessage = "Internal server error."

type toolFailure struct {
	Tool  string
	Cause error
}

func (h handler) mcpToolError(ctx context.Context, failure toolFailure) error {
	for _, outcome := range []error{diary.ErrWriteUnconfirmed, food.ErrCreateUnconfirmed, food.ErrWriteUnconfirmed} {
		if errors.Is(failure.Cause, outcome) {
			level := slog.LevelError
			if errors.Is(failure.Cause, diary.ErrEntryMismatch) {
				level = slog.LevelWarn
			}
			slog.Log(ctx, level, "unconfirmed FatSecret write", "tool", failure.Tool, "error", failure.Cause)

			setToolOutcome(ctx, "unconfirmed")

			if errors.Is(failure.Cause, fatsecret.ErrRateLimitTimeout) {
				return fmt.Errorf("%s %w", fatsecret.ErrRateLimitTimeout, outcome)
			}

			return outcome
		}
	}

	if errors.Is(failure.Cause, session.ErrCookieUnavailable) || errors.Is(failure.Cause, session.ErrCookieExpired) {
		link, err := h.cookieUpdateURL(ctx)
		if err != nil {
			slog.ErrorContext(ctx, "create FatSecret cookie update link", "tool", failure.Tool, "error", err)

			setToolOutcome(ctx, "internal_error")

			return errors.New("FatSecret session is missing or expired and a refresh link could not be created")
		}

		setToolOutcome(ctx, "request_error")

		return fmt.Errorf("FatSecret session is missing or expired. Open this one-time link in your browser, paste the full Cookie header from a signed-in FatSecret diary request, then retry in this chat: %s", link)
	}

	var message requesterror.Message
	if errors.As(failure.Cause, &message) {
		setToolOutcome(ctx, "request_error")

		return message
	}
	slog.ErrorContext(ctx, "MCP tool failed", "tool", failure.Tool, "error", failure.Cause)

	setToolOutcome(ctx, "internal_error")

	return errors.New(internalErrorMessage)
}

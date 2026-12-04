package diary

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/session"
	"fatsecret-mcp/internal/utils/diarydate"
	"fatsecret-mcp/internal/utils/requesterror"
)

type foodUsecase interface {
	CreateCustomFood(context.Context, food.CreateCustomFoodRequest) (food.CreateCustomFoodResponse, error)
	ListPortions(context.Context, food.ListPortionsRequest) ([]food.Portion, error)
}

type Usecase struct {
	diaryRepo   repository
	foodUsecase foodUsecase
}

func NewUsecase(diaryRepo repository, foodUsecase foodUsecase) *Usecase {
	return &Usecase{
		diaryRepo:   diaryRepo,
		foodUsecase: foodUsecase,
	}
}

type CreateDiaryEntryRequest struct {
	Session    session.Session
	CustomFood *food.CustomFood
	FoodID     int64
	Name       string
	Meal       string
	Amount     float64
	PortionID  *int64
	Day        string
}

func (input CreateDiaryEntryRequest) Validate() error {
	if input.Amount < 0 || math.IsNaN(input.Amount) || math.IsInf(input.Amount, 0) {
		return requesterror.Message("custom food serving amount must be finite and positive")
	}

	switch input.Meal {
	case "breakfast", "lunch", "dinner", "other":
	default:
		return requesterror.Message("meal must be breakfast, lunch, dinner, or other")
	}

	if input.CustomFood == nil {
		if input.FoodID <= 0 {
			return requesterror.Message("an existing food requires a positive food ID")
		}

		return nil
	}
	if input.FoodID != 0 || input.PortionID != nil {
		return requesterror.Message("a new private food cannot have an existing food or portion ID")
	}

	return nil
}

func (input CreateDiaryEntryRequest) EpochDay() (int64, error) {
	day, err := diarydate.EpochDay(input.Day)
	if err != nil {
		return 0, fmt.Errorf("diary usecase: parse day for CreateDiaryEntry: %w", err)
	}

	return day, nil
}

type CreateDiaryEntryResponse struct {
	Status         string
	FoodID         int64
	Day            string
	Meal           string
	NutritionBasis string
	Entry          *DiaryEntry
	Portions       []food.Portion
	Detail         string
}

func (u *Usecase) CreateDiaryEntry(ctx context.Context, input CreateDiaryEntryRequest) (CreateDiaryEntryResponse, error) {
	err := input.Validate()
	if err != nil {
		return CreateDiaryEntryResponse{}, fmt.Errorf("diary usecase: validate new FatSecret diary entry: %w", err)
	}

	epochDay, err := input.EpochDay()
	if err != nil {
		return CreateDiaryEntryResponse{}, fmt.Errorf("diary usecase: validate FatSecret diary entry date: %w", err)
	}

	result := CreateDiaryEntryResponse{
		Day:    input.Day,
		Meal:   input.Meal,
		FoodID: input.FoodID,
	}
	if input.CustomFood != nil {
		custom := *input.CustomFood
		custom.Name = input.Name
		input.CustomFood = &custom

		created, err := u.foodUsecase.CreateCustomFood(ctx, food.CreateCustomFoodRequest{
			Session: input.Session,
			Day:     epochDay,
			Food:    custom,
		})
		result.FoodID = created.FoodID
		result.NutritionBasis = input.CustomFood.NutritionBasis
		if errors.Is(err, food.ErrCreateUnconfirmed) {
			result.Status = "food_create_unknown"

			return result, fmt.Errorf("diary usecase: create private food for diary: %w", err)
		}
		if err != nil {
			if created.FoodID != 0 {
				result.Status = "food_created"
				result.Detail = "Retry create_diary_entry with this food_id and the same full name."

				return result, fmt.Errorf("diary usecase: create private food for diary: %w", err)
			}

			return result, fmt.Errorf("diary usecase: prepare private food for FatSecret diary on %s: %w", input.Day, err)
		}

		input.Name = created.Name
		input.FoodID = created.FoodID
		input.PortionID = &created.PortionID
	}

	if input.PortionID == nil {
		portions, err := u.foodUsecase.ListPortions(ctx, food.ListPortionsRequest{
			Session: input.Session,
			FoodID:  input.FoodID,
			Day:     epochDay,
		})
		if err != nil {
			return result, fmt.Errorf("diary usecase: find portions for FatSecret food %d: %w", input.FoodID, err)
		}
		if len(portions) == 0 {
			return result, requesterror.Message("this FatSecret food has no available portions")
		}
		if len(portions) > 1 || (portions[0].Grams && input.Amount == 0) {
			result.Status = "portion_required"
			result.Portions = portions
			result.Detail = "Choose a portion and retry with its portion_id. For a gram portion, specify the amount in grams."

			return result, nil
		}
		input.PortionID = &portions[0].ID
	}
	if input.Amount == 0 {
		input.Amount = 1
	}

	entry, err := u.diaryRepo.CreateDiaryEntry(ctx, RepositoryCreateDiaryEntryRequest{
		Entry:    input,
		EpochDay: epochDay,
	})
	if err != nil {
		if input.CustomFood == nil {
			return result, fmt.Errorf("diary usecase: record food %d in the FatSecret diary for %s: %w", input.FoodID, input.Day, err)
		}
		if errors.Is(err, ErrWriteUnconfirmed) {
			result.Status = "diary_write_unknown"
		} else {
			result.Status = "food_created"
			result.Detail = "Use the existing food_id when recording the diary entry."
		}

		return result, fmt.Errorf("diary usecase: record newly created food %d: %w", input.FoodID, err)
	}

	result.Status = "logged"
	result.Entry = &entry

	return result, nil
}

type ListDiaryEntriesRequest struct {
	Session session.Session
	Day     string
}

func (input ListDiaryEntriesRequest) EpochDay() (int64, error) {
	day, err := diarydate.EpochDay(input.Day)
	if err != nil {
		return 0, fmt.Errorf("diary usecase: parse day for ListDiaryEntries: %w", err)
	}

	return day, nil
}

type ListDiaryEntriesResponse struct {
	Day     string
	Entries []DiaryEntry
}

func (u *Usecase) ListDiaryEntries(ctx context.Context, input ListDiaryEntriesRequest) (ListDiaryEntriesResponse, error) {
	epochDay, err := input.EpochDay()
	if err != nil {
		return ListDiaryEntriesResponse{}, fmt.Errorf("diary usecase: validate FatSecret diary listing date: %w", err)
	}

	entries, err := u.diaryRepo.ListDiaryEntries(ctx, RepositoryListDiaryEntriesRequest{
		AuthCookie: input.Session.AuthCookie,
		EpochDay:   epochDay,
	})
	if err != nil {
		return ListDiaryEntriesResponse{}, fmt.Errorf("diary usecase: list FatSecret diary entries on %s: %w", input.Day, err)
	}

	for i := range entries {
		entries[i].Day = input.Day
	}

	return ListDiaryEntriesResponse{
		Day:     input.Day,
		Entries: entries,
	}, nil
}

type UpdateDiaryEntryRequest struct {
	Session   session.Session
	Day       string
	EntryID   int64
	Name      *string
	Meal      *string
	Amount    *float64
	PortionID *int64
}

func (input *UpdateDiaryEntryRequest) ValidateAndNormalize() error {
	if input.Name != nil {
		input.Name = new(strings.TrimSpace(*input.Name))
	}

	if input.EntryID <= 0 {
		return requesterror.Message("entry_id must be positive")
	}
	if input.Name == nil && input.Meal == nil && input.Amount == nil && input.PortionID == nil {
		return requesterror.Message("at least one diary entry field is required")
	}
	if input.Name != nil {
		if *input.Name == "" || len(*input.Name) > 250 {
			return requesterror.Message("entry name must be between 1 and 250 bytes")
		}
	}
	if input.Meal != nil {
		switch *input.Meal {
		case "breakfast", "lunch", "dinner", "other":
		default:
			return requesterror.Message("meal must be breakfast, lunch, dinner, or other")
		}
	}
	if input.Amount != nil && (*input.Amount <= 0 || math.IsNaN(*input.Amount) || math.IsInf(*input.Amount, 0)) {
		return requesterror.Message("amount must be a finite positive number")
	}
	if input.PortionID != nil && *input.PortionID < 0 {
		return requesterror.Message("portion_id must be zero or greater")
	}

	return nil
}

func (input UpdateDiaryEntryRequest) EpochDay() (int64, error) {
	day, err := diarydate.EpochDay(input.Day)
	if err != nil {
		return 0, fmt.Errorf("diary usecase: parse day for UpdateDiaryEntry: %w", err)
	}

	return day, nil
}

func (u *Usecase) UpdateDiaryEntry(ctx context.Context, input UpdateDiaryEntryRequest) (DiaryEntry, error) {
	err := input.ValidateAndNormalize()
	if err != nil {
		return DiaryEntry{}, fmt.Errorf("diary usecase: validate diary entry update: %w", err)
	}

	epochDay, err := input.EpochDay()
	if err != nil {
		return DiaryEntry{}, fmt.Errorf("diary usecase: validate FatSecret diary date for entry %d: %w", input.EntryID, err)
	}

	entry, err := u.diaryRepo.UpdateDiaryEntry(ctx, RepositoryUpdateDiaryEntryRequest{
		Entry:    input,
		EpochDay: epochDay,
	})
	if err != nil {
		return DiaryEntry{}, fmt.Errorf("diary usecase: update FatSecret diary entry %d on %s: %w", input.EntryID, input.Day, err)
	}

	return entry, nil
}

type DeleteDiaryEntryRequest struct {
	Session session.Session
	EntryID int64
	Day     string
}

func (input DeleteDiaryEntryRequest) Validate() error {
	if input.EntryID <= 0 {
		return requesterror.Message("entry_id must be positive")
	}

	return nil
}

func (input DeleteDiaryEntryRequest) EpochDay() (int64, error) {
	day, err := diarydate.EpochDay(input.Day)
	if err != nil {
		return 0, fmt.Errorf("diary usecase: parse day for DeleteDiaryEntry: %w", err)
	}

	return day, nil
}

func (u *Usecase) DeleteDiaryEntry(ctx context.Context, input DeleteDiaryEntryRequest) (bool, error) {
	err := input.Validate()
	if err != nil {
		return false, fmt.Errorf("diary usecase: validate diary entry deletion: %w", err)
	}

	epochDay, err := input.EpochDay()
	if err != nil {
		return false, fmt.Errorf("diary usecase: validate FatSecret diary date for entry %d: %w", input.EntryID, err)
	}

	deleted, err := u.diaryRepo.DeleteDiaryEntry(ctx, RepositoryDeleteDiaryEntryRequest{
		AuthCookie: input.Session.AuthCookie,
		EntryID:    input.EntryID,
		EpochDay:   epochDay,
	})
	if err != nil {
		return false, fmt.Errorf("diary usecase: delete FatSecret diary entry %d on %s: %w", input.EntryID, input.Day, err)
	}

	return deleted, nil
}

const (
	maxSearchDays           = 31
	defaultSearchEntryLimit = 20
)

type SearchDiaryFoodsRequest struct {
	Session      session.Session
	Query        string
	Day          string
	HistoryStart string
}

// EpochDay parses the final day shared by the diary and custom-food searches.
func (input SearchDiaryFoodsRequest) EpochDay() (int64, error) {
	day, err := diarydate.EpochDay(input.Day)
	if err != nil {
		return 0, fmt.Errorf("diary usecase: parse food search date: %w", err)
	}

	return day, nil
}

// HistoryDays returns the validated inclusive range of diary days.
func (input SearchDiaryFoodsRequest) HistoryDays() (int64, int64, error) {
	day, err := input.EpochDay()
	if err != nil {
		return 0, 0, fmt.Errorf("diary usecase: validate diary history end: %w", err)
	}
	start := max(0, day-6)
	if input.HistoryStart != "" {
		start, err = diarydate.EpochDay(input.HistoryStart)
		if err != nil {
			return 0, 0, fmt.Errorf("diary usecase: validate food search history start: %w", err)
		}
	}
	if start > day || day-start >= maxSearchDays {
		return 0, 0, requesterror.Message(fmt.Sprintf("food search history must cover 1–%d days", maxSearchDays))
	}

	return start, day, nil
}

type SearchDiaryFoodsResponse struct {
	Foods   []food.FoodItem
	HasMore bool
}

func (u *Usecase) SearchDiaryFoods(ctx context.Context, request SearchDiaryFoodsRequest) (SearchDiaryFoodsResponse, error) {
	start, day, err := request.HistoryDays()
	if err != nil {
		return SearchDiaryFoodsResponse{}, fmt.Errorf("diary usecase: parse food search history dates: %w", err)
	}

	result, err := u.diaryRepo.SearchDiaryFoods(ctx, RepositorySearchDiaryFoodsRequest{
		AuthCookie: request.Session.AuthCookie,
		Query:      request.Query,
		StartDay:   start,
		EndDay:     day,
		Limit:      defaultSearchEntryLimit,
	})
	if err != nil {
		return SearchDiaryFoodsResponse{}, fmt.Errorf("diary usecase: search FatSecret diary history: %w", err)
	}

	return result, nil
}

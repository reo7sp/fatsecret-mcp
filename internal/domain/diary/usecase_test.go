package diary

import (
	"context"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/utils/foodfields"
)

func TestCreateDiaryEntryValidationLeavesDefaultsToUsecase(t *testing.T) {
	portion := int64(1)
	input := CreateDiaryEntryRequest{
		Day:       "1970-01-02",
		FoodID:    42,
		PortionID: &portion,
		Name:      "Burger",
		Meal:      "dinner",
	}
	require.NoError(t, input.Validate())
	require.Zero(t, input.Amount)

	expectedEntry := input
	expectedEntry.Amount = 1

	diaryRepo := NewMockRepository(gomock.NewController(t))
	diaryRepo.EXPECT().CreateDiaryEntry(gomock.Any(), RepositoryCreateDiaryEntryRequest{
		Entry:    expectedEntry,
		EpochDay: 1,
	}).Return(DiaryEntry{}, nil)

	diaryUsecase := NewUsecase(diaryRepo, nil)
	_, err := diaryUsecase.CreateDiaryEntry(t.Context(), input)
	require.NoError(t, err)
	require.Zero(t, input.Amount)
}

type availablePortionsUsecase struct {
	foodUsecase
	portions []food.Portion
}

func (u availablePortionsUsecase) ListPortions(context.Context, food.ListPortionsRequest) ([]food.Portion, error) {
	return u.portions, nil
}

func TestCreateDiaryEntryResolvesPortionBeforeWriting(t *testing.T) {
	serving := food.Portion{ID: 0, Label: "serving"}
	grams := food.Portion{ID: 3, Label: "grams", Grams: true}
	for _, testCase := range []struct {
		name       string
		portions   []food.Portion
		amount     float64
		wantAmount float64
	}{
		{name: "one serving", portions: []food.Portion{serving}, wantAmount: 1},
		{name: "one gram portion with specified weight", portions: []food.Portion{grams}, amount: 250, wantAmount: 250},
		{name: "one gram portion without weight", portions: []food.Portion{grams}},
		{name: "multiple portions", portions: []food.Portion{serving, grams}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			repository := NewMockRepository(gomock.NewController(t))
			request := CreateDiaryEntryRequest{
				FoodID: 42,
				Name:   "Burger",
				Meal:   "dinner",
				Day:    "1970-01-02",
				Amount: testCase.amount,
			}
			if testCase.wantAmount != 0 {
				expected := request
				expected.PortionID = &testCase.portions[0].ID
				expected.Amount = testCase.wantAmount
				repository.EXPECT().CreateDiaryEntry(gomock.Any(), RepositoryCreateDiaryEntryRequest{
					Entry:    expected,
					EpochDay: 1,
				}).Return(DiaryEntry{EntryID: 11}, nil)
			}

			usecase := NewUsecase(repository, availablePortionsUsecase{portions: testCase.portions})
			result, err := usecase.CreateDiaryEntry(t.Context(), request)
			require.NoError(t, err)
			if testCase.wantAmount == 0 {
				require.Equal(t, "portion_required", result.Status)
				require.Equal(t, testCase.portions, result.Portions)
				require.Nil(t, result.Entry)

				return
			}
			require.Equal(t, "logged", result.Status)
			require.NotNil(t, result.Entry)
			require.EqualValues(t, 11, result.Entry.EntryID)
		})
	}
}

type foodCreation struct {
	foodUsecase
	result food.CreateCustomFoodResponse
	err    error
}

func (f foodCreation) CreateCustomFood(context.Context, food.CreateCustomFoodRequest) (food.CreateCustomFoodResponse, error) {
	return f.result, f.err
}

func TestCreateDiaryEntryKeepsFullBrandedFoodName(t *testing.T) {
	portionID := int64(8)
	input := CreateDiaryEntryRequest{
		Name: "Grow Food Боул с бурым рисом, треской и овощами",
		Meal: "lunch",
		Day:  "1970-01-02",
		CustomFood: &food.CustomFood{
			Fields:         foodfields.Details{BrandName: new("  Grow Food  ")},
			NutritionBasis: "estimated",
		},
	}
	expectedEntry := input
	expectedEntry.FoodID = 42
	expectedEntry.PortionID = &portionID
	expectedEntry.Amount = 1

	expectedFood := *input.CustomFood
	expectedFood.Name = input.Name
	expectedEntry.CustomFood = &expectedFood

	diaryRepo := NewMockRepository(gomock.NewController(t))
	diaryRepo.EXPECT().CreateDiaryEntry(gomock.Any(), RepositoryCreateDiaryEntryRequest{
		Entry:    expectedEntry,
		EpochDay: 1,
	}).Return(DiaryEntry{EntryID: 11, Name: expectedEntry.Name}, nil)

	diaryUsecase := NewUsecase(diaryRepo, foodCreation{
		result: food.CreateCustomFoodResponse{FoodID: 42, Name: input.Name, PortionID: portionID},
	})
	result, err := diaryUsecase.CreateDiaryEntry(t.Context(), input)
	require.NoError(t, err)
	require.NotNil(t, result.Entry)
	require.Equal(t, expectedEntry.Name, result.Entry.Name)
	require.Empty(t, input.CustomFood.Name)
}

func TestCreateDiaryEntryReportsPartialWrites(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		foodID                int64
		foodErr, errorAtDiary error
		wantStatus            string
		wantWrites            int
	}{
		{"unconfirmed food creation", 0, food.ErrCreateUnconfirmed, nil, "food_create_unknown", 0},
		{"food created, portions unavailable", 42, context.DeadlineExceeded, nil, "food_created", 0},
		{"food created, diary write unconfirmed", 42, nil, ErrWriteUnconfirmed, "diary_write_unknown", 1},
		{"food created, diary unavailable", 42, nil, context.DeadlineExceeded, "food_created", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diaryRepo := NewMockRepository(gomock.NewController(t))
			diaryRepo.EXPECT().CreateDiaryEntry(gomock.Any(), gomock.Any()).Return(DiaryEntry{}, tc.errorAtDiary).Times(tc.wantWrites)

			diaryUsecase := NewUsecase(diaryRepo, foodCreation{result: food.CreateCustomFoodResponse{FoodID: tc.foodID}, err: tc.foodErr})
			result, err := diaryUsecase.CreateDiaryEntry(t.Context(), CreateDiaryEntryRequest{
				Name:       "Burger",
				CustomFood: &food.CustomFood{NutritionBasis: "estimated"},
				Meal:       "dinner",
				Day:        "2026-03-01",
			})
			cause := tc.foodErr
			if cause == nil {
				cause = tc.errorAtDiary
			}
			require.ErrorIs(t, err, cause)
			require.Equal(t, tc.wantStatus, result.Status)
			require.Equal(t, tc.foodID, result.FoodID)
			require.Nil(t, result.Entry)
		})
	}
}

func TestSearchDiaryFoodsReadsDiaryHistory(t *testing.T) {
	diaryRepo := NewMockRepository(gomock.NewController(t))
	history := SearchDiaryFoodsResponse{Foods: []food.FoodItem{{FoodID: 2, Name: "Burger"}}, HasMore: true}
	diaryRepo.EXPECT().SearchDiaryFoods(gomock.Any(), RepositorySearchDiaryFoodsRequest{
		Query:    "burger",
		StartDay: 1,
		EndDay:   7,
		Limit:    defaultSearchEntryLimit,
	}).Return(history, nil)

	diaryUsecase := NewUsecase(diaryRepo, nil)
	result, err := diaryUsecase.SearchDiaryFoods(t.Context(), SearchDiaryFoodsRequest{Day: "1970-01-08", Query: "burger"})
	require.NoError(t, err)
	require.Equal(t, history, result)
}

func TestSearchDiaryFoodsRejectsInvalidInputBeforeReadingDiary(t *testing.T) {
	diaryUsecase := NewUsecase(nil, nil)

	for _, testCase := range []struct {
		name      string
		input     SearchDiaryFoodsRequest
		wantError string
	}{
		{
			name:      "reversed dates",
			input:     SearchDiaryFoodsRequest{Query: "soup", HistoryStart: "2026-03-02", Day: "2026-03-01"},
			wantError: "1–31 days",
		},
		{
			name:      "range exceeds 31 days",
			input:     SearchDiaryFoodsRequest{Query: "soup", HistoryStart: "2026-03-01", Day: "2026-04-01"},
			wantError: "1–31 days",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := diaryUsecase.SearchDiaryFoods(context.Background(), testCase.input)
			require.ErrorContains(t, err, testCase.wantError)
		})
	}
}

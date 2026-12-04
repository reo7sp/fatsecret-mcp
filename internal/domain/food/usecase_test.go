package food

import (
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/domain/session"
)

func TestUpdateCustomFoodPreservesExplicitZero(t *testing.T) {
	access := session.Session{AuthCookie: "test-ticket"}
	upstreamError := errors.New("editor unavailable")
	calories := 0.0
	input := UpdateCustomFoodRequest{
		Session:  access,
		Day:      "1970-01-02",
		FoodID:   42,
		Calories: &calories,
	}
	foodRepo := NewMockRepository(gomock.NewController(t))
	foodRepo.EXPECT().UpdateCustomFood(gomock.Any(), RepositoryUpdateCustomFoodRequest{
		Food:     input,
		EpochDay: 1,
	}).Return(CustomFoodDetails{}, upstreamError)

	foodUsecase := NewUsecase(foodRepo)
	_, err := foodUsecase.UpdateCustomFood(t.Context(), input)
	require.ErrorIs(t, err, upstreamError)
}

func TestCustomFoodValidationDoesNotChangeInput(t *testing.T) {
	input := CustomFood{Name: "  Burger  ", NutritionBasis: "estimated"}
	require.NoError(t, input.Validate())
	require.Equal(t, "  Burger  ", input.Name)
	require.Empty(t, input.Serving)

	input.Grams = new(float64)
	require.ErrorContains(t, input.Validate(), "grams")
	require.Equal(t, "  Burger  ", input.Name)
	require.Empty(t, input.Serving)
}

func TestCreateCustomFoodSelectsServingAndPreservesCreatedID(t *testing.T) {
	for _, tc := range []struct {
		name      string
		portions  []Portion
		wantError string
	}{
		{"named portion", []Portion{{ID: 1, Label: "g", Grams: true}, {ID: 2, Label: "1 Burger"}}, ""},
		{"grams only", []Portion{{ID: 1, Label: "g", Grams: true}}, "could not identify"},
		{"ambiguous serving", []Portion{{ID: 2, Label: "burger"}, {ID: 3, Label: "1 burger"}}, "multiple portions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := CreateCustomFoodRequest{
				Food: CustomFood{Name: " Burger ", Serving: "burger", NutritionBasis: "estimated"},
			}
			expectedFood := input.Food
			expectedFood.Name = "Burger"

			foodRepo := NewMockRepository(gomock.NewController(t))
			gomock.InOrder(
				foodRepo.EXPECT().ListCustomFoods(gomock.Any(), ListCustomFoodsRequest{Query: "Burger"}).Return(nil, nil),
				foodRepo.EXPECT().CreateCustomFood(gomock.Any(), RepositoryCreateCustomFoodRequest{Food: expectedFood}).Return(int64(42), nil),
				foodRepo.EXPECT().ListFoodPortions(gomock.Any(), ListFoodPortionsRequest{FoodID: 42}).Return(Portions{Portions: tc.portions}, nil),
			)

			foodUsecase := NewUsecase(foodRepo)
			created, err := foodUsecase.CreateCustomFood(t.Context(), input)
			require.EqualValues(t, 42, created.FoodID)
			require.Equal(t, "Burger", created.Name)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.Zero(t, created.PortionID)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, 2, created.PortionID)
		})
	}
}

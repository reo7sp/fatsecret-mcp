package foodfatsecret

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/clients/fatsecret"
	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/session"
)

type failedFoodWriteClient struct {
	client
	err error
}

func (failedFoodWriteClient) ListCustomFoods(context.Context, fatsecret.ListCustomFoodsRequest) (fatsecret.ListCustomFoodsResponse, error) {
	return fatsecret.ListCustomFoodsResponse{}, nil
}

func (c failedFoodWriteClient) CreateCustomFood(context.Context, fatsecret.CreateCustomFoodRequest) (fatsecret.CreateCustomFoodResponse, error) {
	return fatsecret.CreateCustomFoodResponse{FoodID: 17}, c.err
}

func (c failedFoodWriteClient) UpdateCustomFood(context.Context, fatsecret.UpdateCustomFoodRequest) (fatsecret.UpdateCustomFoodResponse, error) {
	return fatsecret.UpdateCustomFoodResponse{}, c.err
}

func TestUnconfirmedCreatePreservesFoodID(t *testing.T) {
	foodUsecase := NewUsecase(failedFoodWriteClient{err: fatsecret.ErrCreateUnconfirmed})
	result, err := foodUsecase.CreateCustomFood(t.Context(), food.CreateCustomFoodRequest{
		Food: food.CustomFood{Name: "Burger", NutritionBasis: "estimated"},
	})
	require.ErrorIs(t, err, food.ErrCreateUnconfirmed)
	require.EqualValues(t, 17, result.FoodID)
}

func TestUpdateCustomFoodReturnsDomainErrors(t *testing.T) {
	for _, tc := range []struct {
		name           string
		upstream, want error
	}{
		{"missing food", fatsecret.ErrCustomFoodNotFound, food.ErrCustomFoodNotFound},
		{"expired cookie", fatsecret.ErrSessionExpired, session.ErrCookieExpired},
		{"uncertain write", fatsecret.ErrWriteUnconfirmed, food.ErrWriteUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			foodUsecase := NewUsecase(failedFoodWriteClient{err: tc.upstream})
			name := "Burger"
			result, err := foodUsecase.UpdateCustomFood(t.Context(), food.UpdateCustomFoodRequest{
				Day:    "2026-03-01",
				FoodID: 17,
				Name:   &name,
			})
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, result)
		})
	}
}

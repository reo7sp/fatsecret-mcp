package foodfatsecret

import (
	"context"
	"errors"
	"fmt"

	"fatsecret-mcp/internal/clients/fatsecret"
	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/session"
)

type client interface {
	CreateCustomFood(context.Context, fatsecret.CreateCustomFoodRequest) (fatsecret.CreateCustomFoodResponse, error)
	ListCustomFoods(context.Context, fatsecret.ListCustomFoodsRequest) (fatsecret.ListCustomFoodsResponse, error)
	UpdateCustomFood(context.Context, fatsecret.UpdateCustomFoodRequest) (fatsecret.UpdateCustomFoodResponse, error)
	DeleteCustomFood(context.Context, fatsecret.DeleteCustomFoodRequest) (fatsecret.DeleteCustomFoodResponse, error)
	ListFoodPortions(context.Context, fatsecret.ListFoodPortionsRequest) (fatsecret.ListFoodPortionsResponse, error)
}

type repository struct {
	client client
}

func NewUsecase(client client) *food.Usecase {
	return food.NewUsecase(&repository{client: client})
}

func (r *repository) CreateCustomFood(ctx context.Context, request food.RepositoryCreateCustomFoodRequest) (int64, error) {
	response, err := r.client.CreateCustomFood(ctx, fatsecret.CreateCustomFoodRequest{
		AuthCookie: request.AuthCookie,
		Day:        request.EpochDay,
		Name:       request.Food.Name,
		Serving:    request.Food.Serving,
		Grams:      request.Food.Grams,
		Calories:   request.Food.Calories,
		Protein:    request.Food.Protein,
		Fat:        request.Food.Fat,
		Carbs:      request.Food.Carbs,
		Fields:     request.Food.Fields,
	})
	if err != nil {
		return response.FoodID, foodError(fmt.Sprintf("create private FatSecret food for day %d", request.EpochDay), err)
	}

	return response.FoodID, nil
}

func (r *repository) ListCustomFoods(ctx context.Context, request food.ListCustomFoodsRequest) ([]food.FoodItem, error) {
	response, err := r.client.ListCustomFoods(ctx, fatsecret.ListCustomFoodsRequest{
		AuthCookie:   request.AuthCookie,
		Day:          request.EpochDay,
		Query:        request.Query,
		IncludeBrand: request.IncludeBrand,
	})
	if err != nil {
		return nil, foodError(fmt.Sprintf("list private FatSecret foods for day %d", request.EpochDay), err)
	}

	foods := make([]food.FoodItem, 0, len(response.Foods))
	for _, item := range response.Foods {
		foods = append(foods, food.FoodItem{
			FoodID: item.FoodID,
			Name:   item.Name,
			Brand:  item.Brand,
		})
	}

	return foods, nil
}

func (r *repository) UpdateCustomFood(ctx context.Context, request food.RepositoryUpdateCustomFoodRequest) (food.CustomFoodDetails, error) {
	response, err := r.client.UpdateCustomFood(ctx, fatsecret.UpdateCustomFoodRequest{
		AuthCookie: request.Food.Session.AuthCookie,
		Day:        request.EpochDay,
		FoodID:     request.Food.FoodID,
		Name:       request.Food.Name,
		Serving:    request.Food.Serving,
		Grams:      request.Food.Grams,
		Calories:   request.Food.Calories,
		Protein:    request.Food.Protein,
		Fat:        request.Food.Fat,
		Carbs:      request.Food.Carbs,
		Fields:     request.Food.Fields,
	})
	if err != nil {
		return food.CustomFoodDetails{}, foodError(fmt.Sprintf("update private FatSecret food %d for %s", request.Food.FoodID, request.Food.Day), err)
	}

	return food.CustomFoodDetails(response.Food), nil
}

func (r *repository) DeleteCustomFood(ctx context.Context, request food.RepositoryDeleteCustomFoodRequest) (bool, error) {
	response, err := r.client.DeleteCustomFood(ctx, fatsecret.DeleteCustomFoodRequest{
		AuthCookie: request.AuthCookie,
		Day:        request.EpochDay,
		FoodID:     request.FoodID,
	})
	if err != nil {
		return false, foodError(fmt.Sprintf("delete private FatSecret food %d for day %d", request.FoodID, request.EpochDay), err)
	}

	return response.Deleted, nil
}

func (r *repository) ListFoodPortions(ctx context.Context, request food.ListFoodPortionsRequest) (food.Portions, error) {
	response, err := r.client.ListFoodPortions(ctx, fatsecret.ListFoodPortionsRequest{
		AuthCookie: request.AuthCookie,
		Day:        request.EpochDay,
		FoodID:     request.FoodID,
	})
	if err != nil {
		return food.Portions{}, foodError(fmt.Sprintf("list portions of FatSecret food %d for day %d", request.FoodID, request.EpochDay), err)
	}

	portions := make([]food.Portion, 0, len(response.Portions))
	for _, portion := range response.Portions {
		portions = append(portions, food.Portion(portion))
	}

	return food.Portions{
		FoodID:   response.FoodID,
		Name:     response.Name,
		Portions: portions,
	}, nil
}

func foodError(operation string, err error) error {
	switch {
	case errors.Is(err, fatsecret.ErrCreateUnconfirmed):
		err = errors.Join(food.ErrCreateUnconfirmed, err)
	case errors.Is(err, fatsecret.ErrWriteUnconfirmed):
		err = errors.Join(food.ErrWriteUnconfirmed, err)
	case errors.Is(err, fatsecret.ErrCustomFoodNotFound):
		err = food.ErrCustomFoodNotFound
	case errors.Is(err, fatsecret.ErrSessionExpired):
		err = session.ErrCookieExpired
	}

	return fmt.Errorf("FatSecret food repository: %s: %w", operation, err)
}

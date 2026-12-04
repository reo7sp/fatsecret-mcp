package food

import (
	"context"
	"errors"

	"fatsecret-mcp/internal/utils/fatsecretcookie"
	"fatsecret-mcp/internal/utils/requesterror"
)

var (
	ErrCreateUnconfirmed  = errors.New("FatSecret custom food creation outcome is unknown; inspect My Custom Foods before retrying")
	ErrWriteUnconfirmed   = errors.New("FatSecret custom food write outcome is unknown; inspect My Custom Foods before retrying")
	ErrCustomFoodNotFound = requesterror.Message("private food was not found in FatSecret My Custom Foods")
)

type RepositoryCreateCustomFoodRequest struct {
	AuthCookie fatsecretcookie.Auth
	Food       CustomFood
	EpochDay   int64
}

type ListCustomFoodsRequest struct {
	AuthCookie   fatsecretcookie.Auth
	EpochDay     int64
	Query        string
	IncludeBrand bool
}

type RepositoryUpdateCustomFoodRequest struct {
	Food     UpdateCustomFoodRequest
	EpochDay int64
}

type RepositoryDeleteCustomFoodRequest struct {
	AuthCookie fatsecretcookie.Auth
	FoodID     int64
	EpochDay   int64
}

type ListFoodPortionsRequest struct {
	AuthCookie fatsecretcookie.Auth
	FoodID     int64
	EpochDay   int64
}

//go:generate go tool mockgen -source=repository.go -destination=repository_mock_test.go -package=food -mock_names=repository=MockRepository

type repository interface {
	CreateCustomFood(context.Context, RepositoryCreateCustomFoodRequest) (int64, error)
	ListCustomFoods(context.Context, ListCustomFoodsRequest) ([]FoodItem, error)
	UpdateCustomFood(context.Context, RepositoryUpdateCustomFoodRequest) (CustomFoodDetails, error)
	DeleteCustomFood(context.Context, RepositoryDeleteCustomFoodRequest) (bool, error)

	ListFoodPortions(context.Context, ListFoodPortionsRequest) (Portions, error)
}

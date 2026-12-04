package food

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"fatsecret-mcp/internal/domain/session"
	"fatsecret-mcp/internal/utils/diarydate"
	"fatsecret-mcp/internal/utils/foodfields"
	"fatsecret-mcp/internal/utils/requesterror"
)

type Usecase struct {
	foodRepo repository
}

func NewUsecase(foodRepo repository) *Usecase {
	return &Usecase{
		foodRepo: foodRepo,
	}
}

type CreateCustomFoodRequest struct {
	Session session.Session
	Day     int64
	Food    CustomFood
}

type CreateCustomFoodResponse struct {
	FoodID    int64
	Name      string
	PortionID int64
}

// CreateCustomFood returns the confirmed food ID even if its serving cannot be resolved.
func (u *Usecase) CreateCustomFood(ctx context.Context, request CreateCustomFoodRequest) (CreateCustomFoodResponse, error) {
	err := request.Food.Validate()
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("validate private FatSecret food: %w", err)
	}

	request.Food.Name = strings.TrimSpace(request.Food.Name)
	request.Food.Serving = strings.TrimSpace(request.Food.Serving)
	if request.Food.Serving == "" {
		request.Food.Serving = "serving"
	}

	existing, err := u.foodRepo.ListCustomFoods(ctx, ListCustomFoodsRequest{
		AuthCookie: request.Session.AuthCookie,
		EpochDay:   request.Day,
		Query:      request.Food.Name,
	})
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("check for an existing private FatSecret food: %w", err)
	}
	for _, item := range existing {
		if strings.EqualFold(item.Name, request.Food.Name) {
			return CreateCustomFoodResponse{}, requesterror.Message(fmt.Sprintf("private food %q already exists (food_id %d). Retry create_diary_entry with the existing food_id", item.Name, item.FoodID))
		}
	}

	id, err := u.foodRepo.CreateCustomFood(ctx, RepositoryCreateCustomFoodRequest{
		AuthCookie: request.Session.AuthCookie,
		Food:       request.Food,
		EpochDay:   request.Day,
	})
	if errors.Is(err, ErrCreateUnconfirmed) {
		return CreateCustomFoodResponse{FoodID: id}, fmt.Errorf("confirm private FatSecret food %q: %w", request.Food.Name, err)
	}
	if err != nil {
		return CreateCustomFoodResponse{}, fmt.Errorf("create private FatSecret food %q: %w", request.Food.Name, err)
	}

	created := CreateCustomFoodResponse{FoodID: id, Name: request.Food.Name}
	portions, err := u.ListPortions(ctx, ListPortionsRequest{
		Session: request.Session,
		FoodID:  id,
		Day:     request.Day,
	})
	if err != nil {
		return created, fmt.Errorf("look up the serving of the newly created food %d: %w", id, err)
	}

	var serving *Portion
	for _, option := range portions {
		if option.Grams || (len(portions) > 1 && !strings.EqualFold(option.Label, request.Food.Serving) && !strings.EqualFold(option.Label, "1 "+request.Food.Serving)) {
			continue
		}
		if serving != nil {
			return created, fmt.Errorf("multiple portions match the serving of private food %d", id)
		}
		serving = &option
	}
	if serving == nil {
		return created, fmt.Errorf("could not identify the serving of private food %d", id)
	}
	created.PortionID = serving.ID

	return created, nil
}

type UpdateCustomFoodRequest struct {
	Session  session.Session
	Day      string
	FoodID   int64
	Name     *string
	Serving  *string
	Grams    *float64
	Calories *float64
	Protein  *float64
	Fat      *float64
	Carbs    *float64
	Fields   foodfields.Details
}

func (input UpdateCustomFoodRequest) Validate() error {
	if input.FoodID <= 0 {
		return requesterror.Message("food_id must be positive")
	}
	if input.Name == nil && input.Serving == nil && input.Grams == nil && input.Calories == nil &&
		input.Protein == nil && input.Fat == nil && input.Carbs == nil && input.Fields.Empty() {
		return requesterror.Message("at least one custom food field is required")
	}
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" || len(name) > 160 {
			return requesterror.Message("food name must be between 1 and 160 bytes")
		}
	}
	if input.Serving != nil {
		serving := strings.TrimSpace(*input.Serving)
		if serving == "" || len(serving) > 80 {
			return requesterror.Message("serving name must be between 1 and 80 bytes")
		}
	}
	if input.Grams != nil && (*input.Grams <= 0 || math.IsNaN(*input.Grams) || math.IsInf(*input.Grams, 0)) {
		return requesterror.Message("grams must be a finite positive number")
	}
	for _, value := range []*float64{input.Calories, input.Protein, input.Fat, input.Carbs} {
		if value != nil && (*value < 0 || math.IsNaN(*value) || math.IsInf(*value, 0)) {
			return requesterror.Message("nutrition values must be finite nonnegative numbers")
		}
	}

	return nil
}

func (u *Usecase) UpdateCustomFood(ctx context.Context, input UpdateCustomFoodRequest) (CustomFoodDetails, error) {
	err := input.Validate()
	if err != nil {
		return CustomFoodDetails{}, fmt.Errorf("validate private food update: %w", err)
	}

	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		input.Name = &name
	}
	if input.Serving != nil {
		serving := strings.TrimSpace(*input.Serving)
		input.Serving = &serving
	}

	epochDay, err := diarydate.EpochDay(input.Day)
	if err != nil {
		return CustomFoodDetails{}, fmt.Errorf("validate FatSecret diary date to update private food %d: %w", input.FoodID, err)
	}

	details, err := u.foodRepo.UpdateCustomFood(ctx, RepositoryUpdateCustomFoodRequest{
		Food:     input,
		EpochDay: epochDay,
	})
	if err != nil {
		return CustomFoodDetails{}, fmt.Errorf("update private food %d in FatSecret My Custom Foods: %w", input.FoodID, err)
	}

	return details, nil
}

type DeleteCustomFoodRequest struct {
	Session session.Session
	Day     string
	FoodID  int64
}

func (input DeleteCustomFoodRequest) Validate() error {
	if input.FoodID <= 0 {
		return requesterror.Message("food_id must be positive")
	}

	return nil
}

func (u *Usecase) DeleteCustomFood(ctx context.Context, request DeleteCustomFoodRequest) (bool, error) {
	err := request.Validate()
	if err != nil {
		return false, fmt.Errorf("validate FatSecret private food deletion: %w", err)
	}

	day, err := diarydate.EpochDay(request.Day)
	if err != nil {
		return false, fmt.Errorf("validate diary date for deleting FatSecret private food %d: %w", request.FoodID, err)
	}

	deleted, err := u.foodRepo.DeleteCustomFood(ctx, RepositoryDeleteCustomFoodRequest{
		AuthCookie: request.Session.AuthCookie,
		FoodID:     request.FoodID,
		EpochDay:   day,
	})
	if err != nil {
		return false, fmt.Errorf("delete FatSecret private food %d from My Custom Foods: %w", request.FoodID, err)
	}

	return deleted, nil
}

type SearchCustomFoodsRequest struct {
	Session session.Session
	Query   string
	Day     int64
}

func (u *Usecase) SearchCustomFoods(ctx context.Context, request SearchCustomFoodsRequest) ([]FoodItem, error) {
	foods, err := u.foodRepo.ListCustomFoods(ctx, ListCustomFoodsRequest{
		AuthCookie:   request.Session.AuthCookie,
		EpochDay:     request.Day,
		Query:        request.Query,
		IncludeBrand: true,
	})
	if err != nil {
		return nil, fmt.Errorf("search private FatSecret foods for day %d: %w", request.Day, err)
	}

	return foods, nil
}

type ListPortionsRequest struct {
	Session session.Session
	FoodID  int64
	Day     int64
}

func (u *Usecase) ListPortions(ctx context.Context, request ListPortionsRequest) ([]Portion, error) {
	result, err := u.foodRepo.ListFoodPortions(ctx, ListFoodPortionsRequest{
		AuthCookie: request.Session.AuthCookie,
		FoodID:     request.FoodID,
		EpochDay:   request.Day,
	})
	if err != nil {
		return nil, fmt.Errorf("list portions for FatSecret food %d: %w", request.FoodID, err)
	}

	return result.Portions, nil
}

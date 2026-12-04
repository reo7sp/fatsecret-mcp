package food

import (
	"math"
	"strings"

	"fatsecret-mcp/internal/utils/foodfields"
	"fatsecret-mcp/internal/utils/requesterror"
)

type CustomFood struct {
	Name           string
	Serving        string
	Grams          *float64
	Calories       float64
	Protein        float64
	Fat            float64
	Carbs          float64
	NutritionBasis string
	Fields         foodfields.Details
}

func (input *CustomFood) ValidateAndNormalize() error {
	input.Name = strings.TrimSpace(input.Name)
	input.Serving = strings.TrimSpace(input.Serving)
	if input.Serving == "" {
		input.Serving = "serving"
	}

	if input.Name == "" || len(input.Name) > 160 || len(input.Serving) > 80 {
		return requesterror.Message("valid food name and serving name are required")
	}

	switch input.NutritionBasis {
	case "published", "user_provided", "estimated":
	default:
		return requesterror.Message("nutrition_basis must be published, user_provided or estimated")
	}

	for _, value := range []float64{input.Calories, input.Protein, input.Fat, input.Carbs} {
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return requesterror.Message("nutrition values must be finite nonnegative numbers")
		}
	}
	if input.Grams != nil && (*input.Grams <= 0 || math.IsNaN(*input.Grams) || math.IsInf(*input.Grams, 0)) {
		return requesterror.Message("grams must be a finite positive number")
	}

	return nil
}

type Portion struct {
	ID    int64
	Label string
	Grams bool
}

type Portions struct {
	FoodID   int64
	Name     string
	Portions []Portion
}

type FoodItem struct {
	FoodID int64
	Name   string
	Brand  string
}

type CustomFoodDetails struct {
	FoodID   int64
	Name     string
	Serving  string
	Grams    *float64
	Calories float64
	Protein  float64
	Fat      float64
	Carbs    float64
	Fields   *foodfields.Details
}

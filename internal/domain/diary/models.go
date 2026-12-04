package diary

import "fatsecret-mcp/internal/domain/food"

type DiaryEntry struct {
	EntryID   int64
	FoodID    int64
	Name      string
	Day       string
	Meal      string
	Amount    float64
	PortionID int64
	Portion   string
	Calories  *float64
	Protein   *float64
	Fat       *float64
	Carbs     *float64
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

type ListDiaryEntriesResponse struct {
	Day     string
	Entries []DiaryEntry
}

type SearchDiaryFoodsResponse struct {
	Foods   []food.FoodItem
	HasMore bool
}

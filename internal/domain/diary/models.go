package diary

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

package diarydate

import (
	"time"

	"fatsecret-mcp/internal/utils/requesterror"
)

func EpochDay(day string) (int64, error) {
	parsed, err := time.Parse(time.DateOnly, day)
	if err != nil || parsed.Unix() < 0 || parsed.Format(time.DateOnly) != day {
		return 0, requesterror.Message("day is required in YYYY-MM-DD format and must be on or after 1970-01-01")
	}

	return parsed.Unix() / 86400, nil
}

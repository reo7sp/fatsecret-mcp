package diarydate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEpochDayUsesCanonicalDateAfterEpoch(t *testing.T) {
	day, err := EpochDay("1970-01-02")
	require.NoError(t, err)
	require.Equal(t, int64(1), day)

	for _, input := range []string{"1969-12-31", "2026-02-29", "2026-01-2", "2026-01-02T00:00:00Z"} {
		t.Run(input, func(t *testing.T) {
			_, err := EpochDay(input)
			require.Error(t, err)
		})
	}
}

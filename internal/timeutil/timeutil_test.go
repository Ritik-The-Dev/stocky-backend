package timeutil

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDayRangeIST(t *testing.T) {
	d := DateOnly(2026, time.December, 24)
	start, end := DayRangeIST(d)

	// 2026-12-24 00:00 IST == 2026-12-23 18:30 UTC
	require.Equal(t, time.Date(2026, 12, 23, 18, 30, 0, 0, time.UTC), start.UTC())
	// 2026-12-25 00:00 IST == 2026-12-24 18:30 UTC
	require.Equal(t, time.Date(2026, 12, 24, 18, 30, 0, 0, time.UTC), end.UTC())
}

func TestDateIST(t *testing.T) {
	// 2026-12-23 20:00 UTC is already 2026-12-24 01:30 IST.
	got := DateIST(time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC))
	require.Equal(t, DateOnly(2026, 12, 24), got)

	// 2026-12-23 18:00 UTC is 2026-12-23 23:30 IST, still the previous day.
	got = DateIST(time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC))
	require.Equal(t, DateOnly(2026, 12, 23), got)
}

func TestParseDate(t *testing.T) {
	d, err := ParseDate("2026-12-24")
	require.NoError(t, err)
	require.Equal(t, "2026-12-24", FormatDate(d))

	for _, bad := range []string{"", "24-12-2026", "2026-13-01", "2026-02-30", "2026-12-24T00:00:00Z"} {
		_, err := ParseDate(bad)
		require.Errorf(t, err, "expected %q to be rejected", bad)
	}
}

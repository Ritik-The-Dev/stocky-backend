package timeutil

import (
	"errors"
	"time"
	_ "time/tzdata" // embed tz database so Asia/Kolkata works on minimal images and Windows
)

// IST is the exchange timezone used for all business-day boundaries.
var IST = mustLoadIST()

func mustLoadIST() *time.Location {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		panic("timeutil: cannot load Asia/Kolkata: " + err.Error())
	}
	return loc
}

// DateOnly returns a date-only value represented as UTC midnight. All date-only
// values in the codebase use this representation so they can be compared with
// time.Time methods without time-of-day noise.
func DateOnly(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// DateIST converts an instant to its calendar date in IST.
func DateIST(t time.Time) time.Time {
	y, m, d := t.In(IST).Date()
	return DateOnly(y, m, d)
}

// TodayIST returns the current calendar date in IST.
func TodayIST(now time.Time) time.Time {
	return DateIST(now)
}

// DayRangeIST returns [start, end) as instants covering the given IST date.
func DayRangeIST(date time.Time) (time.Time, time.Time) {
	y, m, d := date.Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, IST)
	return start, start.AddDate(0, 0, 1)
}

// ParseDate parses YYYY-MM-DD into a date-only value.
func ParseDate(s string) (time.Time, error) {
	t, err := time.Parse("2006-01-02", s)
	if err != nil || t.Format("2006-01-02") != s {
		return time.Time{}, errors.New("date must be in YYYY-MM-DD format")
	}
	return DateOnly(t.Year(), t.Month(), t.Day()), nil
}

// FormatDate renders a date-only value as YYYY-MM-DD.
func FormatDate(d time.Time) string {
	return d.Format("2006-01-02")
}

// PreviousDay returns the date before d.
func PreviousDay(d time.Time) time.Time {
	return d.AddDate(0, 0, -1)
}

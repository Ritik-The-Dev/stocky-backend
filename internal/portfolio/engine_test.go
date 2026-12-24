package portfolio

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

func d(y int, m time.Month, day int) time.Time {
	return timeutil.DateOnly(y, m, day)
}

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestComputePositions_SimpleLots(t *testing.T) {
	asOf := d(2026, 12, 24)
	lots := []Lot{
		{RewardID: "r1", Symbol: "RELIANCE", Date: d(2026, 12, 24), Quantity: dec("10.5")},
		{RewardID: "r1", Symbol: "RELIANCE", Date: d(2026, 12, 24), Quantity: dec("-2.25")},
		{RewardID: "r2", Symbol: "TCS", Date: d(2026, 12, 24), Quantity: dec("3")},
	}
	pos := ComputePositions(asOf, lots, nil)
	require.Equal(t, "8.250000", pos["RELIANCE"].StringFixed(6))
	require.Equal(t, "3.000000", pos["TCS"].StringFixed(6))
	require.Len(t, pos, 2)
}

func TestComputePositions_SplitDateAware(t *testing.T) {
	actions := []CorporateAction{
		{ID: "a1", Type: "split", Symbol: "RELIANCE", Ratio: dec("2"), EffectiveDate: d(2026, 12, 20)},
	}
	lots := []Lot{
		{Symbol: "RELIANCE", Date: d(2026, 12, 19), Quantity: dec("10")}, // before ex-date: doubled
		{Symbol: "RELIANCE", Date: d(2026, 12, 20), Quantity: dec("5")},  // on ex-date: already post-split
		{Symbol: "RELIANCE", Date: d(2026, 12, 21), Quantity: dec("1")},  // after ex-date
	}

	// Before ex-date: nothing adjusted.
	before := ComputePositions(d(2026, 12, 19), lots, actions)
	require.Equal(t, "10.000000", before["RELIANCE"].StringFixed(6))

	// On ex-date: only the lot created before the ex-date is multiplied.
	on := ComputePositions(d(2026, 12, 20), lots, actions)
	require.Equal(t, "25.000000", on["RELIANCE"].StringFixed(6)) // 20 + 5

	// Later: 20 + 5 + 1.
	after := ComputePositions(d(2026, 12, 24), lots, actions)
	require.Equal(t, "26.000000", after["RELIANCE"].StringFixed(6))
}

func TestComputePositions_ReverseSplitAndAdjustmentLot(t *testing.T) {
	actions := []CorporateAction{
		{ID: "a1", Type: "split", Symbol: "ITC", Ratio: dec("0.5"), EffectiveDate: d(2026, 12, 22)},
	}
	lots := []Lot{
		{Symbol: "ITC", Date: d(2026, 12, 20), Quantity: dec("100")},
		{Symbol: "ITC", Date: d(2026, 12, 21), Quantity: dec("-10")}, // clawback before reverse split
		{Symbol: "ITC", Date: d(2026, 12, 22), Quantity: dec("-2")},  // clawback on ex-date: post-split units
	}
	pos := ComputePositions(d(2026, 12, 24), lots, actions)
	require.Equal(t, "43.000000", pos["ITC"].StringFixed(6)) // (100-10)*0.5 - 2
}

func TestComputePositions_MergerAndSuccessorSplit(t *testing.T) {
	actions := []CorporateAction{
		{ID: "a1", Type: "split", Symbol: "OLD", Ratio: dec("2"), EffectiveDate: d(2026, 12, 20)},
		{ID: "a2", Type: "split", Symbol: "NEW", Ratio: dec("3"), EffectiveDate: d(2026, 12, 19)}, // before merger: not applied to converted lot
		{ID: "a3", Type: "merger", Symbol: "OLD", Successor: "NEW", Ratio: dec("0.5"), EffectiveDate: d(2026, 12, 22)},
		{ID: "a4", Type: "split", Symbol: "NEW", Ratio: dec("2"), EffectiveDate: d(2026, 12, 23)}, // after merger: applied
		{ID: "a5", Type: "delisting", Symbol: "DELISTED", EffectiveDate: d(2026, 12, 21)},         // no unit effect
	}
	lots := []Lot{
		{Symbol: "OLD", Date: d(2026, 12, 18), Quantity: dec("10")}, // 10*2 (split) *0.5 (merger) *2 (successor split) = 20 NEW
		{Symbol: "NEW", Date: d(2026, 12, 23), Quantity: dec("4")},  // created on successor split ex-date: post-split, not adjusted
		{Symbol: "DELISTED", Date: d(2026, 12, 19), Quantity: dec("7")},
	}

	// Before merger date: old symbol still held, split already applied. The NEW
	// lot dated Dec 23 is still in the future on Dec 21, so it is not included.
	beforeMerger := ComputePositions(d(2026, 12, 21), lots, actions)
	require.Equal(t, "20.000000", beforeMerger["OLD"].StringFixed(6))
	require.NotContains(t, beforeMerger, "NEW")

	// After merger: old converted to NEW at 10*2*0.5 = 10, then successor split 2x => 20, plus 4 units created on ex-date.
	after := ComputePositions(d(2026, 12, 24), lots, actions)
	require.NotContains(t, after, "OLD")
	require.Equal(t, "24.000000", after["NEW"].StringFixed(6))
	require.Equal(t, "7.000000", after["DELISTED"].StringFixed(6))
}

func TestComputePositions_FutureLotsAndActionsIgnored(t *testing.T) {
	actions := []CorporateAction{
		{ID: "a1", Type: "split", Symbol: "TCS", Ratio: dec("2"), EffectiveDate: d(2026, 12, 25)}, // future
	}
	lots := []Lot{
		{Symbol: "TCS", Date: d(2026, 12, 24), Quantity: dec("4")},
		{Symbol: "TCS", Date: d(2026, 12, 26), Quantity: dec("100")}, // future lot
	}
	pos := ComputePositions(d(2026, 12, 24), lots, actions)
	require.Equal(t, "4.000000", pos["TCS"].StringFixed(6))

	pos = ComputePositions(d(2026, 12, 25), lots, actions)
	require.Equal(t, "8.000000", pos["TCS"].StringFixed(6)) // future lot still excluded
}

func TestComputePositions_RoundsHalfUpToSixDecimals(t *testing.T) {
	actions := []CorporateAction{
		{ID: "a1", Type: "split", Symbol: "TCS", Ratio: dec("0.333333"), EffectiveDate: d(2026, 12, 20)},
	}
	lots := []Lot{{Symbol: "TCS", Date: d(2026, 12, 19), Quantity: dec("1.000005")}}
	pos := ComputePositions(d(2026, 12, 20), lots, actions)
	// 1.000005 * 0.333333 = 0.333334666665 -> rounds half-up to 0.333335
	require.Equal(t, "0.333335", pos["TCS"].StringFixed(6))
}

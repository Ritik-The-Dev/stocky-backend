package portfolio

import (
	"sort"
	"time"

	"github.com/shopspring/decimal"
)

// Lot is a signed quantity of shares that entered a user's position on a date:
// a reward is positive, a clawback adjustment is negative.
type Lot struct {
	RewardID string
	Symbol   string
	Date     time.Time // date-only (UTC midnight), IST calendar date
	Quantity decimal.Decimal
}

// CorporateAction is the subset of corporate_actions relevant to positions.
type CorporateAction struct {
	ID            string
	Type          string // "split" or "merger" (delisting does not change units)
	Symbol        string
	Successor     string
	Ratio         decimal.Decimal
	EffectiveDate time.Time // date-only (UTC midnight)
	CreatedAt     time.Time
}

// ComputePositions replays all corporate actions that took effect after a lot
// was created (and on or before asOf) and returns net units per symbol.
//
// Rules:
//   - A split with effective date E multiplies lots created before E by ratio
//     (lots created on/after the ex-date are already post-split).
//   - A merger with effective date E converts lots of the old symbol created
//     before E into successor units at ratio.
//   - Actions are applied chronologically per lot, so an action on the successor
//     only affects units after the merger has happened.
//   - The final net quantity per symbol is rounded half-up to 6 dp (schema scale).
func ComputePositions(asOf time.Time, lots []Lot, actions []CorporateAction) map[string]decimal.Decimal {
	sorted := make([]CorporateAction, len(actions))
	copy(sorted, actions)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].EffectiveDate.Equal(sorted[j].EffectiveDate) {
			return sorted[i].EffectiveDate.Before(sorted[j].EffectiveDate)
		}
		if !sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].CreatedAt.Before(sorted[j].CreatedAt)
		}
		return sorted[i].ID < sorted[j].ID
	})

	held := make(map[string]decimal.Decimal)

	for _, lot := range lots {
		if lot.Date.After(asOf) || lot.Quantity.IsZero() {
			continue
		}
		symbol := lot.Symbol
		qty := lot.Quantity

		for _, action := range sorted {
			if action.Type != "split" && action.Type != "merger" {
				continue
			}
			if !action.EffectiveDate.After(lot.Date) || action.EffectiveDate.After(asOf) {
				continue
			}
			if action.Symbol != symbol {
				continue
			}
			qty = qty.Mul(action.Ratio)
			if action.Type == "merger" {
				symbol = action.Successor
			}
		}

		held[symbol] = held[symbol].Add(qty)
	}

	result := make(map[string]decimal.Decimal, len(held))
	for symbol, qty := range held {
		rounded := qty.Round(6)
		if rounded.IsZero() {
			continue
		}
		result[symbol] = rounded
	}
	return result
}

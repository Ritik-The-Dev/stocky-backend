package service

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Ritik-The-Dev/stocky-backend/internal/apierr"
	"github.com/Ritik-The-Dev/stocky-backend/internal/portfolio"
	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

// HistoricalStockDTO is the INR value of one stock's rewards on a past day.
type HistoricalStockDTO struct {
	StockSymbol   string     `json:"stockSymbol"`
	Quantity      string     `json:"quantity"`
	PriceInr      *string    `json:"priceInr"`
	PriceAsOf     *time.Time `json:"priceAsOf"`
	PriceFallback bool       `json:"priceFallback"`
	ValueInr      *string    `json:"valueInr"`
}

// HistoricalDayDTO is one past IST day.
type HistoricalDayDTO struct {
	Date                       string               `json:"date"`
	Stocks                     []HistoricalStockDTO `json:"stocks"`
	TotalValueInr              string               `json:"totalValueInr"`
	CumulativeHoldingsValueInr string               `json:"cumulativeHoldingsValueInr"`
	PricesComplete             bool                 `json:"pricesComplete"`
}

// HistoricalINRResponse is returned by GET /historical-inr/{userId}.
type HistoricalINRResponse struct {
	UserID        string             `json:"userId"`
	Timezone      string             `json:"timezone"`
	From          string             `json:"from"`
	To            string             `json:"to"`
	Days          []HistoricalDayDTO `json:"days"`
	TotalValueInr string             `json:"totalValueInr"`
}

// HistoricalINR returns, for each past IST day (up to yesterday) on which the
// user received rewards, the INR value of those rewards using that day's last
// known price. It also reports the cumulative value of all holdings at the end
// of each day. Optional from/to query params narrow the range (YYYY-MM-DD).
func (s *Service) HistoricalINR(ctx context.Context, rawUserID, fromStr, toStr string) (HistoricalINRResponse, error) {
	userID, err := parseUserID(rawUserID)
	if err != nil {
		return HistoricalINRResponse{}, err
	}
	if err := ensureUserExists(ctx, s.pool, userID); err != nil {
		return HistoricalINRResponse{}, err
	}

	now := s.now()
	today := timeutil.TodayIST(now)
	yesterday := today.AddDate(0, 0, -1)

	toDate := yesterday
	if toStr != "" {
		d, err := timeutil.ParseDate(toStr)
		if err != nil {
			return HistoricalINRResponse{}, apierr.BadRequest("INVALID_TO_DATE", "to must be a date in YYYY-MM-DD format")
		}
		if d.Before(yesterday) {
			toDate = d
		}
	}

	fromExplicit := fromStr != ""
	var fromDate time.Time
	if fromExplicit {
		d, err := timeutil.ParseDate(fromStr)
		if err != nil {
			return HistoricalINRResponse{}, apierr.BadRequest("INVALID_FROM_DATE", "from must be a date in YYYY-MM-DD format")
		}
		fromDate = d
	}

	var earliestTS *time.Time
	if err := s.pool.QueryRow(ctx,
		`SELECT MIN(rewarded_at) FROM rewards WHERE user_id = $1::text::uuid`, userID,
	).Scan(&earliestTS); err != nil {
		return HistoricalINRResponse{}, err
	}

	if !fromExplicit {
		switch {
		case earliestTS == nil, timeutil.DateIST(*earliestTS).After(toDate):
			fromDate = toDate
		default:
			fromDate = timeutil.DateIST(*earliestTS)
		}
	}

	if fromDate.After(toDate) {
		return HistoricalINRResponse{}, apierr.BadRequest("INVALID_DATE_RANGE",
			fmt.Sprintf("from (%s) must not be after to (%s); historical data is only available up to yesterday",
				timeutil.FormatDate(fromDate), timeutil.FormatDate(toDate)))
	}

	resp := HistoricalINRResponse{
		UserID:        userID,
		Timezone:      "Asia/Kolkata",
		From:          timeutil.FormatDate(fromDate),
		To:            timeutil.FormatDate(toDate),
		Days:          make([]HistoricalDayDTO, 0),
		TotalValueInr: fmtINR(decimal.Zero),
	}
	if earliestTS == nil {
		return resp, nil
	}

	rangeStart, _ := timeutil.DayRangeIST(fromDate)
	_, rangeEnd := timeutil.DayRangeIST(toDate)

	rows, err := s.pool.Query(ctx,
		`SELECT stock_symbol, quantity::text, rewarded_at
		   FROM rewards
		  WHERE user_id = $1::text::uuid AND rewarded_at >= $2 AND rewarded_at < $3
		  ORDER BY rewarded_at ASC, created_at ASC, id ASC`,
		userID, rangeStart, rangeEnd,
	)
	if err != nil {
		return HistoricalINRResponse{}, err
	}

	rewardsByDay := map[string]map[string]decimal.Decimal{}
	daySet := map[string]struct{}{}
	for rows.Next() {
		var symbol, qtyText string
		var rewardedAt time.Time
		if err := rows.Scan(&symbol, &qtyText, &rewardedAt); err != nil {
			rows.Close()
			return HistoricalINRResponse{}, err
		}
		dayKey := timeutil.FormatDate(timeutil.DateIST(rewardedAt))
		if rewardsByDay[dayKey] == nil {
			rewardsByDay[dayKey] = map[string]decimal.Decimal{}
			daySet[dayKey] = struct{}{}
		}
		rewardsByDay[dayKey][symbol] = rewardsByDay[dayKey][symbol].Add(mustDec(qtyText))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return HistoricalINRResponse{}, err
	}

	dayKeys := sortedKeys(daySet)
	if len(dayKeys) == 0 {
		return resp, nil
	}

	lots, err := s.loadLots(ctx, s.pool, &userID)
	if err != nil {
		return HistoricalINRResponse{}, err
	}
	actions, err := loadCorporateActions(ctx, s.pool)
	if err != nil {
		return HistoricalINRResponse{}, err
	}

	totalAllDays := decimal.Zero

	for _, dayKey := range dayKeys {
		day, err := timeutil.ParseDate(dayKey)
		if err != nil {
			return HistoricalINRResponse{}, err
		}
		_, endExclusive := timeutil.DayRangeIST(day)

		// Positions held at the end of this day (date-aware for splits/mergers).
		positions := portfolio.ComputePositions(day, lots, actions)

		symbolSet := map[string]struct{}{}
		for symbol := range rewardsByDay[dayKey] {
			symbolSet[symbol] = struct{}{}
		}
		for symbol := range positions {
			symbolSet[symbol] = struct{}{}
		}
		symbols := sortedKeys(symbolSet)

		prices, err := s.pricesAtOrBefore(ctx, s.pool, symbols, endExclusive)
		if err != nil {
			return HistoricalINRResponse{}, err
		}

		dayDTO := HistoricalDayDTO{
			Date:           dayKey,
			Stocks:         make([]HistoricalStockDTO, 0),
			PricesComplete: true,
		}
		dayTotal := decimal.Zero

		for _, symbol := range sortedKeysFromDecMap(rewardsByDay[dayKey]) {
			qty := rewardsByDay[dayKey][symbol]
			stockDTO := HistoricalStockDTO{
				StockSymbol: symbol,
				Quantity:    fmtQty(qty),
			}
			if pp, ok := prices[symbol]; ok {
				priceStr := fmtPrice(pp.Price)
				value := roundINR(qty.Mul(pp.Price))
				valueStr := fmtINR(value)
				asOf := pp.FetchedAt.UTC()
				stockDTO.PriceInr = &priceStr
				stockDTO.PriceAsOf = &asOf
				stockDTO.PriceFallback = !timeutil.DateIST(pp.FetchedAt).Equal(day)
				stockDTO.ValueInr = &valueStr
				dayTotal = dayTotal.Add(value)
			} else {
				dayDTO.PricesComplete = false
			}
			dayDTO.Stocks = append(dayDTO.Stocks, stockDTO)
		}
		dayDTO.TotalValueInr = fmtINR(dayTotal)

		// Value of all holdings at the end of this day.
		cumulative := decimal.Zero
		for _, symbol := range sortedKeysFromDecMap(positions) {
			pp, ok := prices[symbol]
			if !ok {
				dayDTO.PricesComplete = false
				continue
			}
			cumulative = cumulative.Add(roundINR(positions[symbol].Mul(pp.Price)))
		}
		dayDTO.CumulativeHoldingsValueInr = fmtINR(cumulative)

		resp.Days = append(resp.Days, dayDTO)
		totalAllDays = totalAllDays.Add(dayTotal)
	}

	resp.TotalValueInr = fmtINR(totalAllDays)
	// Keep days chronological.
	sort.SliceStable(resp.Days, func(i, j int) bool { return resp.Days[i].Date < resp.Days[j].Date })
	return resp, nil
}

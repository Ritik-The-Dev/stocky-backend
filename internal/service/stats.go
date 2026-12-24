package service

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

// TodayStatsDTO reports shares rewarded today grouped by symbol.
type TodayStatsDTO struct {
	Date                 string              `json:"date"`
	Stocks               []SymbolQuantityDTO `json:"stocks"`
	RewardCount          int64               `json:"rewardCount"`
	TotalCurrentValueInr string              `json:"totalCurrentValueInr"`
	PricesComplete       bool                `json:"pricesComplete"`
}

// PortfolioStatsDTO reports the current portfolio valuation and price health.
type PortfolioStatsDTO struct {
	TotalCurrentValueInr string     `json:"totalCurrentValueInr"`
	PricesComplete       bool       `json:"pricesComplete"`
	HasStalePrices       bool       `json:"hasStalePrices"`
	OldestPriceAsOf      *time.Time `json:"oldestPriceAsOf"`
	NewestPriceAsOf      *time.Time `json:"newestPriceAsOf"`
}

// StatsResponse is returned by GET /stats/{userId}.
type StatsResponse struct {
	UserID    string            `json:"userId"`
	AsOf      time.Time         `json:"asOf"`
	Timezone  string            `json:"timezone"`
	Today     TodayStatsDTO     `json:"today"`
	Portfolio PortfolioStatsDTO `json:"portfolio"`
}

// Stats returns (1) total shares rewarded today grouped by stock symbol and
// (2) the current INR value of the user's portfolio.
func (s *Service) Stats(ctx context.Context, rawUserID string) (StatsResponse, error) {
	userID, err := parseUserID(rawUserID)
	if err != nil {
		return StatsResponse{}, err
	}
	if err := ensureUserExists(ctx, s.pool, userID); err != nil {
		return StatsResponse{}, err
	}

	now := s.now()
	today := timeutil.TodayIST(now)
	start, end := timeutil.DayRangeIST(today)

	rows, err := s.pool.Query(ctx,
		`SELECT stock_symbol, SUM(quantity)::text, COUNT(*)::bigint
		   FROM rewards
		  WHERE user_id = $1::text::uuid AND rewarded_at >= $2 AND rewarded_at < $3
		  GROUP BY stock_symbol
		  ORDER BY stock_symbol`,
		userID, start, end,
	)
	if err != nil {
		return StatsResponse{}, err
	}
	defer rows.Close()

	todayDTO := TodayStatsDTO{
		Date:           timeutil.FormatDate(today),
		Stocks:         make([]SymbolQuantityDTO, 0),
		PricesComplete: true,
	}
	quantities := map[string]decimal.Decimal{}
	var symbols []string
	for rows.Next() {
		var symbol, qtyText string
		var count int64
		if err := rows.Scan(&symbol, &qtyText, &count); err != nil {
			return StatsResponse{}, err
		}
		qty := mustDec(qtyText)
		quantities[symbol] = qty
		symbols = append(symbols, symbol)
		todayDTO.RewardCount += count
	}
	if err := rows.Err(); err != nil {
		return StatsResponse{}, err
	}

	prices, err := s.latestPrices(ctx, s.pool, symbols)
	if err != nil {
		return StatsResponse{}, err
	}
	todayValue := decimal.Zero
	for _, symbol := range symbols {
		qty := quantities[symbol]
		todayDTO.Stocks = append(todayDTO.Stocks, SymbolQuantityDTO{
			StockSymbol:   symbol,
			TotalQuantity: fmtQty(qty),
		})
		if pp, ok := prices[symbol]; ok {
			todayValue = todayValue.Add(roundINR(qty.Mul(pp.Price)))
		} else {
			todayDTO.PricesComplete = false
		}
	}
	todayDTO.TotalCurrentValueInr = fmtINR(todayValue)

	snap, err := s.currentPortfolio(ctx, s.pool, userID, now)
	if err != nil {
		return StatsResponse{}, err
	}

	return StatsResponse{
		UserID:   userID,
		AsOf:     now,
		Timezone: "Asia/Kolkata",
		Today:    todayDTO,
		Portfolio: PortfolioStatsDTO{
			TotalCurrentValueInr: fmtINR(snap.Total),
			PricesComplete:       snap.PricesComplete,
			HasStalePrices:       snap.HasStale,
			OldestPriceAsOf:      snap.OldestPriceAsOf,
			NewestPriceAsOf:      snap.NewestPriceAsOf,
		},
	}, nil
}

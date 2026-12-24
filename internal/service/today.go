package service

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

// TodayRewardDTO is one reward granted today, with its live valuation.
type TodayRewardDTO struct {
	RewardID        string     `json:"rewardId"`
	StockSymbol     string     `json:"stockSymbol"`
	Quantity        string     `json:"quantity"`
	UnitPriceInr    string     `json:"unitPriceInr"`
	RewardedAt      time.Time  `json:"rewardedAt"`
	CurrentPriceInr *string    `json:"currentPriceInr"`
	CurrentValueInr *string    `json:"currentValueInr"`
	PriceAsOf       *time.Time `json:"priceAsOf"`
	PriceStale      *bool      `json:"priceStale"`
}

// SymbolQuantityDTO groups rewarded units by stock symbol.
type SymbolQuantityDTO struct {
	StockSymbol   string `json:"stockSymbol"`
	TotalQuantity string `json:"totalQuantity"`
}

// TodayStocksResponse is returned by GET /today-stocks/{userId}.
type TodayStocksResponse struct {
	UserID               string              `json:"userId"`
	Date                 string              `json:"date"`
	Timezone             string              `json:"timezone"`
	Rewards              []TodayRewardDTO    `json:"rewards"`
	TotalsBySymbol       []SymbolQuantityDTO `json:"totalsBySymbol"`
	TotalCurrentValueInr string              `json:"totalCurrentValueInr"`
	PricesComplete       bool                `json:"pricesComplete"`
	HasStalePrices       bool                `json:"hasStalePrices"`
}

// TodayStocks returns every reward granted to the user during the current IST
// calendar day, valued at the latest known prices.
func (s *Service) TodayStocks(ctx context.Context, rawUserID string) (TodayStocksResponse, error) {
	userID, err := parseUserID(rawUserID)
	if err != nil {
		return TodayStocksResponse{}, err
	}
	if err := ensureUserExists(ctx, s.pool, userID); err != nil {
		return TodayStocksResponse{}, err
	}

	now := s.now()
	today := timeutil.TodayIST(now)
	start, end := timeutil.DayRangeIST(today)

	rows, err := s.pool.Query(ctx,
		`SELECT id::text, stock_symbol, quantity::text, unit_price_inr::text, rewarded_at
		   FROM rewards
		  WHERE user_id = $1::text::uuid AND rewarded_at >= $2 AND rewarded_at < $3
		  ORDER BY rewarded_at ASC, created_at ASC, id ASC`,
		userID, start, end,
	)
	if err != nil {
		return TodayStocksResponse{}, err
	}
	defer rows.Close()

	type row struct {
		id, symbol, qtyText, priceText string
		rewardedAt                     time.Time
	}
	var raw []row
	symbolSet := map[string]struct{}{}
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.symbol, &r.qtyText, &r.priceText, &r.rewardedAt); err != nil {
			return TodayStocksResponse{}, err
		}
		raw = append(raw, r)
		symbolSet[r.symbol] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return TodayStocksResponse{}, err
	}

	symbols := sortedKeys(symbolSet)
	prices, err := s.latestPrices(ctx, s.pool, symbols)
	if err != nil {
		return TodayStocksResponse{}, err
	}

	resp := TodayStocksResponse{
		UserID:         userID,
		Date:           timeutil.FormatDate(today),
		Timezone:       "Asia/Kolkata",
		Rewards:        make([]TodayRewardDTO, 0, len(raw)),
		TotalsBySymbol: make([]SymbolQuantityDTO, 0),
		PricesComplete: true,
	}

	bySymbol := map[string]decimal.Decimal{}
	totalValue := decimal.Zero
	for _, r := range raw {
		qty := mustDec(r.qtyText)
		bySymbol[r.symbol] = bySymbol[r.symbol].Add(qty)

		dto := TodayRewardDTO{
			RewardID:     r.id,
			StockSymbol:  r.symbol,
			Quantity:     fmtQty(qty),
			UnitPriceInr: fmtPrice(mustDec(r.priceText)),
			RewardedAt:   r.rewardedAt.UTC(),
		}
		if pp, ok := prices[r.symbol]; ok {
			value := roundINR(qty.Mul(pp.Price))
			priceStr := fmtPrice(pp.Price)
			valueStr := fmtINR(value)
			asOf := pp.FetchedAt.UTC()
			stale := now.Sub(pp.FetchedAt) > s.staleAfter
			dto.CurrentPriceInr = &priceStr
			dto.CurrentValueInr = &valueStr
			dto.PriceAsOf = &asOf
			dto.PriceStale = &stale
			totalValue = totalValue.Add(value)
			if stale {
				resp.HasStalePrices = true
			}
		} else {
			resp.PricesComplete = false
		}
		resp.Rewards = append(resp.Rewards, dto)
	}

	symbols = sortedKeysFromDecMap(bySymbol)
	for _, symbol := range symbols {
		resp.TotalsBySymbol = append(resp.TotalsBySymbol, SymbolQuantityDTO{
			StockSymbol:   symbol,
			TotalQuantity: fmtQty(bySymbol[symbol]),
		})
	}
	resp.TotalCurrentValueInr = fmtINR(totalValue)
	return resp, nil
}

// latestPrices returns the most recent stored price for each requested symbol.
func (s *Service) latestPrices(ctx context.Context, q querier, symbols []string) (map[string]pricePoint, error) {
	out := map[string]pricePoint{}
	if len(symbols) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx,
		`SELECT DISTINCT ON (stock_symbol) stock_symbol, price_inr::text, fetched_at
		   FROM stock_prices
		  WHERE stock_symbol = ANY($1::text[])
		  ORDER BY stock_symbol, fetched_at DESC`,
		symbols,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var symbol, priceText string
		var fetchedAt time.Time
		if err := rows.Scan(&symbol, &priceText, &fetchedAt); err != nil {
			return nil, err
		}
		out[symbol] = pricePoint{Price: mustDec(priceText), FetchedAt: fetchedAt}
	}
	return out, rows.Err()
}

// pricesAtOrBefore returns, for each symbol, the latest price snapshot strictly
// before endExclusive (used for end-of-day historical valuations).
func (s *Service) pricesAtOrBefore(ctx context.Context, q querier, symbols []string, endExclusive time.Time) (map[string]pricePoint, error) {
	out := map[string]pricePoint{}
	if len(symbols) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx,
		`SELECT DISTINCT ON (stock_symbol) stock_symbol, price_inr::text, fetched_at
		   FROM stock_prices
		  WHERE stock_symbol = ANY($1::text[]) AND fetched_at < $2
		  ORDER BY stock_symbol, fetched_at DESC`,
		symbols, endExclusive,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var symbol, priceText string
		var fetchedAt time.Time
		if err := rows.Scan(&symbol, &priceText, &fetchedAt); err != nil {
			return nil, err
		}
		out[symbol] = pricePoint{Price: mustDec(priceText), FetchedAt: fetchedAt}
	}
	return out, rows.Err()
}

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedKeysFromDecMap(m map[string]decimal.Decimal) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func normalizeSymbols(symbols []string) []string {
	set := map[string]struct{}{}
	for _, s := range symbols {
		if t := strings.TrimSpace(s); t != "" {
			set[t] = struct{}{}
		}
	}
	return sortedKeys(set)
}

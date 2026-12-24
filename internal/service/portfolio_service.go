package service

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Ritik-The-Dev/stocky-backend/internal/portfolio"
	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

// HoldingDTO is one net position with its current INR valuation.
type HoldingDTO struct {
	StockSymbol     string     `json:"stockSymbol"`
	StockName       string     `json:"stockName"`
	Status          string     `json:"status"`
	Quantity        string     `json:"quantity"`
	CurrentPriceInr *string    `json:"currentPriceInr"`
	PriceAsOf       *time.Time `json:"priceAsOf"`
	PriceStale      *bool      `json:"priceStale"`
	ValueInr        *string    `json:"valueInr"`
}

// PortfolioResponse is returned by GET /portfolio/{userId}.
type PortfolioResponse struct {
	UserID         string       `json:"userId"`
	AsOf           time.Time    `json:"asOf"`
	Timezone       string       `json:"timezone"`
	Holdings       []HoldingDTO `json:"holdings"`
	TotalValueInr  string       `json:"totalValueInr"`
	PricesComplete bool         `json:"pricesComplete"`
	HasStalePrices bool         `json:"hasStalePrices"`
}

type portfolioSnapshot struct {
	Holdings        []HoldingDTO
	Total           decimal.Decimal
	PricesComplete  bool
	HasStale        bool
	OldestPriceAsOf *time.Time
	NewestPriceAsOf *time.Time
}

// Portfolio returns the user's current holdings per stock symbol, valued at
// the latest known prices. Quantities are derived from reward/clawback lots and
// are adjusted for splits and mergers.
func (s *Service) Portfolio(ctx context.Context, rawUserID string) (PortfolioResponse, error) {
	userID, err := parseUserID(rawUserID)
	if err != nil {
		return PortfolioResponse{}, err
	}
	if err := ensureUserExists(ctx, s.pool, userID); err != nil {
		return PortfolioResponse{}, err
	}
	now := s.now()
	snap, err := s.currentPortfolio(ctx, s.pool, userID, now)
	if err != nil {
		return PortfolioResponse{}, err
	}
	return PortfolioResponse{
		UserID:         userID,
		AsOf:           now,
		Timezone:       "Asia/Kolkata",
		Holdings:       snap.Holdings,
		TotalValueInr:  fmtINR(snap.Total),
		PricesComplete: snap.PricesComplete,
		HasStalePrices: snap.HasStale,
	}, nil
}

func (s *Service) currentPortfolio(ctx context.Context, q querier, userID string, now time.Time) (portfolioSnapshot, error) {
	snap := portfolioSnapshot{
		Holdings:       make([]HoldingDTO, 0),
		Total:          decimal.Zero,
		PricesComplete: true,
	}

	lots, err := s.loadLots(ctx, q, &userID)
	if err != nil {
		return snap, err
	}
	actions, err := loadCorporateActions(ctx, q)
	if err != nil {
		return snap, err
	}

	todayIST := timeutil.TodayIST(now)
	positions := portfolio.ComputePositions(todayIST, lots, actions)
	symbols := sortedKeysFromDecMap(positions)
	if len(symbols) == 0 {
		return snap, nil
	}

	// Stock metadata.
	type stockInfo struct {
		name   string
		status string
	}
	stocks := map[string]stockInfo{}
	stockRows, err := q.Query(ctx,
		`SELECT symbol, name, status FROM stocks WHERE symbol = ANY($1::text[])`, symbols)
	if err != nil {
		return snap, err
	}
	for stockRows.Next() {
		var symbol string
		var info stockInfo
		if err := stockRows.Scan(&symbol, &info.name, &info.status); err != nil {
			stockRows.Close()
			return snap, err
		}
		stocks[symbol] = info
	}
	stockRows.Close()
	if err := stockRows.Err(); err != nil {
		return snap, err
	}

	// Effective status from corporate actions that are already effective, even
	// if the denormalised stocks.status flag has not been refreshed yet.
	effectiveStatus := map[string]string{}
	for _, a := range actions {
		if a.EffectiveDate.After(todayIST) {
			continue
		}
		switch a.Type {
		case "merger":
			effectiveStatus[a.Symbol] = "merged"
		case "delisting":
			effectiveStatus[a.Symbol] = "delisted"
		}
	}

	prices, err := s.latestPrices(ctx, q, symbols)
	if err != nil {
		return snap, err
	}

	for _, symbol := range symbols {
		qty := positions[symbol]
		info := stocks[symbol]
		status := info.status
		if eff, ok := effectiveStatus[symbol]; ok {
			status = eff
		}
		dto := HoldingDTO{
			StockSymbol: symbol,
			StockName:   info.name,
			Status:      status,
			Quantity:    fmtQty(qty),
		}
		if pp, ok := prices[symbol]; ok {
			priceStr := fmtPrice(pp.Price)
			value := roundINR(qty.Mul(pp.Price))
			valueStr := fmtINR(value)
			asOf := pp.FetchedAt.UTC()
			stale := now.Sub(pp.FetchedAt) > s.staleAfter
			dto.CurrentPriceInr = &priceStr
			dto.PriceAsOf = &asOf
			dto.PriceStale = &stale
			dto.ValueInr = &valueStr

			snap.Total = snap.Total.Add(value)
			if stale {
				snap.HasStale = true
			}
			if snap.OldestPriceAsOf == nil || asOf.Before(*snap.OldestPriceAsOf) {
				t := asOf
				snap.OldestPriceAsOf = &t
			}
			if snap.NewestPriceAsOf == nil || asOf.After(*snap.NewestPriceAsOf) {
				t := asOf
				snap.NewestPriceAsOf = &t
			}
		} else {
			snap.PricesComplete = false
		}
		snap.Holdings = append(snap.Holdings, dto)
	}
	return snap, nil
}

// RecalculateValuations stores one valuation snapshot per user with rewards.
// It is called by the hourly job right after prices are refreshed. Users are
// processed independently so one failure does not block the rest.
func (s *Service) RecalculateValuations(ctx context.Context) (int, error) {
	now := s.now()
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT user_id::text FROM rewards ORDER BY 1`)
	if err != nil {
		return 0, err
	}
	var users []string
	for rows.Next() {
		var userID string
		if err := rows.Scan(&userID); err != nil {
			rows.Close()
			return 0, err
		}
		users = append(users, userID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	valuedAt := now.Truncate(time.Second)
	stored := 0
	for _, userID := range users {
		snap, err := s.currentPortfolio(ctx, s.pool, userID, now)
		if err != nil {
			s.log.WithError(err).WithField("userId", userID).Warn("failed to compute portfolio valuation snapshot")
			continue
		}
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO portfolio_valuations
				(user_id, total_value_inr, has_stale_prices, prices_complete, valued_at)
			 VALUES ($1::text::uuid, $2::text::numeric, $3, $4, $5)
			 ON CONFLICT (user_id, valued_at) DO NOTHING`,
			userID, snap.Total.String(), snap.HasStale, snap.PricesComplete, valuedAt,
		); err != nil {
			s.log.WithError(err).WithField("userId", userID).Warn("failed to store portfolio valuation snapshot")
			continue
		}
		stored++
	}
	return stored, nil
}

package pricing

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"

	"github.com/shopspring/decimal"
)

// Provider is the hypothetical market-data source. A real implementation would
// call an exchange/broker feed; for this assignment it returns random prices.
type Provider interface {
	GetPrice(ctx context.Context, symbol string) (decimal.Decimal, error)
}

// RandomProvider returns a random price around a reference price for the
// symbol (within +/-5%), with an optional simulated failure rate so downtime
// handling can be exercised locally.
type RandomProvider struct {
	referencePrices map[string]decimal.Decimal
	failureRate     float64
	maxJitter       float64
}

// NewRandomProvider builds the hypothetical price service.
// failureRate is between 0 (never fails) and 1 (always fails).
func NewRandomProvider(failureRate float64) *RandomProvider {
	return &RandomProvider{
		referencePrices: map[string]decimal.Decimal{
			"RELIANCE":   decimal.RequireFromString("2950.5000"),
			"TCS":        decimal.RequireFromString("4150.2500"),
			"INFY":       decimal.RequireFromString("1850.4000"),
			"HDFCBANK":   decimal.RequireFromString("1720.8000"),
			"ICICIBANK":  decimal.RequireFromString("1310.6000"),
			"ITC":        decimal.RequireFromString("465.3000"),
			"SBIN":       decimal.RequireFromString("840.2000"),
			"BHARTIARTL": decimal.RequireFromString("1650.7500"),
			"LT":         decimal.RequireFromString("3600.1000"),
			"WIPRO":      decimal.RequireFromString("260.4500"),
		},
		failureRate: failureRate,
		maxJitter:   0.05,
	}
}

// GetPrice returns a random price for the symbol.
func (p *RandomProvider) GetPrice(ctx context.Context, symbol string) (decimal.Decimal, error) {
	select {
	case <-ctx.Done():
		return decimal.Zero, ctx.Err()
	default:
	}

	if p.failureRate > 0 && rand.Float64() < p.failureRate {
		return decimal.Zero, errors.New("simulated price provider failure")
	}

	ref, ok := p.referencePrices[symbol]
	if !ok {
		// Any symbol not in the reference table (e.g. a merger successor) gets
		// a stable, hash-derived reference price so the provider still works.
		h := fnv.New32a()
		_, _ = h.Write([]byte(symbol))
		ref = decimal.NewFromInt(100).Add(decimal.NewFromInt(int64(h.Sum32() % 4900)))
	}

	jitter := (rand.Float64()*2 - 1) * p.maxJitter
	price := ref.Mul(decimal.NewFromFloat(1 + jitter)).Round(4)
	if !price.IsPositive() {
		return decimal.Zero, fmt.Errorf("provider produced non-positive price for %s", symbol)
	}
	return price, nil
}

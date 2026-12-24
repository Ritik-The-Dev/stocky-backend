package pricing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"
)

// refreshAdvisoryLockKey serialises hourly refreshes across API replicas.
const refreshAdvisoryLockKey int64 = 728391001

// Refresher fetches prices for every active stock and stores hourly snapshots.
type Refresher struct {
	pool         *pgxpool.Pool
	provider     Provider
	log          *logrus.Logger
	timeout      time.Duration
	maxAttempts  int
	providerName string
	clock        func() time.Time
}

// NewRefresher constructs a price refresher.
func NewRefresher(pool *pgxpool.Pool, provider Provider, log *logrus.Logger, timeout time.Duration, clock func() time.Time) *Refresher {
	if clock == nil {
		clock = time.Now
	}
	return &Refresher{
		pool:         pool,
		provider:     provider,
		log:          log,
		timeout:      timeout,
		maxAttempts:  2,
		providerName: "random",
		clock:        clock,
	}
}

// RefreshSummary reports the outcome of one refresh cycle.
type RefreshSummary struct {
	Skipped        bool
	SymbolsTried   int
	SymbolsUpdated int
	SymbolsFailed  int
	UpdatedAt      time.Time
}

// RefreshPrices fetches and stores one price per active stock. Failures are
// isolated per symbol: the previous price remains in the table and is treated
// as stale by readers. Only one replica refreshes per cycle (advisory lock).
func (r *Refresher) RefreshPrices(ctx context.Context) (RefreshSummary, error) {
	summary := RefreshSummary{UpdatedAt: r.clock().UTC()}

	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return summary, fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Release()

	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, refreshAdvisoryLockKey).Scan(&locked); err != nil {
		return summary, fmt.Errorf("acquire refresh advisory lock: %w", err)
	}
	if !locked {
		summary.Skipped = true
		r.log.Info("price refresh skipped: another instance holds the refresh lock")
		return summary, nil
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, refreshAdvisoryLockKey)
	}()

	rows, err := conn.Query(ctx, `SELECT symbol FROM stocks WHERE status = 'active' ORDER BY symbol`)
	if err != nil {
		return summary, fmt.Errorf("list active stocks: %w", err)
	}
	var symbols []string
	for rows.Next() {
		var symbol string
		if err := rows.Scan(&symbol); err != nil {
			rows.Close()
			return summary, fmt.Errorf("scan stock symbol: %w", err)
		}
		symbols = append(symbols, symbol)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return summary, fmt.Errorf("iterate stocks: %w", err)
	}

	fetchedAt := summary.UpdatedAt.Truncate(time.Millisecond)
	for _, symbol := range symbols {
		summary.SymbolsTried++

		price, fetchErr := r.fetchWithRetry(ctx, symbol)
		if fetchErr != nil {
			summary.SymbolsFailed++
			r.log.WithFields(logrus.Fields{
				"symbol": symbol,
				"error":  fetchErr.Error(),
			}).Warn("price refresh failed for symbol; keeping last known price")
			continue
		}

		if _, err := conn.Exec(ctx,
			`INSERT INTO stock_prices (stock_symbol, price_inr, fetched_at, provider)
			 VALUES ($1, $2::text::numeric, $3, $4)
			 ON CONFLICT (stock_symbol, fetched_at) DO NOTHING`,
			symbol, price.String(), fetchedAt, r.providerName,
		); err != nil {
			summary.SymbolsFailed++
			r.log.WithError(err).WithField("symbol", symbol).Error("failed to store price snapshot")
			continue
		}
		summary.SymbolsUpdated++
	}

	return summary, nil
}

func (r *Refresher) fetchWithRetry(ctx context.Context, symbol string) (decimal.Decimal, error) {
	var lastErr error
	for attempt := 1; attempt <= r.maxAttempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, r.timeout)
		price, err := r.provider.GetPrice(attemptCtx, symbol)
		cancel()
		if err == nil {
			return price, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		if attempt < r.maxAttempts {
			select {
			case <-ctx.Done():
				return decimal.Zero, ctx.Err()
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
			}
		}
	}
	if lastErr == nil {
		lastErr = errors.New("unknown price provider error")
	}
	return decimal.Zero, fmt.Errorf("provider failed for %s: %w", symbol, lastErr)
}

// Command seed loads demo users, historical prices and rewards for local testing.
//
// Usage:
//
//	go run ./cmd/seed          # seed existing data (safe to re-run)
//	go run ./cmd/seed -reset   # drop public schema, migrate, then seed
//
// Rewards go through the normal service layer so the ledger entries and
// idempotency records are created the same way as API requests. Backdated
// rewards use the latest price for cost basis; /historical-inr values them at
// each past day's stored closing price.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/joho/godotenv"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"

	"github.com/Ritik-The-Dev/stocky-backend/internal/config"
	"github.com/Ritik-The-Dev/stocky-backend/internal/db"
	"github.com/Ritik-The-Dev/stocky-backend/internal/pricing"
	"github.com/Ritik-The-Dev/stocky-backend/internal/service"
	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

const (
	aliceID = "11111111-1111-4111-8111-111111111111"
	bobID   = "22222222-2222-4222-8222-222222222222"
)

var basePrices = map[string]string{
	"RELIANCE":   "2950.5000",
	"TCS":        "4150.2500",
	"INFY":       "1850.4000",
	"HDFCBANK":   "1720.8000",
	"ICICIBANK":  "1310.6000",
	"ITC":        "465.3000",
	"SBIN":       "840.2000",
	"BHARTIARTL": "1650.7500",
	"LT":         "3600.1000",
	"WIPRO":      "260.4500",
}

type rewardSeed struct {
	userID   string
	key      string
	symbol   string
	quantity string
	dayAgo   int // 0 = today
}

var seeds = []rewardSeed{
	// Alice: a mixed portfolio built up over the last two weeks.
	{aliceID, "seed-alice-01", "RELIANCE", "25", 12},
	{aliceID, "seed-alice-02", "TCS", "8", 10},
	{aliceID, "seed-alice-03", "INFY", "15", 7},
	{aliceID, "seed-alice-04", "HDFCBANK", "30", 5},
	{aliceID, "seed-alice-05", "ITC", "100", 3},
	{aliceID, "seed-alice-06", "RELIANCE", "10", 2},
	{aliceID, "seed-alice-07", "WIPRO", "40", 1},
	{aliceID, "seed-alice-08", "SBIN", "20", 0},
	{aliceID, "seed-alice-09", "RELIANCE", "5", 0},
	{aliceID, "seed-alice-10", "INFY", "12.5", 0},
	// Bob: a smaller, tech-heavy portfolio.
	{bobID, "seed-bob-01", "LT", "12", 14},
	{bobID, "seed-bob-02", "BHARTIARTL", "20", 9},
	{bobID, "seed-bob-03", "ICICIBANK", "15", 6},
	{bobID, "seed-bob-04", "SBIN", "25", 4},
	{bobID, "seed-bob-05", "TCS", "3.5", 1},
	{bobID, "seed-bob-06", "TCS", "2", 0},
	{bobID, "seed-bob-07", "ITC", "50", 0},
}

func main() {
	reset := flag.Bool("reset", false, "drop and recreate the public schema before seeding (destructive)")
	days := flag.Int("days", 14, "number of historical trading days to seed")
	flag.Parse()

	_ = godotenv.Load()
	cfg, err := config.Load()
	if err != nil {
		fatal("invalid configuration", err)
	}

	log := logrus.New()
	log.SetOutput(os.Stdout)
	log.SetLevel(logrus.InfoLevel)
	log.SetFormatter(&logrus.TextFormatter{FullTimestamp: true, TimestampFormat: time.RFC3339, DisableColors: true})

	ctx := context.Background()
	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		fatal("connect database", err)
	}
	defer pool.Close()

	if *reset {
		log.Warn("dropping public schema (seed -reset)")
		if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
			fatal("reset schema", err)
		}
	}
	if err := db.Migrate(ctx, pool); err != nil {
		fatal("migrate", err)
	}

	now := time.Now().UTC()
	today := timeutil.TodayIST(now)
	todayStart, _ := timeutil.DayRangeIST(today)

	// 1. Demo users with stable UUIDs (handy for Postman / README examples).
	for _, u := range []struct{ id, name, email string }{
		{aliceID, "Alice Sharma", "alice@example.com"},
		{bobID, "Bob Verma", "bob@example.com"},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, name, email) VALUES ($1::text::uuid, $2, $3)
			 ON CONFLICT (email) DO NOTHING`, u.id, u.name, u.email); err != nil {
			fatal("insert user", err)
		}
	}

	// 2. Historical closing prices at 15:30 IST for the last N days.
	dayEnd := func(daysAgo int) time.Time {
		d := today.AddDate(0, 0, -daysAgo)
		y, m, day := d.Date()
		return time.Date(y, m, day, 15, 30, 0, 0, timeutil.IST).UTC()
	}
	inserted := 0
	for symbol, baseText := range basePrices {
		base := decimal.RequireFromString(baseText)
		for d := 1; d <= *days; d++ {
			// Deterministic pseudo-random drift in [-8%, +8%] per day/symbol.
			seed := d*37 + len(symbol)*11 + int(symbol[0])
			driftPct := decimal.NewFromInt(int64(seed%17 - 8))
			price := base.Mul(decimal.NewFromInt(100).Add(driftPct)).Div(decimal.NewFromInt(100)).Round(4)
			tag, err := pool.Exec(ctx,
				`INSERT INTO stock_prices (stock_symbol, price_inr, fetched_at, provider)
				 VALUES ($1, $2::text::numeric, $3, 'seed-history')
				 ON CONFLICT (stock_symbol, fetched_at) DO NOTHING`,
				symbol, price.String(), dayEnd(d),
			)
			if err != nil {
				fatal("insert historical price", err)
			}
			inserted += int(tag.RowsAffected())
		}
	}

	// 3. Latest prices via the real refresher (and refreshed_at = now).
	provider := pricing.NewRandomProvider(cfg.PriceFailureRate)
	refresher := pricing.NewRefresher(pool, provider, log, cfg.PriceProviderTimeout, time.Now)
	summary, err := refresher.RefreshPrices(ctx)
	if err != nil {
		fatal("refresh prices", err)
	}
	log.WithFields(logrus.Fields{
		"symbolsUpdated": summary.SymbolsUpdated,
		"symbolsFailed":  summary.SymbolsFailed,
	}).Info("latest prices refreshed")

	// 4. Rewards through the service (real ledger postings + idempotency).
	svc := service.New(service.Options{
		Pool:            pool,
		Logger:          log,
		Provider:        provider,
		ProviderTimeout: cfg.PriceProviderTimeout,
		StaleAfter:      cfg.PriceStaleAfter,
		Clock:           time.Now,
	})

	created, replayed := 0, 0
	todayRewardIdx := 0
	for _, rs := range seeds {
		var rewardedAt time.Time
		if rs.dayAgo == 0 {
			// Spread today's rewards a few minutes apart, clamped to today IST.
			at := now.Add(-time.Duration(10-todayRewardIdx*2) * time.Minute)
			if at.Before(todayStart) {
				at = now
			}
			rewardedAt = at
			todayRewardIdx++
		} else {
			d := today.AddDate(0, 0, -rs.dayAgo)
			y, m, day := d.Date()
			rewardedAt = time.Date(y, m, day, 10+rs.dayAgo%5, 15, 0, 0, timeutil.IST).UTC()
		}

		out, err := svc.CreateReward(ctx, service.CreateRewardInput{
			UserID:         rs.userID,
			StockSymbol:    rs.symbol,
			Quantity:       decimal.RequireFromString(rs.quantity),
			RewardedAt:     &rewardedAt,
			IdempotencyKey: rs.key,
		})
		if err != nil {
			fatal(fmt.Sprintf("seed reward %s", rs.key), err)
		}
		if out.Reward.Replayed {
			replayed++
		} else {
			created++
		}
	}

	fmt.Println()
	fmt.Println("Seed complete")
	fmt.Printf("  historical price rows inserted : %d\n", inserted)
	fmt.Printf("  rewards created / replayed     : %d / %d\n", created, replayed)
	fmt.Printf("  today (IST)                    : %s\n", timeutil.FormatDate(today))
	fmt.Printf("  Alice userId                   : %s\n", aliceID)
	fmt.Printf("  Bob   userId                   : %s\n", bobID)
	fmt.Println()
	fmt.Println("Try:")
	fmt.Printf("  curl http://localhost:%s/portfolio/%s\n", cfg.Port, aliceID)
	fmt.Printf("  curl http://localhost:%s/today-stocks/%s\n", cfg.Port, aliceID)
	fmt.Printf("  curl http://localhost:%s/stats/%s\n", cfg.Port, aliceID)
	fmt.Printf("  curl http://localhost:%s/historical-inr/%s\n", cfg.Port, aliceID)
}

func fatal(msg string, err error) {
	fmt.Fprintf(os.Stderr, "seed failed: %s: %v\n", msg, err)
	os.Exit(1)
}

package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/Ritik-The-Dev/stocky-backend/internal/db"
	"github.com/Ritik-The-Dev/stocky-backend/internal/httpapi"
	"github.com/Ritik-The-Dev/stocky-backend/internal/service"
	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

// testPrices are the deterministic prices returned by testProvider and seeded
// as the latest snapshots at the start of the test.
var testPrices = map[string]string{
	"RELIANCE":   "3000.0000",
	"TCS":        "4000.0000",
	"INFY":       "1800.0000",
	"HDFCBANK":   "1700.0000",
	"ICICIBANK":  "1300.0000",
	"ITC":        "450.0000",
	"SBIN":       "800.0000",
	"BHARTIARTL": "1600.0000",
	"LT":         "3500.0000",
	"WIPRO":      "250.0000",
}

var seedSymbols = []string{
	"RELIANCE", "TCS", "INFY", "HDFCBANK", "ICICIBANK", "ITC", "SBIN", "BHARTIARTL", "LT", "WIPRO",
}

type testProvider struct {
	mu   sync.Mutex
	fail bool
}

func (p *testProvider) setFail(v bool) {
	p.mu.Lock()
	p.fail = v
	p.mu.Unlock()
}

func (p *testProvider) GetPrice(_ context.Context, symbol string) (decimal.Decimal, error) {
	p.mu.Lock()
	fail := p.fail
	p.mu.Unlock()
	if fail {
		return decimal.Zero, errors.New("simulated price provider outage")
	}
	if s, ok := testPrices[symbol]; ok {
		return decimal.RequireFromString(s), nil
	}
	return decimal.NewFromInt(1000), nil
}

type errorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeBody[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	require.NoErrorf(t, json.Unmarshal(rec.Body.Bytes(), &out), "body: %s", rec.Body.String())
	return out
}

func requireErr(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equalf(t, status, rec.Code, "body: %s", rec.Body.String())
	var env errorEnvelope
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.Equalf(t, code, env.Error.Code, "body: %s", rec.Body.String())
}

func createTestUser(t *testing.T, h http.Handler, name, email string) service.UserDTO {
	t.Helper()
	rec := doJSON(t, h, http.MethodPost, "/users", map[string]string{"name": name, "email": email}, nil)
	require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	return decodeBody[service.UserDTO](t, rec)
}

func postRewardReq(t *testing.T, h http.Handler, userID, symbol, qty, key string, rewardedAt *string) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{"userId": userID, "stockSymbol": symbol, "quantity": qty}
	if rewardedAt != nil {
		body["rewardedAt"] = *rewardedAt
	}
	headers := map[string]string{}
	if key != "" {
		headers["Idempotency-Key"] = key
	}
	return doJSON(t, h, http.MethodPost, "/reward", body, headers)
}

func istTime(date time.Time, hour, minute int) time.Time {
	y, m, d := date.Date()
	return time.Date(y, m, d, hour, minute, 0, 0, timeutil.IST)
}

func roundINR(d decimal.Decimal) decimal.Decimal { return d.Round(4) }

func queryText(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	var s string
	require.NoError(t, pool.QueryRow(ctx, sql, args...).Scan(&s))
	return s
}

// TestAPIIntegration exercises the complete API against a real PostgreSQL
// database. It is skipped unless TEST_DATABASE_URL points at a disposable
// database named "assignment" (it truncates application tables before running).
func TestAPIIntegration(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set TEST_DATABASE_URL to run integration tests against a disposable PostgreSQL database")
	}

	ctx := context.Background()
	pool, err := db.Connect(ctx, databaseURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, db.Migrate(ctx, pool))

	// Reset application data; keep reference accounts/stocks created by migrations.
	_, err = pool.Exec(ctx, `TRUNCATE TABLE ledger_entries, ledger_transactions, reward_adjustments,
		rewards, portfolio_valuations, corporate_actions, stock_prices, users RESTART IDENTITY CASCADE`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM stocks WHERE symbol <> ALL($1::text[])`, seedSymbols)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE stocks SET status = 'active', status_changed_at = NULL`)
	require.NoError(t, err)

	current := time.Now().UTC().Truncate(time.Second)
	provider := &testProvider{}
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	svc := service.New(service.Options{
		Pool:            pool,
		Logger:          logger,
		Provider:        provider,
		ProviderTimeout: 200 * time.Millisecond,
		StaleAfter:      2 * time.Hour,
		Clock:           func() time.Time { return current },
	})
	router := httpapi.NewRouter(svc, logger, "")

	// Latest prices as of the start of the test.
	for symbol, price := range testPrices {
		_, err := pool.Exec(ctx,
			`INSERT INTO stock_prices (stock_symbol, price_inr, fetched_at, provider)
			 VALUES ($1, $2::text::numeric, $3, 'test')`, symbol, price, current)
		require.NoError(t, err)
	}

	today := timeutil.TodayIST(current)
	d1 := today.AddDate(0, 0, -1)
	d2 := today.AddDate(0, 0, -2)

	insertPrice := func(symbol, price string, at time.Time) {
		_, err := pool.Exec(ctx,
			`INSERT INTO stock_prices (stock_symbol, price_inr, fetched_at, provider)
			 VALUES ($1, $2::text::numeric, $3, 'test')`, symbol, price, at)
		require.NoError(t, err)
	}
	// End-of-day historical prices for INFY (D-2 and D-1) and pre-split TCS (D-1).
	insertPrice("INFY", "1700.1234", istTime(d2, 15, 30))
	insertPrice("INFY", "1750.5678", istTime(d1, 15, 30))
	insertPrice("TCS", "3900.0000", istTime(d1, 15, 30))

	var (
		alice                 service.UserDTO
		bob                   service.UserDTO
		aliceRelianceRewardID string
		aliceRelianceCost     decimal.Decimal
	)

	t.Run("health and users", func(t *testing.T) {
		rec := doJSON(t, router, http.MethodGet, "/healthz", nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)

		alice = createTestUser(t, router, "Alice", "Alice@Example.com")
		require.Equal(t, "alice@example.com", alice.Email)
		require.NotEmpty(t, alice.ID)

		rec = doJSON(t, router, http.MethodPost, "/users", map[string]string{"name": "Alice 2", "email": "alice@example.com"}, nil)
		requireErr(t, rec, http.StatusConflict, "EMAIL_EXISTS")

		rec = doJSON(t, router, http.MethodPost, "/users", map[string]string{"name": "Bad", "email": "not-an-email"}, nil)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_EMAIL")

		rec = doJSON(t, router, http.MethodGet, "/stats/not-a-uuid", nil, nil)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_USER_ID")

		rec = doJSON(t, router, http.MethodGet, "/stats/00000000-0000-4000-8000-000000000000", nil, nil)
		requireErr(t, rec, http.StatusNotFound, "USER_NOT_FOUND")
	})

	t.Run("reward creation, idempotency and ledger", func(t *testing.T) {
		// Missing idempotency key.
		rec := postRewardReq(t, router, alice.ID, "RELIANCE", "10", "", nil)
		requireErr(t, rec, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")

		// Create 10 RELIANCE @ 3000.0000.
		rec = postRewardReq(t, router, alice.ID, "reliance", "10", "alice-reliance-1", nil)
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		resp := decodeBody[service.CreateRewardResponse](t, rec)

		aliceRelianceRewardID = resp.Reward.ID
		aliceRelianceCost = decimal.RequireFromString("30000.0000")
		require.Equal(t, alice.ID, resp.Reward.UserID)
		require.Equal(t, "RELIANCE", resp.Reward.StockSymbol)
		require.Equal(t, "10.000000", resp.Reward.Quantity)
		require.Equal(t, "3000.0000", resp.Reward.UnitPriceInr)
		require.Equal(t, current, resp.Reward.PriceAsOf)
		require.False(t, resp.Reward.PriceStale)
		require.Equal(t, current, resp.Reward.RewardedAt)
		require.False(t, resp.Reward.Replayed)

		require.Equal(t, "30000.0000", resp.Ledger.CostInr)
		require.Equal(t, "9.0000", resp.Ledger.Fees.BrokerageInr)
		require.Equal(t, "30.0000", resp.Ledger.Fees.STTInr)
		require.Equal(t, "0.8910", resp.Ledger.Fees.ExchangeTxnChargesInr)
		require.Equal(t, "0.0300", resp.Ledger.Fees.SEBITurnoverFeesInr)
		require.Equal(t, "4.5000", resp.Ledger.Fees.StampDutyInr)
		require.Equal(t, "1.7858", resp.Ledger.Fees.GSTInr)
		require.Equal(t, "46.2068", resp.Ledger.Fees.TotalFeesInr)
		require.Equal(t, "30046.2068", resp.Ledger.TotalCashOutflowInr)

		// Exact replay: 200 with replayed=true and identical reward.
		rec = postRewardReq(t, router, alice.ID, "reliance", "10", "alice-reliance-1", nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		replay := decodeBody[service.CreateRewardResponse](t, rec)
		require.True(t, replay.Reward.Replayed)
		require.Equal(t, resp.Reward.ID, replay.Reward.ID)
		require.Equal(t, resp.Ledger, replay.Ledger)

		// Same key, different payload -> 409.
		rec = postRewardReq(t, router, alice.ID, "RELIANCE", "11", "alice-reliance-1", nil)
		requireErr(t, rec, http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")

		// Validation failures.
		rec = postRewardReq(t, router, alice.ID, "RELIANCE", "1.1234567", "bad-scale", nil)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_QUANTITY")

		rec = postRewardReq(t, router, alice.ID, "RELIANCE", "0", "zero-qty", nil)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_QUANTITY")

		future := current.Add(time.Hour).Format(time.RFC3339)
		rec = postRewardReq(t, router, alice.ID, "RELIANCE", "1", "future-time", &future)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_REWARDED_AT")

		rec = postRewardReq(t, router, "00000000-0000-4000-8000-000000000000", "RELIANCE", "1", "unknown-user", nil)
		requireErr(t, rec, http.StatusNotFound, "USER_NOT_FOUND")

		rec = postRewardReq(t, router, alice.ID, "NOSUCHSTOCK", "1", "unknown-stock", nil)
		requireErr(t, rec, http.StatusNotFound, "STOCK_NOT_FOUND")

		// Database invariants.
		require.Equal(t, "1", queryText(t, ctx, pool,
			`SELECT COUNT(*)::text FROM rewards WHERE idempotency_key = 'alice-reliance-1'`))

		unbalanced := queryText(t, ctx, pool,
			`SELECT COUNT(*)::text FROM (
				SELECT t.id
				  FROM ledger_transactions t
				  JOIN ledger_entries e ON e.transaction_id = t.id
				 GROUP BY t.id
				HAVING SUM(CASE WHEN e.entry_side = 'debit' THEN e.amount_inr ELSE 0 END)
				    <> SUM(CASE WHEN e.entry_side = 'credit' THEN e.amount_inr ELSE 0 END)
			) x`)
		require.Equal(t, "0", unbalanced)

		rewardExpense := mustDecimal(t, queryText(t, ctx, pool,
			`SELECT COALESCE(SUM(CASE WHEN e.entry_side = 'debit' THEN e.amount_inr ELSE -e.amount_inr END), 0)::text
			   FROM ledger_entries e
			   JOIN ledger_accounts a ON a.id = e.account_id
			   JOIN ledger_transactions t ON t.id = e.transaction_id
			  WHERE t.reward_id = $1::text::uuid AND a.code = '4000'`, aliceRelianceRewardID))
		require.True(t, rewardExpense.Equal(aliceRelianceCost), "reward expense = %s", rewardExpense)

		inventoryUnits := mustDecimal(t, queryText(t, ctx, pool,
			`SELECT COALESCE(SUM(CASE WHEN e.entry_side = 'debit' THEN e.quantity ELSE -e.quantity END), 0)::text
			   FROM ledger_entries e
			   JOIN ledger_accounts a ON a.id = e.account_id
			  WHERE a.code = '1100' AND e.stock_symbol = 'RELIANCE'`))
		require.True(t, inventoryUnits.IsZero(), "stock inventory units should net to zero, got %s", inventoryUnits)

		cashOut := mustDecimal(t, queryText(t, ctx, pool,
			`SELECT COALESCE(SUM(e.amount_inr), 0)::text
			   FROM ledger_entries e
			   JOIN ledger_accounts a ON a.id = e.account_id
			  WHERE a.code = '1000' AND e.entry_side = 'credit'`))
		require.Equal(t, "30046.2068", cashOut.StringFixed(4))

		// Concurrent duplicate requests with the same key create exactly one reward.
		bob = createTestUser(t, router, "Bob", "bob@example.com")
		const workers = 5
		recs := make([]*httptest.ResponseRecorder, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				recs[idx] = postRewardReq(t, router, bob.ID, "TCS", "2", "bob-tcs-concurrent", nil)
			}(i)
		}
		close(start)
		wg.Wait()

		created, replayed := 0, 0
		var firstID string
		for _, r := range recs {
			require.Contains(t, []int{http.StatusCreated, http.StatusOK}, r.Code, "body: %s", r.Body.String())
			out := decodeBody[service.CreateRewardResponse](t, r)
			require.Equal(t, "8000.0000", out.Ledger.CostInr)
			if r.Code == http.StatusCreated {
				created++
				require.False(t, out.Reward.Replayed)
			} else {
				replayed++
				require.True(t, out.Reward.Replayed)
			}
			if firstID == "" {
				firstID = out.Reward.ID
			}
			require.Equal(t, firstID, out.Reward.ID)
		}
		require.Equal(t, 1, created)
		require.Equal(t, workers-1, replayed)
		require.Equal(t, "1", queryText(t, ctx, pool,
			`SELECT COUNT(*)::text FROM rewards WHERE idempotency_key = 'bob-tcs-concurrent'`))
	})

	t.Run("today-stocks, stats and portfolio", func(t *testing.T) {
		rec := doJSON(t, router, http.MethodGet, "/today-stocks/"+alice.ID, nil, nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		todayResp := decodeBody[service.TodayStocksResponse](t, rec)
		require.Equal(t, alice.ID, todayResp.UserID)
		require.Equal(t, timeutil.FormatDate(today), todayResp.Date)
		require.Len(t, todayResp.Rewards, 1)
		rw := todayResp.Rewards[0]
		require.Equal(t, aliceRelianceRewardID, rw.RewardID)
		require.Equal(t, "RELIANCE", rw.StockSymbol)
		require.Equal(t, "10.000000", rw.Quantity)
		require.Equal(t, "3000.0000", rw.UnitPriceInr)
		require.NotNil(t, rw.CurrentPriceInr)
		require.Equal(t, "3000.0000", *rw.CurrentPriceInr)
		require.NotNil(t, rw.CurrentValueInr)
		require.Equal(t, "30000.0000", *rw.CurrentValueInr)
		require.NotNil(t, rw.PriceStale)
		require.False(t, *rw.PriceStale)
		require.Len(t, todayResp.TotalsBySymbol, 1)
		require.Equal(t, service.SymbolQuantityDTO{StockSymbol: "RELIANCE", TotalQuantity: "10.000000"}, todayResp.TotalsBySymbol[0])
		require.Equal(t, "30000.0000", todayResp.TotalCurrentValueInr)
		require.True(t, todayResp.PricesComplete)
		require.False(t, todayResp.HasStalePrices)

		rec = doJSON(t, router, http.MethodGet, "/stats/"+alice.ID, nil, nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		stats := decodeBody[service.StatsResponse](t, rec)
		require.Equal(t, timeutil.FormatDate(today), stats.Today.Date)
		require.Equal(t, int64(1), stats.Today.RewardCount)
		require.Len(t, stats.Today.Stocks, 1)
		require.Equal(t, "RELIANCE", stats.Today.Stocks[0].StockSymbol)
		require.Equal(t, "10.000000", stats.Today.Stocks[0].TotalQuantity)
		require.Equal(t, "30000.0000", stats.Today.TotalCurrentValueInr)
		require.True(t, stats.Today.PricesComplete)
		require.Equal(t, "30000.0000", stats.Portfolio.TotalCurrentValueInr)
		require.True(t, stats.Portfolio.PricesComplete)
		require.False(t, stats.Portfolio.HasStalePrices)
		require.NotNil(t, stats.Portfolio.OldestPriceAsOf)
		require.Equal(t, current, *stats.Portfolio.OldestPriceAsOf)
		require.Equal(t, current, *stats.Portfolio.NewestPriceAsOf)

		rec = doJSON(t, router, http.MethodGet, "/portfolio/"+alice.ID, nil, nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		pf := decodeBody[service.PortfolioResponse](t, rec)
		require.Len(t, pf.Holdings, 1)
		h := pf.Holdings[0]
		require.Equal(t, "RELIANCE", h.StockSymbol)
		require.Equal(t, "Reliance Industries Ltd", h.StockName)
		require.Equal(t, "active", h.Status)
		require.Equal(t, "10.000000", h.Quantity)
		require.NotNil(t, h.CurrentPriceInr)
		require.Equal(t, "3000.0000", *h.CurrentPriceInr)
		require.NotNil(t, h.ValueInr)
		require.Equal(t, "30000.0000", *h.ValueInr)
		require.NotNil(t, h.PriceStale)
		require.False(t, *h.PriceStale)
		require.Equal(t, "30000.0000", pf.TotalValueInr)
		require.True(t, pf.PricesComplete)
		require.False(t, pf.HasStalePrices)
	})

	t.Run("historical INR", func(t *testing.T) {
		histUser := createTestUser(t, router, "Hist User", "hist@example.com")

		atD2 := istTime(d2, 10, 0)
		rec := postRewardReq(t, router, histUser.ID, "INFY", "10.123456", "hist-1", ptr(atD2.Format(time.RFC3339)))
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		r1 := decodeBody[service.CreateRewardResponse](t, rec)
		require.Equal(t, "1800.0000", r1.Reward.UnitPriceInr) // purchase price is the latest price at creation
		require.Equal(t, "18222.2208", r1.Ledger.CostInr)

		atD1 := istTime(d1, 11, 0)
		rec = postRewardReq(t, router, histUser.ID, "INFY", "2.5", "hist-2", ptr(atD1.Format(time.RFC3339)))
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		require.Equal(t, "4500.0000", decodeBody[service.CreateRewardResponse](t, rec).Ledger.CostInr)

		rec = doJSON(t, router, http.MethodGet, "/historical-inr/"+histUser.ID, nil, nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		hist := decodeBody[service.HistoricalINRResponse](t, rec)
		require.Equal(t, timeutil.FormatDate(d2), hist.From)
		require.Equal(t, timeutil.FormatDate(d1), hist.To)
		require.Len(t, hist.Days, 2)

		day2 := hist.Days[0]
		require.Equal(t, timeutil.FormatDate(d2), day2.Date)
		require.True(t, day2.PricesComplete)
		require.Len(t, day2.Stocks, 1)
		s2 := day2.Stocks[0]
		require.Equal(t, "INFY", s2.StockSymbol)
		require.Equal(t, "10.123456", s2.Quantity)
		require.NotNil(t, s2.PriceInr)
		require.Equal(t, "1700.1234", *s2.PriceInr)
		require.False(t, s2.PriceFallback)
		require.NotNil(t, s2.PriceAsOf)
		require.Equal(t, istTime(d2, 15, 30).UTC(), *s2.PriceAsOf)
		expectedD2 := roundINR(decimal.RequireFromString("10.123456").Mul(decimal.RequireFromString("1700.1234")))
		require.NotNil(t, s2.ValueInr)
		require.Equal(t, expectedD2.StringFixed(4), *s2.ValueInr)
		require.Equal(t, expectedD2.StringFixed(4), day2.TotalValueInr)
		require.Equal(t, expectedD2.StringFixed(4), day2.CumulativeHoldingsValueInr)

		day1 := hist.Days[1]
		require.Equal(t, timeutil.FormatDate(d1), day1.Date)
		require.True(t, day1.PricesComplete)
		require.Len(t, day1.Stocks, 1)
		s1 := day1.Stocks[0]
		require.Equal(t, "2.500000", s1.Quantity)
		require.Equal(t, "1750.5678", *s1.PriceInr)
		require.False(t, s1.PriceFallback)
		expectedD1 := roundINR(decimal.RequireFromString("2.5").Mul(decimal.RequireFromString("1750.5678")))
		require.Equal(t, expectedD1.StringFixed(4), *s1.ValueInr)
		require.Equal(t, expectedD1.StringFixed(4), day1.TotalValueInr)
		expectedCumulative := roundINR(decimal.RequireFromString("12.623456").Mul(decimal.RequireFromString("1750.5678")))
		require.Equal(t, expectedCumulative.StringFixed(4), day1.CumulativeHoldingsValueInr)
		require.Equal(t, expectedD2.Add(expectedD1).StringFixed(4), hist.TotalValueInr)

		// Filter to one day.
		rec = doJSON(t, router, http.MethodGet,
			"/historical-inr/"+histUser.ID+"?from="+timeutil.FormatDate(d1)+"&to="+timeutil.FormatDate(d1), nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		filtered := decodeBody[service.HistoricalINRResponse](t, rec)
		require.Len(t, filtered.Days, 1)
		require.Equal(t, timeutil.FormatDate(d1), filtered.Days[0].Date)
		require.Equal(t, expectedCumulative.StringFixed(4), filtered.Days[0].CumulativeHoldingsValueInr)

		// "to" is clamped to yesterday even if today is requested.
		rec = doJSON(t, router, http.MethodGet,
			"/historical-inr/"+histUser.ID+"?to="+timeutil.FormatDate(today), nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		clamped := decodeBody[service.HistoricalINRResponse](t, rec)
		require.Equal(t, timeutil.FormatDate(d1), clamped.To)
		require.Len(t, clamped.Days, 2)

		rec = doJSON(t, router, http.MethodGet,
			"/historical-inr/"+histUser.ID+"?from="+timeutil.FormatDate(today), nil, nil)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_DATE_RANGE")

		rec = doJSON(t, router, http.MethodGet, "/historical-inr/"+histUser.ID+"?from=2026-13-40", nil, nil)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_FROM_DATE")

		// No rewards today: arrays are [] rather than null.
		rec = doJSON(t, router, http.MethodGet, "/today-stocks/"+histUser.ID, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), `"rewards":[]`)
		require.Contains(t, rec.Body.String(), `"totalsBySymbol":[]`)
		emptyToday := decodeBody[service.TodayStocksResponse](t, rec)
		require.Equal(t, "0.0000", emptyToday.TotalCurrentValueInr)
	})

	t.Run("adjustments and refunds", func(t *testing.T) {
		adjPath := "/rewards/" + aliceRelianceRewardID + "/adjustments"

		rec := doJSON(t, router, http.MethodPost, adjPath,
			map[string]any{"quantity": "4", "reason": "duplicate promo credit"},
			map[string]string{"Idempotency-Key": "adj-1"})
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		adj := decodeBody[service.CreateAdjustmentResponse](t, rec)
		require.Equal(t, aliceRelianceRewardID, adj.Adjustment.RewardID)
		require.Equal(t, "-4.000000", adj.Adjustment.QuantityDelta)
		require.False(t, adj.Adjustment.Replayed)
		require.Equal(t, "12000.0000", adj.Ledger.ReversedCostInr) // 30000 * 4/10
		require.Equal(t, "6.000000", adj.Ledger.RemainingRewardQuantity)

		// Replay.
		rec = doJSON(t, router, http.MethodPost, adjPath,
			map[string]any{"quantity": "4", "reason": "duplicate promo credit"},
			map[string]string{"Idempotency-Key": "adj-1"})
		require.Equal(t, http.StatusOK, rec.Code)
		adjReplay := decodeBody[service.CreateAdjustmentResponse](t, rec)
		require.True(t, adjReplay.Adjustment.Replayed)
		require.Equal(t, adj.Adjustment.ID, adjReplay.Adjustment.ID)
		require.Equal(t, "12000.0000", adjReplay.Ledger.ReversedCostInr)
		require.Equal(t, "6.000000", adjReplay.Ledger.RemainingRewardQuantity)

		// Same key, different payload.
		rec = doJSON(t, router, http.MethodPost, adjPath,
			map[string]any{"quantity": "3", "reason": "duplicate promo credit"},
			map[string]string{"Idempotency-Key": "adj-1"})
		requireErr(t, rec, http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")

		// Over-clawback rejected.
		rec = doJSON(t, router, http.MethodPost, adjPath,
			map[string]any{"quantity": "7", "reason": "too much"},
			map[string]string{"Idempotency-Key": "adj-over"})
		requireErr(t, rec, http.StatusUnprocessableEntity, "ADJUSTMENT_EXCEEDS_REMAINING")

		// Portfolio now shows 6 shares.
		rec = doJSON(t, router, http.MethodGet, "/portfolio/"+alice.ID, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		pf := decodeBody[service.PortfolioResponse](t, rec)
		require.Len(t, pf.Holdings, 1)
		require.Equal(t, "6.000000", pf.Holdings[0].Quantity)
		require.Equal(t, "18000.0000", *pf.Holdings[0].ValueInr)

		// Full remaining clawback reverses exactly the remaining book value.
		rec = doJSON(t, router, http.MethodPost, adjPath,
			map[string]any{"quantity": "6", "reason": "full refund"},
			map[string]string{"Idempotency-Key": "adj-2"})
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		full := decodeBody[service.CreateAdjustmentResponse](t, rec)
		require.Equal(t, "18000.0000", full.Ledger.ReversedCostInr)
		require.Equal(t, "0.000000", full.Ledger.RemainingRewardQuantity)

		rec = doJSON(t, router, http.MethodGet, "/portfolio/"+alice.ID, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		pf = decodeBody[service.PortfolioResponse](t, rec)
		require.Len(t, pf.Holdings, 0)
		require.Equal(t, "0.0000", pf.TotalValueInr)

		rec = doJSON(t, router, http.MethodPost, adjPath,
			map[string]any{"quantity": "1", "reason": "nothing left"},
			map[string]string{"Idempotency-Key": "adj-3"})
		requireErr(t, rec, http.StatusUnprocessableEntity, "REWARD_FULLY_ADJUSTED")

		// Today's reward list remains gross (historical fact); stats reflect clawback in portfolio.
		rec = doJSON(t, router, http.MethodGet, "/today-stocks/"+alice.ID, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Len(t, decodeBody[service.TodayStocksResponse](t, rec).Rewards, 1)

		rec = doJSON(t, router, http.MethodGet, "/stats/"+alice.ID, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		stats := decodeBody[service.StatsResponse](t, rec)
		require.Equal(t, "10.000000", stats.Today.Stocks[0].TotalQuantity)
		require.Equal(t, "0.0000", stats.Portfolio.TotalCurrentValueInr)

		// Ledger: reward expense fully reversed and still balanced.
		rewardExpense := mustDecimal(t, queryText(t, ctx, pool,
			`SELECT COALESCE(SUM(CASE WHEN e.entry_side = 'debit' THEN e.amount_inr ELSE -e.amount_inr END), 0)::text
			   FROM ledger_entries e
			   JOIN ledger_accounts a ON a.id = e.account_id
			   JOIN ledger_transactions t ON t.id = e.transaction_id
			  WHERE t.reward_id = $1::text::uuid AND a.code = '4000'`, aliceRelianceRewardID))
		require.True(t, rewardExpense.IsZero(), "reward expense should be zero, got %s", rewardExpense)

		unbalanced := queryText(t, ctx, pool,
			`SELECT COUNT(*)::text FROM (
				SELECT t.id
				  FROM ledger_transactions t
				  JOIN ledger_entries e ON e.transaction_id = t.id
				 GROUP BY t.id
				HAVING SUM(CASE WHEN e.entry_side = 'debit' THEN e.amount_inr ELSE 0 END)
				    <> SUM(CASE WHEN e.entry_side = 'credit' THEN e.amount_inr ELSE 0 END)
			) x`)
		require.Equal(t, "0", unbalanced)
	})

	t.Run("corporate action: split", func(t *testing.T) {
		splitUser := createTestUser(t, router, "Split User", "split@example.com")
		// Reward dated yesterday so the split effective today applies to it.
		atD1 := istTime(d1, 12, 0).Format(time.RFC3339)
		rec := postRewardReq(t, router, splitUser.ID, "TCS", "5", "split-1", &atD1)
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		require.Equal(t, "20000.0000", decodeBody[service.CreateRewardResponse](t, rec).Ledger.CostInr)

		rec = doJSON(t, router, http.MethodPost, "/admin/corporate-actions", map[string]any{
			"stockSymbol":   "TCS",
			"actionType":    "split",
			"ratio":         "2",
			"effectiveDate": timeutil.FormatDate(today),
		}, nil)
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		action := decodeBody[service.CorporateActionDTO](t, rec)
		require.Equal(t, "split", action.ActionType)
		require.NotNil(t, action.Ratio)
		require.Equal(t, "2.000000", *action.Ratio)
		require.Nil(t, action.SuccessorSymbol)
		require.Equal(t, timeutil.FormatDate(today), action.EffectiveDate)

		// Duplicate action rejected.
		rec = doJSON(t, router, http.MethodPost, "/admin/corporate-actions", map[string]any{
			"stockSymbol":   "TCS",
			"actionType":    "split",
			"ratio":         "2",
			"effectiveDate": timeutil.FormatDate(today),
		}, nil)
		requireErr(t, rec, http.StatusConflict, "CORPORATE_ACTION_EXISTS")

		// Invalid ratio.
		rec = doJSON(t, router, http.MethodPost, "/admin/corporate-actions", map[string]any{
			"stockSymbol":   "TCS",
			"actionType":    "split",
			"ratio":         "1",
			"effectiveDate": timeutil.FormatDate(today),
		}, nil)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_RATIO")

		// Holding doubles: 5 -> 10 shares @ 4000 = 40000.
		rec = doJSON(t, router, http.MethodGet, "/portfolio/"+splitUser.ID, nil, nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		pf := decodeBody[service.PortfolioResponse](t, rec)
		require.Len(t, pf.Holdings, 1)
		require.Equal(t, "10.000000", pf.Holdings[0].Quantity)
		require.NotNil(t, pf.Holdings[0].ValueInr)
		require.Equal(t, "40000.0000", *pf.Holdings[0].ValueInr)
		require.Equal(t, "40000.0000", pf.TotalValueInr)

		// Historical value for yesterday stays pre-split: 5 shares @ 3900 = 19500.
		rec = doJSON(t, router, http.MethodGet, "/historical-inr/"+splitUser.ID, nil, nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		hist := decodeBody[service.HistoricalINRResponse](t, rec)
		require.Len(t, hist.Days, 1)
		day := hist.Days[0]
		require.Equal(t, timeutil.FormatDate(d1), day.Date)
		require.Len(t, day.Stocks, 1)
		require.Equal(t, "5.000000", day.Stocks[0].Quantity)
		require.NotNil(t, day.Stocks[0].PriceInr)
		require.Equal(t, "3900.0000", *day.Stocks[0].PriceInr)
		require.Equal(t, "19500.0000", day.TotalValueInr)
		require.Equal(t, "19500.0000", day.CumulativeHoldingsValueInr)

		// Bob's TCS reward was granted today (the ex-date), so it is NOT doubled.
		rec = doJSON(t, router, http.MethodGet, "/portfolio/"+bob.ID, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		bobPF := decodeBody[service.PortfolioResponse](t, rec)
		require.Len(t, bobPF.Holdings, 1)
		require.Equal(t, "2.000000", bobPF.Holdings[0].Quantity)
		require.Equal(t, "8000.0000", bobPF.TotalValueInr)
	})

	t.Run("corporate action: merger and delisting", func(t *testing.T) {
		mergeUser := createTestUser(t, router, "Merge User", "merge@example.com")
		atD1 := istTime(d1, 12, 0).Format(time.RFC3339)
		rec := postRewardReq(t, router, mergeUser.ID, "ITC", "4", "merge-1", &atD1)
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		require.Equal(t, "1800.0000", decodeBody[service.CreateRewardResponse](t, rec).Ledger.CostInr)

		rec = doJSON(t, router, http.MethodPost, "/admin/corporate-actions", map[string]any{
			"stockSymbol":     "ITC",
			"actionType":      "merger",
			"ratio":           "0.5",
			"successorSymbol": "ITCNEW",
			"cashPerShareInr": "10",
			"effectiveDate":   timeutil.FormatDate(today),
		}, nil)
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		action := decodeBody[service.CorporateActionDTO](t, rec)
		require.Equal(t, "merger", action.ActionType)
		require.NotNil(t, action.SuccessorSymbol)
		require.Equal(t, "ITCNEW", *action.SuccessorSymbol)
		require.NotNil(t, action.CashPerShareInr)
		require.Equal(t, "10.0000", *action.CashPerShareInr)
		require.Contains(t, action.Notes, "manual settlement")

		// Successor price snapshot (in production the hourly job would fetch it).
		insertPrice("ITCNEW", "1000.0000", current)

		// 4 ITC * 0.5 = 2 ITCNEW @ 1000 = 2000.
		rec = doJSON(t, router, http.MethodGet, "/portfolio/"+mergeUser.ID, nil, nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		pf := decodeBody[service.PortfolioResponse](t, rec)
		require.Len(t, pf.Holdings, 1)
		require.Equal(t, "ITCNEW", pf.Holdings[0].StockSymbol)
		require.Equal(t, "ITCNEW (successor of ITC)", pf.Holdings[0].StockName)
		require.Equal(t, "2.000000", pf.Holdings[0].Quantity)
		require.Equal(t, "1000.0000", *pf.Holdings[0].CurrentPriceInr)
		require.Equal(t, "2000.0000", *pf.Holdings[0].ValueInr)
		require.Equal(t, "2000.0000", pf.TotalValueInr)

		// New rewards in the merged-away symbol are rejected.
		rec = postRewardReq(t, router, mergeUser.ID, "ITC", "1", "merge-2", nil)
		requireErr(t, rec, http.StatusUnprocessableEntity, "STOCK_NOT_TRADABLE")

		// Delisting: existing holding remains visible and valued at last price.
		delUser := createTestUser(t, router, "Delist User", "delist@example.com")
		rec = postRewardReq(t, router, delUser.ID, "WIPRO", "10", "delist-1", &atD1)
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		rec = doJSON(t, router, http.MethodPost, "/admin/corporate-actions", map[string]any{
			"stockSymbol":   "WIPRO",
			"actionType":    "delisting",
			"effectiveDate": timeutil.FormatDate(today),
		}, nil)
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

		rec = doJSON(t, router, http.MethodGet, "/portfolio/"+delUser.ID, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		delPF := decodeBody[service.PortfolioResponse](t, rec)
		require.Len(t, delPF.Holdings, 1)
		require.Equal(t, "WIPRO", delPF.Holdings[0].StockSymbol)
		require.Equal(t, "delisted", delPF.Holdings[0].Status)
		require.Equal(t, "10.000000", delPF.Holdings[0].Quantity)
		require.Equal(t, "2500.0000", delPF.TotalValueInr)

		rec = postRewardReq(t, router, delUser.ID, "WIPRO", "1", "delist-2", nil)
		requireErr(t, rec, http.StatusUnprocessableEntity, "STOCK_NOT_TRADABLE")

		rec = doJSON(t, router, http.MethodPost, "/admin/corporate-actions", map[string]any{
			"stockSymbol":   "WIPRO",
			"actionType":    "delisting",
			"ratio":         "2",
			"effectiveDate": timeutil.FormatDate(today),
		}, nil)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_DELISTING")

		rec = doJSON(t, router, http.MethodGet, "/portfolio/not-a-uuid", nil, nil)
		requireErr(t, rec, http.StatusBadRequest, "INVALID_USER_ID")
	})

	t.Run("stale prices and provider downtime", func(t *testing.T) {
		// Move the clock forward 3 hours: every stored price is now stale.
		current = current.Add(3 * time.Hour)
		provider.setFail(true)

		// New reward needs a fresh purchase price -> 503, nothing written.
		rec := postRewardReq(t, router, bob.ID, "SBIN", "1", "stale-1", nil)
		requireErr(t, rec, http.StatusServiceUnavailable, "PRICE_UNAVAILABLE")
		require.Equal(t, "0", queryText(t, ctx, pool,
			`SELECT COUNT(*)::text FROM rewards WHERE idempotency_key = 'stale-1'`))

		// Existing portfolio remains valued at last known prices, flagged stale.
		rec = doJSON(t, router, http.MethodGet, "/portfolio/"+bob.ID, nil, nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		pf := decodeBody[service.PortfolioResponse](t, rec)
		require.True(t, pf.HasStalePrices)
		require.True(t, pf.PricesComplete)
		require.Len(t, pf.Holdings, 1)
		require.NotNil(t, pf.Holdings[0].PriceStale)
		require.True(t, *pf.Holdings[0].PriceStale)
		require.Equal(t, "2.000000", pf.Holdings[0].Quantity)
		require.Equal(t, "8000.0000", pf.TotalValueInr)

		rec = doJSON(t, router, http.MethodGet, "/stats/"+bob.ID, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		stats := decodeBody[service.StatsResponse](t, rec)
		require.True(t, stats.Portfolio.HasStalePrices)
		require.Equal(t, "8000.0000", stats.Portfolio.TotalCurrentValueInr)
		require.Equal(t, "8000.0000", stats.Today.TotalCurrentValueInr)

		// Provider recovers: on-demand fetch refreshes the price and books the reward.
		provider.setFail(false)
		rec = postRewardReq(t, router, bob.ID, "SBIN", "1", "fresh-1", nil)
		require.Equalf(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		fresh := decodeBody[service.CreateRewardResponse](t, rec)
		require.Equal(t, "800.0000", fresh.Reward.UnitPriceInr)
		require.Equal(t, "800.0000", fresh.Ledger.CostInr)
		require.Equal(t, current, fresh.Reward.PriceAsOf)
		require.False(t, fresh.Reward.PriceStale)

		rec = doJSON(t, router, http.MethodGet, "/portfolio/"+bob.ID, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		pf = decodeBody[service.PortfolioResponse](t, rec)
		// TCS price is still 3h old (stale), SBIN is fresh.
		require.True(t, pf.HasStalePrices)
		require.Equal(t, "8800.0000", pf.TotalValueInr)
	})

	t.Run("hourly valuation snapshots", func(t *testing.T) {
		stored, err := svc.RecalculateValuations(ctx)
		require.NoError(t, err)
		// alice, bob, hist, split, merge, delist users all have rewards.
		require.Equal(t, 6, stored)

		require.Equal(t, "6", queryText(t, ctx, pool, `SELECT COUNT(*)::text FROM portfolio_valuations`))

		var splitTotalText string
		var splitStale, splitComplete bool
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT v.total_value_inr::text, v.has_stale_prices, v.prices_complete
			   FROM portfolio_valuations v
			   JOIN users u ON u.id = v.user_id
			  WHERE u.email = 'split@example.com'
			  ORDER BY v.valued_at DESC LIMIT 1`).Scan(&splitTotalText, &splitStale, &splitComplete))
		require.Equal(t, "40000.0000", splitTotalText) // 10 TCS @ 4000
		require.True(t, splitStale)                    // clock advanced 3h
		require.True(t, splitComplete)

		var mergeTotalText string
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT v.total_value_inr::text
			   FROM portfolio_valuations v
			   JOIN users u ON u.id = v.user_id
			  WHERE u.email = 'merge@example.com'
			  ORDER BY v.valued_at DESC LIMIT 1`).Scan(&mergeTotalText))
		require.Equal(t, "2000.0000", mergeTotalText)

		var aliceTotalText string
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT v.total_value_inr::text
			   FROM portfolio_valuations v
			   JOIN users u ON u.id = v.user_id
			  WHERE u.email = 'alice@example.com'
			  ORDER BY v.valued_at DESC LIMIT 1`).Scan(&aliceTotalText))
		require.Equal(t, "0.0000", aliceTotalText)
	})
}

func mustDecimal(t *testing.T, s string) decimal.Decimal {
	t.Helper()
	d, err := decimal.NewFromString(s)
	require.NoError(t, err)
	return d
}

func ptr(s string) *string { return &s }

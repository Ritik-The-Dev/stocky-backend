package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/Ritik-The-Dev/stocky-backend/internal/apierr"
	"github.com/Ritik-The-Dev/stocky-backend/internal/fees"
	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

// FeeBreakdownDTO is the INR fee breakdown of purchasing a reward's shares.
type FeeBreakdownDTO struct {
	BrokerageInr          string `json:"brokerageInr"`
	STTInr                string `json:"sttInr"`
	ExchangeTxnChargesInr string `json:"exchangeTxnChargesInr"`
	SEBITurnoverFeesInr   string `json:"sebiTurnoverFeesInr"`
	StampDutyInr          string `json:"stampDutyInr"`
	GSTInr                string `json:"gstInr"`
	TotalFeesInr          string `json:"totalFeesInr"`
}

// LedgerSummaryDTO describes the cash outflow recorded for a reward.
type LedgerSummaryDTO struct {
	CostInr             string          `json:"costInr"`
	Fees                FeeBreakdownDTO `json:"fees"`
	TotalCashOutflowInr string          `json:"totalCashOutflowInr"`
}

// RewardDTO is the public representation of a reward event.
type RewardDTO struct {
	ID             string    `json:"id"`
	UserID         string    `json:"userId"`
	StockSymbol    string    `json:"stockSymbol"`
	Quantity       string    `json:"quantity"`
	UnitPriceInr   string    `json:"unitPriceInr"`
	PriceAsOf      time.Time `json:"priceAsOf"`
	PriceStale     bool      `json:"priceStale"`
	RewardedAt     time.Time `json:"rewardedAt"`
	CreatedAt      time.Time `json:"createdAt"`
	IdempotencyKey string    `json:"idempotencyKey"`
	Replayed       bool      `json:"replayed"`
}

// CreateRewardResponse is returned by POST /reward.
type CreateRewardResponse struct {
	Reward RewardDTO        `json:"reward"`
	Ledger LedgerSummaryDTO `json:"ledger"`
}

// CreateRewardInput is the validated input for creating a reward.
type CreateRewardInput struct {
	UserID         string
	StockSymbol    string
	Quantity       decimal.Decimal
	RewardedAt     *time.Time
	IdempotencyKey string
}

type rewardRow struct {
	ID             string
	UserID         string
	StockSymbol    string
	Quantity       decimal.Decimal
	UnitPrice      decimal.Decimal
	UnitPriceAsOf  time.Time
	RewardedAt     time.Time
	IdempotencyKey string
	RequestHash    string
	CreatedAt      time.Time
}

const rewardColumns = `id::text, user_id::text, stock_symbol, quantity::text, unit_price_inr::text,
	unit_price_as_of, rewarded_at, idempotency_key, request_hash, created_at`

func scanReward(row pgx.Row) (rewardRow, error) {
	var r rewardRow
	var qty, price string
	err := row.Scan(
		&r.ID, &r.UserID, &r.StockSymbol, &qty, &price,
		&r.UnitPriceAsOf, &r.RewardedAt, &r.IdempotencyKey, &r.RequestHash, &r.CreatedAt,
	)
	if err != nil {
		return rewardRow{}, err
	}
	r.Quantity = mustDec(qty)
	r.UnitPrice = mustDec(price)
	return r, nil
}

type pricePoint struct {
	Price     decimal.Decimal
	FetchedAt time.Time
}

type ledgerLine struct {
	AccountCode string
	Side        string
	Amount      decimal.Decimal
	Symbol      string
	Quantity    *decimal.Decimal
}

type ledgerTxInput struct {
	Key         string
	Type        string
	RewardID    *string
	ReferenceID *string
	Description string
	OccurredAt  time.Time
	Lines       []ledgerLine
}

// CreateReward records that a user was rewarded X shares of a stock. The
// operation is idempotent per Idempotency-Key and atomically writes the reward
// plus the double-entry ledger postings (purchase + grant).
func (s *Service) CreateReward(ctx context.Context, in CreateRewardInput) (CreateRewardResponse, error) {
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return CreateRewardResponse{}, apierr.BadRequest("IDEMPOTENCY_KEY_REQUIRED",
			"provide an Idempotency-Key header (or idempotencyKey in the body) to make reward creation replay-safe")
	}
	if len(key) > 128 {
		return CreateRewardResponse{}, apierr.BadRequest("INVALID_IDEMPOTENCY_KEY", "Idempotency-Key must be at most 128 characters")
	}

	userID, err := parseUserID(in.UserID)
	if err != nil {
		return CreateRewardResponse{}, err
	}

	symbol := normalizeSymbol(in.StockSymbol)
	if symbol == "" || len(symbol) > 20 {
		return CreateRewardResponse{}, apierr.BadRequest("INVALID_STOCK_SYMBOL", "stockSymbol is required and must be at most 20 characters")
	}

	qty := in.Quantity
	if !qty.IsPositive() {
		return CreateRewardResponse{}, apierr.BadRequest("INVALID_QUANTITY", "quantity is required and must be greater than zero")
	}
	roundedQty := qty.Round(6)
	if !roundedQty.Equal(qty) {
		return CreateRewardResponse{}, apierr.BadRequest("INVALID_QUANTITY", "quantity supports at most 6 decimal places")
	}
	if roundedQty.GreaterThanOrEqual(mustDec(maxQuantity)) {
		return CreateRewardResponse{}, apierr.BadRequest("INVALID_QUANTITY", "quantity is too large for NUMERIC(18,6)")
	}
	qty = roundedQty

	now := s.now()

	// Canonical request fingerprint for idempotency conflict detection. It uses
	// the client-supplied timestamp (or "" when omitted) so a replay that omits
	// the timestamp still matches the original request.
	rewardedAtHash := ""
	if in.RewardedAt != nil {
		rewardedAtHash = in.RewardedAt.UTC().Format(time.RFC3339Nano)
	}
	requestHash := hashParts("reward", userID, symbol, fmtQty(qty), rewardedAtHash)

	rewardedAt := now
	if in.RewardedAt != nil {
		rewardedAt = in.RewardedAt.UTC()
		if rewardedAt.After(now.Add(5 * time.Minute)) {
			return CreateRewardResponse{}, apierr.BadRequest("INVALID_REWARDED_AT", "rewardedAt cannot be in the future")
		}
		if rewardedAt.Before(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)) {
			return CreateRewardResponse{}, apierr.BadRequest("INVALID_REWARDED_AT", "rewardedAt is too far in the past")
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return CreateRewardResponse{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialise concurrent requests that share the same idempotency key.
	if err := advisoryLock(ctx, tx, "reward:"+key); err != nil {
		return CreateRewardResponse{}, err
	}

	existing, err := scanReward(tx.QueryRow(ctx, `SELECT `+rewardColumns+` FROM rewards WHERE idempotency_key = $1`, key))
	if err == nil {
		if existing.RequestHash != requestHash {
			return CreateRewardResponse{}, apierr.Conflict("IDEMPOTENCY_KEY_REUSED",
				"this Idempotency-Key was already used with a different request payload")
		}
		ledger, err := s.loadRewardLedger(ctx, tx, existing.ID)
		if err != nil {
			return CreateRewardResponse{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return CreateRewardResponse{}, err
		}
		return CreateRewardResponse{Reward: s.toRewardDTO(existing, true), Ledger: ledger}, nil
	}
	if !isNoRows(err) {
		return CreateRewardResponse{}, err
	}

	if err := ensureUserExists(ctx, tx, userID); err != nil {
		return CreateRewardResponse{}, err
	}

	var stockStatus string
	err = tx.QueryRow(ctx, `SELECT status FROM stocks WHERE symbol = $1`, symbol).Scan(&stockStatus)
	if isNoRows(err) {
		return CreateRewardResponse{}, apierr.NotFound("STOCK_NOT_FOUND", "stock "+symbol+" does not exist")
	}
	if err != nil {
		return CreateRewardResponse{}, err
	}

	todayIST := timeutil.TodayIST(now)
	var blockedByAction bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM corporate_actions
			WHERE stock_symbol = $1 AND action_type IN ('merger', 'delisting')
			  AND effective_date <= $2::text::date
		)`, symbol, timeutil.FormatDate(todayIST),
	).Scan(&blockedByAction); err != nil {
		return CreateRewardResponse{}, err
	}
	if stockStatus != "active" || blockedByAction {
		return CreateRewardResponse{}, apierr.Unprocessable("STOCK_NOT_TRADABLE",
			"stock "+symbol+" is not available for new rewards (delisted, merged, or a delisting/merger is effective)")
	}

	pp, err := s.ensureFreshPrice(ctx, tx, symbol, now)
	if err != nil {
		return CreateRewardResponse{}, err
	}
	unitPrice := pp.Price.Round(4)
	if !unitPrice.IsPositive() {
		return CreateRewardResponse{}, apierr.ServiceUnavailable("PRICE_UNAVAILABLE", "no valid price is available for "+symbol)
	}

	cost := roundINR(qty.Mul(unitPrice))
	if !cost.IsPositive() {
		return CreateRewardResponse{}, apierr.Unprocessable("VALUE_TOO_SMALL",
			"quantity is too small to produce a non-zero INR value at the current price")
	}
	feeBreakdown := fees.Calculate(cost, s.feeRates)
	totalOutflow := cost.Add(feeBreakdown.Total)

	acctIDs, err := accountIDs(ctx, tx)
	if err != nil {
		return CreateRewardResponse{}, err
	}

	rewardID := uuid.NewString()
	var createdAt time.Time
	err = tx.QueryRow(ctx,
		`INSERT INTO rewards
			(id, user_id, stock_symbol, quantity, unit_price_inr, unit_price_as_of,
			 rewarded_at, idempotency_key, request_hash)
		 VALUES ($1, $2::text::uuid, $3, $4::text::numeric, $5::text::numeric, $6, $7, $8, $9)
		 RETURNING created_at`,
		rewardID, userID, symbol, fmtQty(qty), fmtPrice(unitPrice), pp.FetchedAt, rewardedAt, key, requestHash,
	).Scan(&createdAt)
	if err != nil {
		return CreateRewardResponse{}, err
	}

	qtyForLine := qty
	purchaseLines := []ledgerLine{
		{AccountCode: acctStockInventory, Side: sideDebit, Amount: cost, Symbol: symbol, Quantity: &qtyForLine},
	}
	addFeeLine := func(code string, amount decimal.Decimal) {
		if amount.IsPositive() {
			purchaseLines = append(purchaseLines, ledgerLine{AccountCode: code, Side: sideDebit, Amount: amount, Symbol: symbol})
		}
	}
	addFeeLine(acctBrokerage, feeBreakdown.Brokerage)
	addFeeLine(acctSTT, feeBreakdown.STT)
	addFeeLine(acctExchange, feeBreakdown.ExchangeTxn)
	addFeeLine(acctSEBI, feeBreakdown.SEBI)
	addFeeLine(acctStampDuty, feeBreakdown.StampDuty)
	addFeeLine(acctGST, feeBreakdown.GST)
	purchaseLines = append(purchaseLines, ledgerLine{AccountCode: acctCash, Side: sideCredit, Amount: totalOutflow, Symbol: symbol})

	// 1) Stocky purchases the shares: Dr Stock Inventory + fee expenses / Cr INR Cash.
	if _, err := s.postLedger(ctx, tx, acctIDs, ledgerTxInput{
		Key:         "reward:" + key + ":purchase",
		Type:        "reward_purchase",
		RewardID:    &rewardID,
		ReferenceID: &rewardID,
		Description: fmt.Sprintf("Purchase %s units of %s for reward %s", fmtQty(qty), symbol, rewardID),
		OccurredAt:  now,
		Lines:       purchaseLines,
	}); err != nil {
		return CreateRewardResponse{}, err
	}

	// 2) Shares are granted to the user: Dr Reward Expense / Cr Stock Inventory (units out).
	grantLines := []ledgerLine{
		{AccountCode: acctRewardExpense, Side: sideDebit, Amount: cost, Symbol: symbol},
		{AccountCode: acctStockInventory, Side: sideCredit, Amount: cost, Symbol: symbol, Quantity: &qtyForLine},
	}
	if _, err := s.postLedger(ctx, tx, acctIDs, ledgerTxInput{
		Key:         "reward:" + key + ":grant",
		Type:        "reward_grant",
		RewardID:    &rewardID,
		ReferenceID: &rewardID,
		Description: fmt.Sprintf("Grant %s units of %s to user %s for reward %s", fmtQty(qty), symbol, userID, rewardID),
		OccurredAt:  now,
		Lines:       grantLines,
	}); err != nil {
		return CreateRewardResponse{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return CreateRewardResponse{}, err
	}

	row := rewardRow{
		ID: rewardID, UserID: userID, StockSymbol: symbol, Quantity: qty, UnitPrice: unitPrice,
		UnitPriceAsOf: pp.FetchedAt, RewardedAt: rewardedAt, IdempotencyKey: key,
		RequestHash: requestHash, CreatedAt: createdAt,
	}
	return CreateRewardResponse{
		Reward: s.toRewardDTO(row, false),
		Ledger: s.toLedgerSummary(cost, feeBreakdown),
	}, nil
}

// ensureFreshPrice returns the latest stored price if it is fresh. If the price
// is missing or stale, it asks the hypothetical provider on demand (with
// retries) and stores the new snapshot. If the provider is down and no fresh
// price exists, the reward is rejected with 503 rather than booked at a stale
// purchase price.
func (s *Service) ensureFreshPrice(ctx context.Context, q querier, symbol string, now time.Time) (pricePoint, error) {
	var priceText string
	var fetchedAt time.Time
	err := q.QueryRow(ctx,
		`SELECT price_inr::text, fetched_at FROM stock_prices
		 WHERE stock_symbol = $1 ORDER BY fetched_at DESC LIMIT 1`, symbol,
	).Scan(&priceText, &fetchedAt)

	hasPrice := err == nil
	if err != nil && !isNoRows(err) {
		return pricePoint{}, err
	}
	if hasPrice && now.Sub(fetchedAt) <= s.staleAfter {
		return pricePoint{Price: mustDec(priceText), FetchedAt: fetchedAt}, nil
	}

	price, fetchErr := s.fetchProviderPrice(ctx, symbol)
	if fetchErr != nil {
		s.log.WithError(fetchErr).WithField("symbol", symbol).Warn("on-demand price fetch failed during reward creation")
		return pricePoint{}, apierr.ServiceUnavailable("PRICE_UNAVAILABLE",
			"no fresh price is available for "+symbol+"; please retry shortly")
	}

	fetchedAt = now
	if _, err := q.Exec(ctx,
		`INSERT INTO stock_prices (stock_symbol, price_inr, fetched_at, provider)
		 VALUES ($1, $2::text::numeric, $3, 'random')
		 ON CONFLICT (stock_symbol, fetched_at) DO NOTHING`,
		symbol, price.String(), fetchedAt,
	); err != nil {
		return pricePoint{}, err
	}
	return pricePoint{Price: price, FetchedAt: fetchedAt}, nil
}

func (s *Service) fetchProviderPrice(ctx context.Context, symbol string) (decimal.Decimal, error) {
	if s.provider == nil {
		return decimal.Zero, errors.New("no price provider configured")
	}
	var lastErr error
	const attempts = 2
	for attempt := 1; attempt <= attempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, s.providerTimeout)
		price, err := s.provider.GetPrice(attemptCtx, symbol)
		cancel()
		if err == nil && price.IsPositive() {
			return price.Round(4), nil
		}
		if err == nil {
			err = errors.New("provider returned a non-positive price")
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		if attempt < attempts {
			select {
			case <-ctx.Done():
				return decimal.Zero, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	return decimal.Zero, fmt.Errorf("price provider failed for %s: %w", symbol, lastErr)
}

func (s *Service) postLedger(ctx context.Context, q querier, acctIDs map[string]int16, in ledgerTxInput) (string, error) {
	txID := uuid.NewString()

	var rewardArg, refArg any
	if in.RewardID != nil {
		rewardArg = *in.RewardID
	}
	if in.ReferenceID != nil {
		refArg = *in.ReferenceID
	}

	if _, err := q.Exec(ctx,
		`INSERT INTO ledger_transactions
			(id, type, reward_id, reference_id, idempotency_key, description, occurred_at)
		 VALUES ($1, $2, $3::text::uuid, $4::text::uuid, $5, $6, $7)`,
		txID, in.Type, rewardArg, refArg, in.Key, in.Description, in.OccurredAt,
	); err != nil {
		return "", err
	}

	for _, ln := range in.Lines {
		acctID, ok := acctIDs[ln.AccountCode]
		if !ok {
			return "", fmt.Errorf("ledger account %s is not seeded", ln.AccountCode)
		}
		var qtyArg any
		if ln.Quantity != nil {
			qtyArg = ln.Quantity.String()
		}
		if _, err := q.Exec(ctx,
			`INSERT INTO ledger_entries
				(transaction_id, account_id, entry_side, amount_inr, stock_symbol, quantity)
			 VALUES ($1, $2, $3, $4::text::numeric, $5, $6::text::numeric)`,
			txID, acctID, ln.Side, ln.Amount.String(), ln.Symbol, qtyArg,
		); err != nil {
			return "", err
		}
	}
	return txID, nil
}

// loadRewardLedger reconstructs the ledger summary for an existing reward from
// the posted purchase transaction (ledger is the source of truth).
func (s *Service) loadRewardLedger(ctx context.Context, q querier, rewardID string) (LedgerSummaryDTO, error) {
	rows, err := q.Query(ctx,
		`SELECT a.code, e.entry_side, e.amount_inr::text
		   FROM ledger_entries e
		   JOIN ledger_accounts a ON a.id = e.account_id
		   JOIN ledger_transactions t ON t.id = e.transaction_id
		  WHERE t.reward_id = $1::text::uuid AND t.type = 'reward_purchase'`,
		rewardID,
	)
	if err != nil {
		return LedgerSummaryDTO{}, err
	}
	defer rows.Close()

	amounts := map[string]decimal.Decimal{}
	var cashCredit decimal.Decimal
	for rows.Next() {
		var code, side, amountText string
		if err := rows.Scan(&code, &side, &amountText); err != nil {
			return LedgerSummaryDTO{}, err
		}
		amt := mustDec(amountText)
		amounts[code] = amounts[code].Add(amt)
		if code == acctCash && side == sideCredit {
			cashCredit = cashCredit.Add(amt)
		}
	}
	if err := rows.Err(); err != nil {
		return LedgerSummaryDTO{}, err
	}

	breakdown := fees.Breakdown{
		Brokerage:   amounts[acctBrokerage],
		STT:         amounts[acctSTT],
		ExchangeTxn: amounts[acctExchange],
		SEBI:        amounts[acctSEBI],
		StampDuty:   amounts[acctStampDuty],
		GST:         amounts[acctGST],
	}
	breakdown.Total = breakdown.Brokerage.Add(breakdown.STT).Add(breakdown.ExchangeTxn).
		Add(breakdown.SEBI).Add(breakdown.StampDuty).Add(breakdown.GST)

	summary := s.toLedgerSummary(amounts[acctStockInventory], breakdown)
	if cashCredit.IsPositive() {
		summary.TotalCashOutflowInr = fmtINR(cashCredit)
	}
	return summary, nil
}

func (s *Service) toLedgerSummary(cost decimal.Decimal, b fees.Breakdown) LedgerSummaryDTO {
	total := cost.Add(b.Total)
	return LedgerSummaryDTO{
		CostInr: fmtINR(cost),
		Fees: FeeBreakdownDTO{
			BrokerageInr:          fmtINR(b.Brokerage),
			STTInr:                fmtINR(b.STT),
			ExchangeTxnChargesInr: fmtINR(b.ExchangeTxn),
			SEBITurnoverFeesInr:   fmtINR(b.SEBI),
			StampDutyInr:          fmtINR(b.StampDuty),
			GSTInr:                fmtINR(b.GST),
			TotalFeesInr:          fmtINR(b.Total),
		},
		TotalCashOutflowInr: fmtINR(total),
	}
}

func (s *Service) toRewardDTO(r rewardRow, replayed bool) RewardDTO {
	return RewardDTO{
		ID:             r.ID,
		UserID:         r.UserID,
		StockSymbol:    r.StockSymbol,
		Quantity:       fmtQty(r.Quantity),
		UnitPriceInr:   fmtPrice(r.UnitPrice),
		PriceAsOf:      r.UnitPriceAsOf.UTC(),
		PriceStale:     s.now().Sub(r.UnitPriceAsOf) > s.staleAfter,
		RewardedAt:     r.RewardedAt.UTC(),
		CreatedAt:      r.CreatedAt.UTC(),
		IdempotencyKey: r.IdempotencyKey,
		Replayed:       replayed,
	}
}

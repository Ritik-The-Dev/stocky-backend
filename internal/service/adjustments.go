package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Ritik-The-Dev/stocky-backend/internal/apierr"
	"github.com/Ritik-The-Dev/stocky-backend/internal/portfolio"
	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

// CreateAdjustmentInput is the input for clawing back part (or all) of a reward.
type CreateAdjustmentInput struct {
	RewardID       string
	Quantity       decimal.Decimal // positive units to take back
	Reason         string
	IdempotencyKey string
}

// AdjustmentDTO is the public representation of a reward adjustment.
type AdjustmentDTO struct {
	ID            string    `json:"id"`
	RewardID      string    `json:"rewardId"`
	QuantityDelta string    `json:"quantityDelta"` // negative
	Reason        string    `json:"reason"`
	CreatedAt     time.Time `json:"createdAt"`
	Replayed      bool      `json:"replayed"`
}

// AdjustmentLedgerDTO reports the accounting effect of an adjustment.
type AdjustmentLedgerDTO struct {
	ReversedCostInr         string `json:"reversedCostInr"`
	RemainingRewardQuantity string `json:"remainingRewardQuantity"`
}

// CreateAdjustmentResponse is returned by POST /rewards/{rewardId}/adjustments.
type CreateAdjustmentResponse struct {
	Adjustment AdjustmentDTO       `json:"adjustment"`
	Ledger     AdjustmentLedgerDTO `json:"ledger"`
}

// CreateAdjustment records a clawback / refund against an existing reward.
// Shares are returned to stock inventory and the proportional reward expense is
// reversed. Brokerage and taxes paid at purchase are non-refundable and are not
// reversed. Idempotent per Idempotency-Key.
func (s *Service) CreateAdjustment(ctx context.Context, in CreateAdjustmentInput) (CreateAdjustmentResponse, error) {
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return CreateAdjustmentResponse{}, apierr.BadRequest("IDEMPOTENCY_KEY_REQUIRED",
			"provide an Idempotency-Key header (or idempotencyKey in the body)")
	}
	if len(key) > 128 {
		return CreateAdjustmentResponse{}, apierr.BadRequest("INVALID_IDEMPOTENCY_KEY", "Idempotency-Key must be at most 128 characters")
	}

	rewardID, err := uuid.Parse(strings.TrimSpace(in.RewardID))
	if err != nil {
		return CreateAdjustmentResponse{}, apierr.BadRequest("INVALID_REWARD_ID", "rewardId must be a valid UUID")
	}
	rewardIDStr := rewardID.String()

	reason := strings.TrimSpace(in.Reason)
	if reason == "" || len(reason) > 500 {
		return CreateAdjustmentResponse{}, apierr.BadRequest("INVALID_REASON", "reason is required and must be at most 500 characters")
	}

	qty := in.Quantity
	if !qty.IsPositive() {
		return CreateAdjustmentResponse{}, apierr.BadRequest("INVALID_QUANTITY", "quantity to adjust is required and must be greater than zero")
	}
	roundedQty := qty.Round(6)
	if !roundedQty.Equal(qty) {
		return CreateAdjustmentResponse{}, apierr.BadRequest("INVALID_QUANTITY", "quantity supports at most 6 decimal places")
	}
	if roundedQty.GreaterThanOrEqual(mustDec(maxQuantity)) {
		return CreateAdjustmentResponse{}, apierr.BadRequest("INVALID_QUANTITY", "quantity is too large for NUMERIC(18,6)")
	}
	qty = roundedQty

	requestHash := hashParts("adjustment", rewardIDStr, fmtQty(qty), reason)
	now := s.now()
	todayIST := timeutil.TodayIST(now)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return CreateAdjustmentResponse{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := advisoryLock(ctx, tx, "adjustment:"+key); err != nil {
		return CreateAdjustmentResponse{}, err
	}

	// Replay / key-reuse check.
	var exID, exRewardID, exQtyText, exReason, exHash string
	var exCreatedAt time.Time
	err = tx.QueryRow(ctx,
		`SELECT id::text, reward_id::text, quantity_delta::text, reason, request_hash, created_at
		   FROM reward_adjustments WHERE idempotency_key = $1`, key,
	).Scan(&exID, &exRewardID, &exQtyText, &exReason, &exHash, &exCreatedAt)
	if err == nil {
		if exHash != requestHash {
			return CreateAdjustmentResponse{}, apierr.Conflict("IDEMPOTENCY_KEY_REUSED",
				"this Idempotency-Key was already used with a different request payload")
		}
		reward, rErr := scanReward(tx.QueryRow(ctx, `SELECT `+rewardColumns+` FROM rewards WHERE id = $1::text::uuid`, exRewardID))
		if rErr != nil {
			return CreateAdjustmentResponse{}, rErr
		}
		remaining, rErr := s.remainingQuantityForReward(ctx, tx, reward, todayIST)
		if rErr != nil {
			return CreateAdjustmentResponse{}, rErr
		}
		reversed, rErr := adjustmentReversedCost(ctx, tx, exID)
		if rErr != nil {
			return CreateAdjustmentResponse{}, rErr
		}
		if err := tx.Commit(ctx); err != nil {
			return CreateAdjustmentResponse{}, err
		}
		return CreateAdjustmentResponse{
			Adjustment: AdjustmentDTO{
				ID: exID, RewardID: exRewardID, QuantityDelta: fmtQty(mustDec(exQtyText)),
				Reason: exReason, CreatedAt: exCreatedAt.UTC(), Replayed: true,
			},
			Ledger: AdjustmentLedgerDTO{
				ReversedCostInr:         fmtINR(reversed),
				RemainingRewardQuantity: fmtQty(remaining),
			},
		}, nil
	}
	if !isNoRows(err) {
		return CreateAdjustmentResponse{}, err
	}

	// Lock the reward lot so concurrent adjustments cannot over-claw it.
	reward, err := scanReward(tx.QueryRow(ctx,
		`SELECT `+rewardColumns+` FROM rewards WHERE id = $1::text::uuid FOR UPDATE`, rewardIDStr))
	if isNoRows(err) {
		return CreateAdjustmentResponse{}, apierr.NotFound("REWARD_NOT_FOUND", "reward "+rewardIDStr+" does not exist")
	}
	if err != nil {
		return CreateAdjustmentResponse{}, err
	}

	remainingQty, err := s.remainingQuantityForReward(ctx, tx, reward, todayIST)
	if err != nil {
		return CreateAdjustmentResponse{}, err
	}
	if !remainingQty.IsPositive() {
		return CreateAdjustmentResponse{}, apierr.Unprocessable("REWARD_FULLY_ADJUSTED", "this reward has no remaining shares to claw back")
	}
	if qty.GreaterThan(remainingQty) {
		return CreateAdjustmentResponse{}, apierr.Unprocessable("ADJUSTMENT_EXCEEDS_REMAINING",
			fmt.Sprintf("cannot claw back %s units; only %s units remain on this reward", fmtQty(qty), fmtQty(remainingQty)))
	}

	remainingCost, err := rewardRemainingCost(ctx, tx, reward.ID)
	if err != nil {
		return CreateAdjustmentResponse{}, err
	}
	if remainingCost.IsNegative() {
		remainingCost = decimal.Zero
	}

	var reversal decimal.Decimal
	if qty.Equal(remainingQty) {
		// Full remaining clawback reverses exactly the remaining book value, so
		// repeated partial clawbacks can never leave a dust balance behind.
		reversal = remainingCost
	} else {
		reversal = roundINR(remainingCost.Mul(qty).Div(remainingQty))
	}
	if reversal.IsNegative() {
		reversal = decimal.Zero
	}
	if reversal.GreaterThan(remainingCost) {
		reversal = remainingCost
	}

	adjID := uuid.NewString()
	negDelta := qty.Neg()
	var createdAt time.Time
	err = tx.QueryRow(ctx,
		`INSERT INTO reward_adjustments (id, reward_id, quantity_delta, reason, idempotency_key, request_hash)
		 VALUES ($1, $2::text::uuid, $3::text::numeric, $4, $5, $6)
		 RETURNING created_at`,
		adjID, reward.ID, fmtQty(negDelta), reason, key, requestHash,
	).Scan(&createdAt)
	if err != nil {
		return CreateAdjustmentResponse{}, err
	}

	acctIDs, err := accountIDs(ctx, tx)
	if err != nil {
		return CreateAdjustmentResponse{}, err
	}

	// Reverse the grant proportionally: Dr Stock Inventory (units back) / Cr Reward Expense.
	qtyForLine := qty
	_, err = s.postLedger(ctx, tx, acctIDs, ledgerTxInput{
		Key:         "adjustment:" + key,
		Type:        "reward_adjustment",
		RewardID:    &reward.ID,
		ReferenceID: &adjID,
		Description: fmt.Sprintf("Clawback %s units from reward %s: %s", fmtQty(qty), reward.ID, reason),
		OccurredAt:  now,
		Lines: []ledgerLine{
			{AccountCode: acctStockInventory, Side: sideDebit, Amount: reversal, Symbol: reward.StockSymbol, Quantity: &qtyForLine},
			{AccountCode: acctRewardExpense, Side: sideCredit, Amount: reversal, Symbol: reward.StockSymbol},
		},
	})
	if err != nil {
		return CreateAdjustmentResponse{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return CreateAdjustmentResponse{}, err
	}

	return CreateAdjustmentResponse{
		Adjustment: AdjustmentDTO{
			ID: adjID, RewardID: reward.ID, QuantityDelta: fmtQty(negDelta),
			Reason: reason, CreatedAt: createdAt.UTC(), Replayed: false,
		},
		Ledger: AdjustmentLedgerDTO{
			ReversedCostInr:         fmtINR(reversal),
			RemainingRewardQuantity: fmtQty(remainingQty.Sub(qty)),
		},
	}, nil
}

func adjustmentReversedCost(ctx context.Context, q querier, adjustmentID string) (decimal.Decimal, error) {
	var text string
	err := q.QueryRow(ctx,
		`SELECT COALESCE(SUM(CASE WHEN e.entry_side = 'credit' THEN e.amount_inr ELSE -e.amount_inr END), 0)::text
		   FROM ledger_entries e
		   JOIN ledger_accounts a ON a.id = e.account_id
		   JOIN ledger_transactions t ON t.id = e.transaction_id
		  WHERE t.type = 'reward_adjustment' AND t.reference_id = $1::text::uuid AND a.code = $2`,
		adjustmentID, acctRewardExpense,
	).Scan(&text)
	if err != nil {
		return decimal.Zero, err
	}
	return mustDec(text), nil
}

// rewardRemainingCost is the net REWARD_EXPENSE balance attributed to a reward
// (grant debit minus clawback credits).
func rewardRemainingCost(ctx context.Context, q querier, rewardID string) (decimal.Decimal, error) {
	var text string
	err := q.QueryRow(ctx,
		`SELECT COALESCE(SUM(CASE WHEN e.entry_side = 'debit' THEN e.amount_inr ELSE -e.amount_inr END), 0)::text
		   FROM ledger_entries e
		   JOIN ledger_accounts a ON a.id = e.account_id
		   JOIN ledger_transactions t ON t.id = e.transaction_id
		  WHERE t.reward_id = $1::text::uuid AND a.code = $2`,
		rewardID, acctRewardExpense,
	).Scan(&text)
	if err != nil {
		return decimal.Zero, err
	}
	return mustDec(text), nil
}

// remainingQuantityForReward applies all splits/mergers up to asOf to the
// reward lot and its clawback lots, returning the net remaining units.
func (s *Service) remainingQuantityForReward(ctx context.Context, q querier, reward rewardRow, asOf time.Time) (decimal.Decimal, error) {
	lots := []portfolio.Lot{{
		RewardID: reward.ID,
		Symbol:   reward.StockSymbol,
		Date:     timeutil.DateIST(reward.RewardedAt),
		Quantity: reward.Quantity,
	}}

	rows, err := q.Query(ctx,
		`SELECT quantity_delta::text, created_at FROM reward_adjustments WHERE reward_id = $1::text::uuid`, reward.ID)
	if err != nil {
		return decimal.Zero, err
	}
	for rows.Next() {
		var deltaText string
		var createdAt time.Time
		if err := rows.Scan(&deltaText, &createdAt); err != nil {
			rows.Close()
			return decimal.Zero, err
		}
		lots = append(lots, portfolio.Lot{
			RewardID: reward.ID,
			Symbol:   reward.StockSymbol,
			Date:     timeutil.DateIST(createdAt),
			Quantity: mustDec(deltaText),
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return decimal.Zero, err
	}

	actions, err := loadCorporateActions(ctx, q)
	if err != nil {
		return decimal.Zero, err
	}

	positions := portfolio.ComputePositions(asOf, lots, actions)
	total := decimal.Zero
	for _, units := range positions {
		total = total.Add(units)
	}
	return roundQty(total), nil
}

// loadCorporateActions loads all corporate actions ordered chronologically.
func loadCorporateActions(ctx context.Context, q querier) ([]portfolio.CorporateAction, error) {
	rows, err := q.Query(ctx,
		`SELECT id::text, action_type, stock_symbol, COALESCE(successor_symbol, ''),
		        COALESCE(ratio::text, '0'), effective_date, created_at
		   FROM corporate_actions
		  ORDER BY effective_date, created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var actions []portfolio.CorporateAction
	for rows.Next() {
		var a portfolio.CorporateAction
		var ratioText string
		var effective time.Time
		if err := rows.Scan(&a.ID, &a.Type, &a.Symbol, &a.Successor, &ratioText, &effective, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Ratio = mustDec(ratioText)
		a.EffectiveDate = timeutil.DateOnly(effective.Year(), effective.Month(), effective.Day())
		actions = append(actions, a)
	}
	return actions, rows.Err()
}

// loadLots loads reward and adjustment lots. If userID is nil, all users' lots
// are returned (used by corporate-action aware portfolio maths).
func (s *Service) loadLots(ctx context.Context, q querier, userID *string) ([]portfolio.Lot, error) {
	var userArg any
	if userID != nil {
		userArg = *userID
	}

	rows, err := q.Query(ctx,
		`SELECT r.id::text, r.stock_symbol, r.quantity::text, r.rewarded_at
		   FROM rewards r
		  WHERE ($1::text IS NULL OR r.user_id = ($1::text)::uuid)`,
		userArg,
	)
	if err != nil {
		return nil, err
	}
	var lots []portfolio.Lot
	for rows.Next() {
		var id, symbol, qtyText string
		var rewardedAt time.Time
		if err := rows.Scan(&id, &symbol, &qtyText, &rewardedAt); err != nil {
			rows.Close()
			return nil, err
		}
		lots = append(lots, portfolio.Lot{
			RewardID: id, Symbol: symbol, Date: timeutil.DateIST(rewardedAt), Quantity: mustDec(qtyText),
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	adjRows, err := q.Query(ctx,
		`SELECT a.reward_id::text, r.stock_symbol, a.quantity_delta::text, a.created_at
		   FROM reward_adjustments a
		   JOIN rewards r ON r.id = a.reward_id
		  WHERE ($1::text IS NULL OR r.user_id = ($1::text)::uuid)`,
		userArg,
	)
	if err != nil {
		return nil, err
	}
	defer adjRows.Close()
	for adjRows.Next() {
		var rewardID, symbol, deltaText string
		var createdAt time.Time
		if err := adjRows.Scan(&rewardID, &symbol, &deltaText, &createdAt); err != nil {
			return nil, err
		}
		lots = append(lots, portfolio.Lot{
			RewardID: rewardID, Symbol: symbol, Date: timeutil.DateIST(createdAt), Quantity: mustDec(deltaText),
		})
	}
	return lots, adjRows.Err()
}

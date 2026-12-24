package service

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Ritik-The-Dev/stocky-backend/internal/apierr"
	"github.com/Ritik-The-Dev/stocky-backend/internal/timeutil"
)

// CreateCorporateActionInput is the admin input for recording a split, merger
// or delisting. Actions with a future effective date take effect automatically
// on that date in IST.
type CreateCorporateActionInput struct {
	StockSymbol     string
	ActionType      string
	Ratio           *decimal.Decimal
	SuccessorSymbol string
	CashPerShareInr *decimal.Decimal
	EffectiveDate   string
	Notes           string
}

// CorporateActionDTO is the public representation of a corporate action.
type CorporateActionDTO struct {
	ID              string    `json:"id"`
	StockSymbol     string    `json:"stockSymbol"`
	ActionType      string    `json:"actionType"`
	Ratio           *string   `json:"ratio"`
	SuccessorSymbol *string   `json:"successorSymbol"`
	CashPerShareInr *string   `json:"cashPerShareInr"`
	EffectiveDate   string    `json:"effectiveDate"`
	Notes           string    `json:"notes,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

// SaleNote explains that merger cash consideration is recorded for manual
// settlement and is not auto-posted to the user ledger.
const mergerCashNote = "cash consideration (if any) is recorded for manual settlement; it is not credited automatically"

// CreateCorporateAction records a corporate action. Positions are derived from
// these events at read time (date-aware), so existing reward lots never need to
// be rewritten. New rewards in a delisted/merged symbol are rejected from the
// ex-date onward.
func (s *Service) CreateCorporateAction(ctx context.Context, in CreateCorporateActionInput) (CorporateActionDTO, error) {
	symbol := normalizeSymbol(in.StockSymbol)
	if symbol == "" || len(symbol) > 20 {
		return CorporateActionDTO{}, apierr.BadRequest("INVALID_STOCK_SYMBOL", "stockSymbol is required and must be at most 20 characters")
	}
	actionType := strings.ToLower(strings.TrimSpace(in.ActionType))
	if actionType != "split" && actionType != "merger" && actionType != "delisting" {
		return CorporateActionDTO{}, apierr.BadRequest("INVALID_ACTION_TYPE", "actionType must be one of: split, merger, delisting")
	}

	effectiveDate, err := timeutil.ParseDate(strings.TrimSpace(in.EffectiveDate))
	if err != nil {
		return CorporateActionDTO{}, apierr.BadRequest("INVALID_EFFECTIVE_DATE", "effectiveDate must be in YYYY-MM-DD format")
	}

	successor := normalizeSymbol(in.SuccessorSymbol)
	notes := strings.TrimSpace(in.Notes)
	if len(notes) > 1000 {
		return CorporateActionDTO{}, apierr.BadRequest("INVALID_NOTES", "notes must be at most 1000 characters")
	}

	var ratioPtr *decimal.Decimal
	var cashPtr *decimal.Decimal

	switch actionType {
	case "split":
		if in.Ratio == nil {
			return CorporateActionDTO{}, apierr.BadRequest("INVALID_RATIO", "ratio is required for a split (e.g. 2 for a 1:2 split, 0.5 for a 2:1 reverse split)")
		}
		r := in.Ratio.Round(6)
		if !r.IsPositive() || !r.Equal(*in.Ratio) || r.Equal(decimal.NewFromInt(1)) {
			return CorporateActionDTO{}, apierr.BadRequest("INVALID_RATIO", "ratio must be a positive number other than 1 with at most 6 decimal places")
		}
		if successor != "" {
			return CorporateActionDTO{}, apierr.BadRequest("INVALID_SUCCESSOR", "successorSymbol is not allowed for a split")
		}
		ratioPtr = &r

	case "merger":
		if in.Ratio == nil {
			return CorporateActionDTO{}, apierr.BadRequest("INVALID_RATIO", "ratio (successor units per old unit) is required for a merger")
		}
		r := in.Ratio.Round(6)
		if !r.IsPositive() || !r.Equal(*in.Ratio) {
			return CorporateActionDTO{}, apierr.BadRequest("INVALID_RATIO", "ratio must be positive with at most 6 decimal places")
		}
		if successor == "" || len(successor) > 20 {
			return CorporateActionDTO{}, apierr.BadRequest("INVALID_SUCCESSOR", "successorSymbol is required for a merger")
		}
		if successor == symbol {
			return CorporateActionDTO{}, apierr.BadRequest("INVALID_SUCCESSOR", "successorSymbol must differ from stockSymbol")
		}
		ratioPtr = &r
		if in.CashPerShareInr != nil {
			c := in.CashPerShareInr.Round(4)
			if c.IsNegative() || !c.Equal(*in.CashPerShareInr) {
				return CorporateActionDTO{}, apierr.BadRequest("INVALID_CASH_PER_SHARE", "cashPerShareInr must be non-negative with at most 4 decimal places")
			}
			if c.IsPositive() {
				cashPtr = &c
			}
		}

	case "delisting":
		if in.Ratio != nil || in.SuccessorSymbol != "" || in.CashPerShareInr != nil {
			return CorporateActionDTO{}, apierr.BadRequest("INVALID_DELISTING", "ratio, successorSymbol and cashPerShareInr are not allowed for a delisting")
		}
	}

	now := s.now()
	todayIST := timeutil.TodayIST(now)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return CorporateActionDTO{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := advisoryLock(ctx, tx, "corporate-action:"+symbol); err != nil {
		return CorporateActionDTO{}, err
	}

	var stockStatus string
	err = tx.QueryRow(ctx, `SELECT status FROM stocks WHERE symbol = $1`, symbol).Scan(&stockStatus)
	if isNoRows(err) {
		return CorporateActionDTO{}, apierr.NotFound("STOCK_NOT_FOUND", "stock "+symbol+" does not exist")
	}
	if err != nil {
		return CorporateActionDTO{}, err
	}
	if stockStatus != "active" {
		return CorporateActionDTO{}, apierr.Unprocessable("STOCK_NOT_ACTIVE", "stock "+symbol+" is not active (status: "+stockStatus+")")
	}

	var successorArg, cashArg, notesArg any
	if successor != "" {
		successorArg = successor
		if actionType == "merger" {
			var successorStatus string
			err := tx.QueryRow(ctx, `SELECT status FROM stocks WHERE symbol = $1`, successor).Scan(&successorStatus)
			if isNoRows(err) {
				if _, err := tx.Exec(ctx,
					`INSERT INTO stocks (symbol, name) VALUES ($1, $2)`,
					successor, successor+" (successor of "+symbol+")",
				); err != nil {
					return CorporateActionDTO{}, err
				}
			} else if err != nil {
				return CorporateActionDTO{}, err
			} else if successorStatus != "active" {
				return CorporateActionDTO{}, apierr.Unprocessable("SUCCESSOR_NOT_ACTIVE",
					"successor stock "+successor+" is not active (status: "+successorStatus+")")
			}
		}
	}
	if cashPtr != nil {
		cashArg = cashPtr.String()
	}
	if notes != "" {
		notesArg = notes
	}

	var ratioArg any
	if ratioPtr != nil {
		ratioArg = ratioPtr.String()
	}

	actionID := uuid.NewString()
	var createdAt time.Time
	err = tx.QueryRow(ctx,
		`INSERT INTO corporate_actions
			(id, stock_symbol, action_type, ratio, successor_symbol, cash_per_share_inr, effective_date, notes)
		 VALUES ($1, $2, $3, $4::text::numeric, $5, $6::text::numeric, $7::text::date, $8)
		 RETURNING created_at`,
		actionID, symbol, actionType, ratioArg, successorArg, cashArg, timeutil.FormatDate(effectiveDate), notesArg,
	).Scan(&createdAt)
	if err != nil {
		if isUniqueViolation(err) {
			return CorporateActionDTO{}, apierr.Conflict("CORPORATE_ACTION_EXISTS",
				"an identical corporate action already exists for "+symbol+" on "+timeutil.FormatDate(effectiveDate))
		}
		return CorporateActionDTO{}, err
	}

	// Update the denormalised stock status only once the action is effective.
	// Reward creation also checks corporate_actions directly, so future-dated
	// actions are enforced on their ex-date even before this flag is refreshed.
	if actionType == "merger" || actionType == "delisting" {
		if !effectiveDate.After(todayIST) {
			newStatus := "delisted"
			if actionType == "merger" {
				newStatus = "merged"
			}
			if _, err := tx.Exec(ctx,
				`UPDATE stocks SET status = $1, status_changed_at = $2 WHERE symbol = $3`,
				newStatus, now, symbol,
			); err != nil {
				return CorporateActionDTO{}, err
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return CorporateActionDTO{}, err
	}

	dto := CorporateActionDTO{
		ID:            actionID,
		StockSymbol:   symbol,
		ActionType:    actionType,
		EffectiveDate: timeutil.FormatDate(effectiveDate),
		Notes:         notes,
		CreatedAt:     createdAt.UTC(),
	}
	if ratioPtr != nil {
		v := fmtQty(*ratioPtr)
		dto.Ratio = &v
	}
	if successor != "" {
		v := successor
		dto.SuccessorSymbol = &v
	}
	if cashPtr != nil {
		v := fmtINR(*cashPtr)
		dto.CashPerShareInr = &v
	}
	if actionType == "merger" && cashPtr != nil {
		if dto.Notes == "" {
			dto.Notes = mergerCashNote
		} else {
			dto.Notes += "; " + mergerCashNote
		}
	}
	return dto, nil
}

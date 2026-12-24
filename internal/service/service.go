package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"

	"github.com/Ritik-The-Dev/stocky-backend/internal/apierr"
	"github.com/Ritik-The-Dev/stocky-backend/internal/fees"
	"github.com/Ritik-The-Dev/stocky-backend/internal/pricing"
)

// Ledger account codes (seeded by migration 001).
const (
	acctCash           = "1000"
	acctStockInventory = "1100"
	acctRewardExpense  = "4000"
	acctBrokerage      = "5000"
	acctSTT            = "5010"
	acctExchange       = "5020"
	acctSEBI           = "5030"
	acctStampDuty      = "5040"
	acctGST            = "5050"
)

const (
	sideDebit  = "debit"
	sideCredit = "credit"

	// maxQuantity is the largest value NUMERIC(18,6) can hold.
	maxQuantity = "1000000000000"
)

// Options configures a Service.
type Options struct {
	Pool            *pgxpool.Pool
	Logger          *logrus.Logger
	Provider        pricing.Provider
	ProviderTimeout time.Duration
	StaleAfter      time.Duration
	FeeRates        fees.Rates
	Clock           func() time.Time
}

// Service implements all business operations for Stocky.
type Service struct {
	pool            *pgxpool.Pool
	log             *logrus.Logger
	provider        pricing.Provider
	providerTimeout time.Duration
	staleAfter      time.Duration
	feeRates        fees.Rates
	clock           func() time.Time
}

// New creates a Service.
func New(opts Options) *Service {
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.ProviderTimeout <= 0 {
		opts.ProviderTimeout = 5 * time.Second
	}
	if opts.StaleAfter <= 0 {
		opts.StaleAfter = 2 * time.Hour
	}
	if opts.FeeRates.Brokerage.IsZero() && opts.FeeRates.STT.IsZero() {
		opts.FeeRates = fees.DefaultRates()
	}
	return &Service{
		pool:            opts.Pool,
		log:             opts.Logger,
		provider:        opts.Provider,
		providerTimeout: opts.ProviderTimeout,
		staleAfter:      opts.StaleAfter,
		feeRates:        opts.FeeRates,
		clock:           opts.Clock,
	}
}

// querier is satisfied by both *pgxpool.Pool and pgx.Tx.
type querier interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *Service) now() time.Time {
	return s.clock().UTC()
}

// Ping checks database connectivity (used by /healthz).
func (s *Service) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

func mustDec(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		panic("invalid numeric from database: " + s)
	}
	return d
}

// fmtQty renders stock units with the schema scale NUMERIC(18,6).
func fmtQty(d decimal.Decimal) string { return d.StringFixed(6) }

// fmtINR renders INR amounts with the schema scale NUMERIC(18,4).
func fmtINR(d decimal.Decimal) string { return d.StringFixed(4) }

func fmtPrice(d decimal.Decimal) string { return d.StringFixed(4) }

func roundINR(d decimal.Decimal) decimal.Decimal { return d.Round(4) }

func roundQty(d decimal.Decimal) decimal.Decimal { return d.Round(6) }

func normalizeSymbol(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

func normalizeID(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// hashParts returns a SHA-256 hex digest over length-safe delimited parts. It
// binds an idempotency key to its exact normalized request payload.
func hashParts(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func advisoryLock(ctx context.Context, q querier, key string) error {
	_, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key)
	return err
}

func accountIDs(ctx context.Context, q querier) (map[string]int16, error) {
	rows, err := q.Query(ctx, `SELECT code, id FROM ledger_accounts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ids := make(map[string]int16)
	for rows.Next() {
		var code string
		var id int16
		if err := rows.Scan(&code, &id); err != nil {
			return nil, err
		}
		ids[code] = id
	}
	return ids, rows.Err()
}

func invalidUUIDError(field string) error {
	return apierr.BadRequest("INVALID_"+strings.ToUpper(field), field+" must be a valid UUID")
}

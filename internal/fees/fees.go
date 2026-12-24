package fees

import "github.com/shopspring/decimal"

// Rates models a hypothetical Indian equity delivery (buy) fee schedule.
// All rates are fractions of turnover, e.g. 0.0003 = 0.03%.
type Rates struct {
	Brokerage   decimal.Decimal // 0.03%
	STT         decimal.Decimal // 0.1% on buy (delivery)
	ExchangeTxn decimal.Decimal // 0.00297%
	SEBI        decimal.Decimal // 0.0001%
	StampDuty   decimal.Decimal // 0.015% on buy
	GST         decimal.Decimal // 18% on (brokerage + exchange + SEBI)
}

// DefaultRates matches the rates published by Indian exchanges/brokers
// (simplified: no minimum brokerage, no DP charges).
func DefaultRates() Rates {
	return Rates{
		Brokerage:   decimal.RequireFromString("0.0003"),
		STT:         decimal.RequireFromString("0.001"),
		ExchangeTxn: decimal.RequireFromString("0.0000297"),
		SEBI:        decimal.RequireFromString("0.000001"),
		StampDuty:   decimal.RequireFromString("0.00015"),
		GST:         decimal.RequireFromString("0.18"),
	}
}

// Breakdown is the INR cost of purchasing a reward's shares. Every component is
// rounded half-up to 4 decimal places (paise fractions) and Total is the sum of
// those rounded components, so the ledger always balances exactly.
type Breakdown struct {
	Brokerage   decimal.Decimal `json:"brokerageInr"`
	STT         decimal.Decimal `json:"sttInr"`
	ExchangeTxn decimal.Decimal `json:"exchangeTxnChargesInr"`
	SEBI        decimal.Decimal `json:"sebiTurnoverFeesInr"`
	StampDuty   decimal.Decimal `json:"stampDutyInr"`
	GST         decimal.Decimal `json:"gstInr"`
	Total       decimal.Decimal `json:"totalFeesInr"`
}

// Compute calculates fees on the rounded turnover (stock purchase value).
func Compute(turnover decimal.Decimal) Breakdown {
	return Calculate(turnover, DefaultRates())
}

// Calculate calculates fees for the supplied rate card.
func Calculate(turnover decimal.Decimal, r Rates) Breakdown {
	round := func(d decimal.Decimal) decimal.Decimal { return d.Round(4) }

	b := Breakdown{
		Brokerage:   round(turnover.Mul(r.Brokerage)),
		STT:         round(turnover.Mul(r.STT)),
		ExchangeTxn: round(turnover.Mul(r.ExchangeTxn)),
		SEBI:        round(turnover.Mul(r.SEBI)),
		StampDuty:   round(turnover.Mul(r.StampDuty)),
	}
	gstBase := b.Brokerage.Add(b.ExchangeTxn).Add(b.SEBI)
	b.GST = round(gstBase.Mul(r.GST))
	b.Total = b.Brokerage.Add(b.STT).Add(b.ExchangeTxn).Add(b.SEBI).Add(b.StampDuty).Add(b.GST)
	return b
}

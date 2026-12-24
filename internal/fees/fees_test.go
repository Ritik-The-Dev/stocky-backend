package fees

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestCompute_KnownTurnover(t *testing.T) {
	// 10 shares of RELIANCE at 2950.0000 => turnover 29500.0000
	b := Compute(decimal.RequireFromString("29500.0000"))

	require.Equal(t, "8.8500", b.Brokerage.StringFixed(4))
	require.Equal(t, "29.5000", b.STT.StringFixed(4))
	require.Equal(t, "0.8762", b.ExchangeTxn.StringFixed(4)) // 0.87615 rounds half-up
	require.Equal(t, "0.0295", b.SEBI.StringFixed(4))
	require.Equal(t, "4.4250", b.StampDuty.StringFixed(4))
	require.Equal(t, "1.7560", b.GST.StringFixed(4)) // 18% of (8.85 + 0.8762 + 0.0295)
	require.Equal(t, "45.4367", b.Total.StringFixed(4))
}

func TestCompute_TotalEqualsSumOfRoundedComponents(t *testing.T) {
	for _, turnover := range []string{
		"0.0001", "1.0000", "123.4567", "999999.9999", "29500.0000", "123456789.1234",
	} {
		b := Compute(decimal.RequireFromString(turnover))
		sum := b.Brokerage.Add(b.STT).Add(b.ExchangeTxn).Add(b.SEBI).Add(b.StampDuty).Add(b.GST)
		require.Truef(t, sum.Equal(b.Total), "turnover %s: total %s != sum %s", turnover, b.Total, sum)
		// Each component is already rounded to 4 dp.
		for _, c := range []decimal.Decimal{b.Brokerage, b.STT, b.ExchangeTxn, b.SEBI, b.StampDuty, b.GST} {
			require.Truef(t, c.Equal(c.Round(4)), "component %s has more than 4 decimal places", c)
		}
	}
}

func TestCompute_TinyTurnoverRoundsToZero(t *testing.T) {
	b := Compute(decimal.RequireFromString("0.0100"))
	require.True(t, b.Total.IsZero())
}

package types

import (
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"
)

// TestTradesKeepEveryUnit closes and turns positions of the largest sizes in
// random parts. What was realized and what is left always add up to the value
// that was traded, and the lots that stay never cost more than before.
func TestTradesKeepEveryUnit(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 200 {
		m := Market{Terms: Terms{Tick: MaxTick}, FundingIndex: sdkmath.ZeroInt()}
		p, spent, realized := NewPosition(m, ""), sdkmath.ZeroInt(), sdkmath.ZeroInt()
		for range 50 {
			lots := r.Int63n(MaxLots/50) - MaxLots/100
			each := m.Terms.Value(1, uint64(1+r.Int63n(MaxPrice)))
			before := p
			closed, opened, gain := p.Trade(lots, each)
			require.EqualValues(t, size(lots), closed+opened)
			require.Equal(t, before.Lots+lots, p.Lots)
			spent, realized = spent.Add(each.MulRaw(lots)), realized.Add(gain)
			require.Equal(t, spent.String(), p.Cost.Sub(realized).String())
			if opened == 0 && p.Lots != 0 {
				require.True(t, p.Cost.Mul(sdkmath.NewIntFromUint64(before.AbsLots())).LTE(before.Cost.Mul(sdkmath.NewIntFromUint64(p.AbsLots()))))
			}
			if p.Lots == 0 {
				require.True(t, p.Cost.IsZero())
			}
		}
	}
}

func TestConfigOrder(t *testing.T) {
	good := Config{
		InitialMarginBps: 1_000, MaintenanceMarginBps: 500, FullMarginBps: 200, CloseFactorBps: 2_500, LiquidationBandBps: 100, LiquidationFeeBps: 100,
		FillBandBps: 1_000, MaxOpenLots: 10, MaxPositionLots: 5, MinInsurance: sdkmath.ZeroInt(), LiquidationCost: sdkmath.ZeroInt(), MaxPriceAgeSeconds: 60, FundingPeriodSeconds: 3_600,
		FundingGraceSeconds: 600, FundingShareBps: 10_000, MaxFundingBps: 125, MaxBasisBps: 125, PremiumMaxAgeSeconds: 60, MinVolumeBps: 1_000,
	}
	require.NoError(t, good.Validate())
	for name, change := range map[string]func(*Config){
		"no margin":        func(c *Config) { c.FullMarginBps = 0 },
		"full":             func(c *Config) { c.FullMarginBps = 501 },
		"maintenance":      func(c *Config) { c.MaintenanceMarginBps = 1_000 },
		"initial":          func(c *Config) { c.InitialMarginBps = 10_001 },
		"liquidation cost": func(c *Config) { c.LiquidationFeeBps = 101 },
		"full margin":      func(c *Config) { c.FullMarginBps = 201 },
		"position":         func(c *Config) { c.MaxPositionLots = 11 },
		"open":             func(c *Config) { c.MaxOpenLots = MaxLots + 1 },
		"small position":   func(c *Config) { c.MinPositionLots = c.MaxPositionLots + 1 },
		"close factor":     func(c *Config) { c.CloseFactorBps = MinCloseFactorBps - 1 },
		"insurance":        func(c *Config) { c.MinInsurance = sdkmath.NewInt(-1) },
		"cost":             func(c *Config) { c.LiquidationCost = sdkmath.NewInt(-1) },
		"grace":            func(c *Config) { c.FundingGraceSeconds = 3_600 },
		"funding":          func(c *Config) { c.MaxFundingBps = 126 },
		"age":              func(c *Config) { c.MaxPriceAgeSeconds = 0 },
		"basis":            func(c *Config) { c.MaxBasisBps = 126 },
		"no volume":        func(c *Config) { c.MinVolumeBps = 0 },
		"volume":           func(c *Config) { c.MinVolumeBps = MaxVolumeBps + 1 },
	} {
		c := good
		change(&c)
		require.Error(t, c.Validate(), name)
	}
}

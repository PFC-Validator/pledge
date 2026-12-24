package types

import (
	"math"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
)

// Validate checks a config on its own.
func (c Config) Validate(p Params) error {
	if _, _, err := pledgeway.ParseRef(c.Queue, p.MaxIdLength); err != nil {
		return err
	}
	if c.BorrowLtvBps == 0 || c.BorrowLtvBps >= c.LiquidationLtvBps || c.LiquidationLtvBps > c.FullLtvBps || c.FullLtvBps > BasisPoints {
		return invalid("the limits must ascend: 0 < borrow_ltv_bps < liquidation_ltv_bps <= full_ltv_bps <= %d", BasisPoints)
	}
	if c.CloseFactorBps < MinCloseFactorBps || c.CloseFactorBps > BasisPoints || c.MaxDiscountBps >= BasisPoints {
		return invalid("close_factor_bps must be %d to %d and max_discount_bps below %d", MinCloseFactorBps, BasisPoints, BasisPoints)
	}
	if !exact.Positive(c.MinDebt) || !exact.Positive(c.DebtCeiling) || c.DebtCeiling.LT(c.MinDebt) {
		return invalid("min_debt must be positive and debt_ceiling at least as much")
	}
	if !exact.Positive(c.MinPartialRepay) || !exact.NotNegative(c.MaxReserveDraw) {
		return invalid("min_partial_repay must be positive and max_reserve_draw zero or more")
	}
	if c.MinPartialRepay.MulRaw(MinPartialPart).LT(c.MinDebt) {
		return invalid("min_partial_repay must be at least 1/%d of min_debt", MinPartialPart)
	}
	if c.MaxPriceAgeSeconds <= 0 || c.MaxPriceAgeSeconds > MaxSeconds {
		return invalid("max_price_age_seconds must be 1 to %d", MaxSeconds)
	}
	return nil
}

// Validate checks a market's terms. owner is the market's.
func (t Terms) Validate(p Params, owner string) error {
	for _, d := range []string{t.CollateralDenom, t.DebtDenom} {
		if err := sdk.ValidateDenom(d); err != nil {
			return invalid("%v", err)
		}
	}
	if t.CollateralDenom == t.DebtDenom {
		return invalid("the collateral and the debt must be different assets")
	}
	for _, f := range []struct{ name, address string }{{"lender", t.Lender}, {"risk_authority", t.RiskAuthority}, {"settlement_authority", t.SettlementAuthority}} {
		if _, err := pledgeway.Address(f.name, f.address); err != nil {
			return err
		}
	}
	if t.RiskAuthority == owner || t.SettlementAuthority == owner {
		return invalid("the authorities must be independent of the owner")
	}
	if t.NoticeBlocks == 0 || t.NoticeBlocks > p.MaxNoticeBlocks {
		return invalid("notice_blocks must be 1 to %d", p.MaxNoticeBlocks)
	}
	if t.LossRule != LossRule_LOSS_RULE_LENDER_BEARS {
		return invalid("unknown loss rule %s", t.LossRule)
	}
	if t.FinalPriceSeconds <= 0 || t.FinalPriceSeconds > MaxSeconds || t.ExitSeconds < 0 || t.ExitSeconds > MaxSeconds {
		return invalid("final_price_seconds must be positive and exit_seconds zero or more, both at most %d", MaxSeconds)
	}
	return nil
}

// Validate checks a price's form.
func (p Price) Validate() error {
	if !exact.Positive(p.Mantissa) || p.Scale > 36 || p.ObservedUnixTime <= 0 || p.ObservedUnixTime > MaxTime {
		return invalid("a price needs a positive mantissa, a scale of at most 36 and a time")
	}
	return nil
}

// Digest identifies an exact config of a market.
func (c Config) Digest(chainID, market string) ([]byte, error) {
	return digest(pledgeway.MarketConfigDomain, &ConfigBinding{ChainId: chainID, Market: market, Config: c})
}

// Digest identifies an event by what its proposer chose.
func (e MarketEvent) Digest(chainID string) ([]byte, error) {
	zero := sdkmath.ZeroInt()
	e.State, e.Commitment, e.PriorNum, e.PriorDen, e.AppliedHeight = 0, nil, zero, zero, 0
	return digest(pledgeway.MarketEventDomain, &EventBinding{ChainId: chainID, Event: e})
}

func digest(domain string, m pledgeway.Marshaler) ([]byte, error) {
	b, err := pledgeway.SigningBytes(domain, m)
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// NewPosition is an account without anything in it.
func NewPosition(market, borrower string) Position {
	zero := sdkmath.ZeroInt()
	return Position{Market: market, Borrower: borrower, Collateral: zero, Debt: zero, Credit: zero, Impaired: zero, BlockRepaid: zero}
}

// Empty reports whether nothing is left in a position.
func (p Position) Empty() bool { return p.Collateral.IsZero() && p.Debt.IsZero() && p.Credit.IsZero() }

// Rate is a price of one base unit of collateral as a fraction, with the
// market's priced units applied.
type Rate struct{ Num, Den sdkmath.Int }

// Rate applies the market's priced units to a price.
func (m Market) Rate(p Price) Rate {
	return Rate{Num: p.Mantissa.Mul(m.UnitNum), Den: exact.Pow10(p.Scale).Mul(m.UnitDen)}
}

// Value is what some collateral is worth, rounded down.
func (r Rate) Value(collateral sdkmath.Int) sdkmath.Int {
	return exact.Capped(collateral, r.Num, r.Den)
}

// Collateral is the least collateral that is worth a value.
func (r Rate) Collateral(value sdkmath.Int) sdkmath.Int { return exact.CappedUp(value, r.Den, r.Num) }

// Within reports whether a debt is at most ltv hundredths of a percent of a
// value.
func Within(debt, value sdkmath.Int, ltvBps uint32) bool {
	return debt.MulRaw(BasisPoints).LTE(value.MulRaw(int64(ltvBps)))
}

// LtvBps is a debt's part of a value, rounded up. A debt against nothing shows
// the largest number.
func LtvBps(debt, value sdkmath.Int) uint32 {
	if debt.IsZero() {
		return 0
	}
	if value.IsZero() {
		return math.MaxUint32
	}
	ltv := exact.MulDivUp(debt, sdkmath.NewInt(BasisPoints), value)
	if !ltv.IsUint64() || ltv.Uint64() > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(ltv.Uint64())
}

// Improved reports whether a position owes a smaller part of its collateral
// than before. The price does not matter for that.
func Improved(debt, collateral, debtBefore, collateralBefore sdkmath.Int) bool {
	if debt.IsZero() {
		return true
	}
	return debt.Mul(collateralBefore).LTE(debtBefore.Mul(collateral))
}

// CollateralOwed is what the market's custody must hold of the collateral, and
// DebtOwed of the debt's asset.
func (m Market) CollateralOwed() sdkmath.Int { return m.Collateral.Add(m.Inventory) }

func (m Market) DebtOwed() sdkmath.Int { return m.Cash.Add(m.Reserve).Add(m.Credits) }

// Open reports whether the event still waits for something.
func (e MarketEvent) Open() bool {
	return e.State == EventState_EVENT_STATE_PROPOSED || e.State == EventState_EVENT_STATE_APPROVED
}

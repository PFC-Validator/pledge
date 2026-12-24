package types

import (
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// ValidateAmount checks that an amount of coins is positive and within bounds.
func ValidateAmount(amount sdkmath.Int) error {
	if amount.IsNil() || !amount.IsPositive() || amount.GT(MaxAmount) {
		return invalid("an amount must be positive and at most 2^128")
	}
	return nil
}

// ValidateShares checks an amount of shares.
func ValidateShares(shares sdkmath.Int) error {
	if shares.IsNil() || !shares.IsPositive() || shares.GT(MaxShares) {
		return invalid("shares must be positive and at most 2^160")
	}
	return nil
}

// ValidateBound checks the least that an owner accepts. Zero is no bound.
func ValidateBound(bound sdkmath.Int) error {
	if !inRange(bound, MaxShares) {
		return invalid("a minimum cannot be negative or above 2^160")
	}
	return nil
}

func inRange(i, most sdkmath.Int) bool { return !i.IsNil() && !i.IsNegative() && i.LTE(most) }

// Lends reports whether the pool may have loans.
func (t Terms) Lends() bool { return t.MaxUtilizationBps > 0 }

// Validate checks a pool's terms.
func (t Terms) Validate(p Params) error {
	if err := sdk.ValidateDenom(t.Denom); err != nil {
		return invalid("%v", err)
	}
	if len(t.Holdings) > int(p.MaxHoldings) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a pool has at most %d holdings", p.MaxHoldings)
	}
	for i, h := range t.Holdings {
		if err := sdk.ValidateDenom(h.Denom); err != nil {
			return invalid("%v", err)
		}
		if h.Denom == t.Denom || slices.ContainsFunc(t.Holdings[:i], func(o HoldingTerms) bool { return o.Denom == h.Denom }) {
			return invalid("%s is listed twice", h.Denom)
		}
		if h.MaxWeightBps == 0 || h.MaxWeightBps > BasisPoints {
			return invalid("the weight of %s must be 1 to %d basis points", h.Denom, BasisPoints)
		}
		if h.MaxPriceAgeSeconds < 1 || h.MaxPriceAgeSeconds > MaxPeriodSeconds {
			return invalid("the price age of %s must be 1 to %d seconds", h.Denom, MaxPeriodSeconds)
		}
	}
	for _, f := range []struct {
		name  string
		value int64
	}{
		{"exit_delay_seconds", t.ExitDelaySeconds}, {"grace_seconds", t.GraceSeconds}, {"recovery_seconds", t.RecoverySeconds},
	} {
		if f.value < 0 || f.value > MaxPeriodSeconds {
			return invalid("%s must be 0 to %d", f.name, MaxPeriodSeconds)
		}
	}
	for _, f := range []struct {
		name       string
		value, max uint32
	}{
		{"max_utilization_bps", t.MaxUtilizationBps, BasisPoints}, {"rate_bps", t.RateBps, MaxRateBps},
		{"subsidy_bps", t.SubsidyBps, MaxRateBps}, {"max_slippage_bps", t.MaxSlippageBps, BasisPoints - 1},
	} {
		if f.value > f.max {
			return invalid("%s must be at most %d", f.name, f.max)
		}
	}
	if err := ValidateAmount(t.MaxAssets); err != nil {
		return errorsmod.Wrap(err, "max_assets")
	}
	if err := ValidateAmount(t.MinDeposit); err != nil {
		return errorsmod.Wrap(err, "min_deposit")
	}
	if t.MinDeposit.GT(t.MaxAssets) {
		return invalid("min_deposit is above max_assets")
	}
	if !inRange(t.MaxDailyTrade, MaxAmount) {
		return invalid("max_daily_trade must be 0 to 2^128")
	}
	// Without notice, whoever learns of a loss or a price first could leave
	// before the pool does.
	if (t.Lends() || len(t.Holdings) > 0) && t.ExitDelaySeconds == 0 {
		return invalid("a pool that lends or holds priced assets needs an exit delay")
	}
	if t.Lends() && t.RecoverySeconds == 0 {
		return invalid("a pool that lends needs recovery_seconds")
	}
	return nil
}

// NewPool returns an empty pool.
func NewPool(id, manager, custody string, terms Terms, height, now int64) Pool {
	zero := sdkmath.ZeroInt()
	p := Pool{
		Id: id, Manager: manager, Terms: terms, Custody: custody, CreatedHeight: height, AccruedUnixTime: now, RecoveredUnixTime: now,
		TotalShares: zero, Cash: zero, Principal: zero, Interest: zero, DebtIndex: zero, PendingDeposits: zero, Payable: zero,
		Reserve: zero, SubsidyRemainder: zero, Recovering: zero, SubsidyPaid: zero, WrittenOff: zero, Recovered: zero, Traded: zero,
	}
	for _, h := range terms.Holdings {
		p.Holdings = append(p.Holdings, Holding{Denom: h.Denom, Amount: zero})
	}
	return p
}

// CustodyVault names the x/collateral vault of a pool. A pool's own ID may
// have any length and namespace, so it is hashed.
func CustodyVault(pool string) string {
	return Namespace + "/" + pledgeway.HashHex([]byte(pool))
}

// Denoms lists the pool's assets, its own denom first.
func (t Terms) Denoms() []string {
	denoms := []string{t.Denom}
	for _, h := range t.Holdings {
		denoms = append(denoms, h.Denom)
	}
	return denoms
}

// HoldingIndex finds a priced asset, or returns -1.
func (p Pool) HoldingIndex(denom string) int {
	return slices.IndexFunc(p.Holdings, func(h Holding) bool { return h.Denom == denom })
}

// Held is what x/collateral has to hold of one of the pool's assets.
func (p Pool) Held(denom string) sdkmath.Int {
	if denom == p.Terms.Denom {
		return p.Cash.Add(p.Liabilities())
	}
	return p.Holdings[p.HoldingIndex(denom)].Amount
}

// IsPending reports whether the request can still settle or be cancelled.
func (r Request) IsPending() bool { return r.State == RequestState_REQUEST_STATE_PENDING }

// IsOpen reports whether the request still has something to come.
func (r Request) IsOpen() bool { return r.IsPending() || r.Payable.IsPositive() }

// IssuedDenom is what an issuer mints.
func IssuedDenom(issuer string) string { return IssuedPrefix + issuer }

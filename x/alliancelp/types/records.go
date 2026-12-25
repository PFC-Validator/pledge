package types

import (
	"math/big"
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

// ValidateAmount checks that an amount is positive and within bounds.
func ValidateAmount(amount sdkmath.Int) error {
	if amount.IsNil() || !amount.IsPositive() || amount.GT(MaxAmount) {
		return invalid("an amount must be positive and at most 2^128")
	}
	return nil
}

// ValidateCoin checks the denom and the amount.
func ValidateCoin(c sdk.Coin) error {
	if err := sdk.ValidateDenom(c.Denom); err != nil {
		return invalid("%v", err)
	}
	return ValidateAmount(c.Amount)
}

// ValidateCoins checks a list of one or two coins.
func ValidateCoins(coins sdk.Coins) error {
	if len(coins) == 0 || len(coins) > 2 {
		return invalid("name one or two coins")
	}
	for _, c := range coins {
		if err := ValidateCoin(c); err != nil {
			return err
		}
	}
	if !coins.IsValid() {
		return invalid("the coins are not in order")
	}
	return nil
}

// ValidateID checks an object ID of this module.
func ValidateID(id string) error {
	_, _, err := pledgeway.ParseRef(id, MaxIDLength)
	return err
}

// PositionScope is the policy scope of an account's position in a venue. It is
// "<account>.<venue namespace>.<venue name>".
func PositionScope(account, venue string) string {
	b := []byte(account + "." + venue)
	b[len(account)+1+slices.Index([]byte(venue), '/')] = '.'
	return string(b)
}

// Validate checks a venue's terms.
func (v Venue) Validate() error {
	if err := ValidateID(v.Id); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(v.Kind, MaxIDLength); err != nil {
		return err
	}
	if v.Pool == "" || len(v.Pool) > maxPoolLength {
		return invalid("venue %s needs a pool name of at most %d characters", v.Id, maxPoolLength)
	}
	if len(v.Denoms) != 2 || v.Denoms[0] >= v.Denoms[1] {
		return invalid("venue %s needs two denoms in ascending order", v.Id)
	}
	for _, d := range v.Denoms {
		if err := sdk.ValidateDenom(d); err != nil {
			return invalid("%v", err)
		}
	}
	if v.ShareDenom != "" {
		if err := sdk.ValidateDenom(v.ShareDenom); err != nil || slices.Contains(v.Denoms, v.ShareDenom) {
			return invalid("venue %s has no usable share denom", v.Id)
		}
	}
	if _, err := pledgeway.Address("venue address", v.Address); err != nil {
		return err
	}
	if v.FeeMode != FeeMode_FEE_MODE_CLAIMABLE && v.FeeMode != FeeMode_FEE_MODE_EMBEDDED && v.FeeMode != FeeMode_FEE_MODE_NONE {
		return invalid("venue %s has no known fee mode", v.Id)
	}
	if v.State != VenueState_VENUE_STATE_ACTIVE && v.State != VenueState_VENUE_STATE_RETIRED {
		return invalid("venue %s has no known state", v.Id)
	}
	return nil
}

// Validate checks the terms without their assigned fields.
func (t Terms) Validate() error {
	if t.ReturnTo != "" {
		if _, err := pledgeway.Address("return_to", t.ReturnTo); err != nil {
			return err
		}
	}
	// Adding as uint64 cannot wrap around.
	if uint64(t.TreasuryBps)+uint64(t.RetainedBps)+uint64(t.IncentiveBps) != BasisPoints {
		return invalid("the shares of a harvest must add up to %d", BasisPoints)
	}
	if (t.IncentiveBps > 0) != (t.IncentiveProgram != "") {
		return invalid("name an incentive program exactly when it gets a share")
	}
	if t.IncentiveProgram != "" {
		return ValidateID(t.IncentiveProgram)
	}
	return nil
}

// Same reports whether two versions say the same.
func (t Terms) Same(o Terms) bool {
	t.Version, t.Height, o.Version, o.Height = 0, 0, 0, 0
	return t == o
}

// Validate checks an account's fixed fields.
func (a Account) Validate(maxFunders uint32) error {
	if err := ValidateID(a.Id); err != nil {
		return err
	}
	for _, f := range []struct{ name, address string }{{"owner", a.Owner}, {"admin", a.Admin}} {
		if _, err := pledgeway.Address(f.name, f.address); err != nil {
			return err
		}
	}
	if len(a.Funders) > int(maxFunders) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "an account has at most %d funders", maxFunders)
	}
	for i, f := range a.Funders {
		if _, err := pledgeway.Address("funder", f); err != nil {
			return err
		}
		if slices.Contains(a.Funders[:i], f) {
			return invalid("funder %s is named twice", f)
		}
	}
	return nil
}

// ZeroBalance is the balance of a denom the account never held.
func ZeroBalance(account, denom string) Balance {
	zero := sdkmath.ZeroInt()
	return Balance{Account: account, Denom: denom, Idle: zero, Pending: zero, Funded: zero, Returned: zero, Sold: zero, Bought: zero}
}

// Split divides a harvest by the terms. Whole atoms go by the largest
// remainder, and a tie goes to the treasury, then to what is retained, then to
// incentives. A share of zero gets nothing.
func (t Terms) Split(amount sdkmath.Int) (treasury, retained, incentive sdkmath.Int) {
	parts := Apportion(amount, []uint32{t.TreasuryBps, t.RetainedBps, t.IncentiveBps})
	return parts[0], parts[1], parts[2]
}

// Apportion divides an amount by weights that add up to BasisPoints. Ties go
// to the earlier weight.
func Apportion(amount sdkmath.Int, weights []uint32) []sdkmath.Int {
	whole := big.NewInt(BasisPoints)
	parts, rest := make([]sdkmath.Int, len(weights)), make([]int64, len(weights))
	left := amount
	for i, w := range weights {
		quotient, remainder := new(big.Int).QuoRem(amount.MulRaw(int64(w)).BigInt(), whole, new(big.Int))
		parts[i], rest[i] = sdkmath.NewIntFromBigInt(quotient), remainder.Int64()
		left = left.Sub(parts[i])
	}
	// The floors leave less than one atom for each weight that has a remainder.
	for ; left.IsPositive(); left = left.SubRaw(1) {
		best := 0
		for i := range rest {
			if rest[i] > rest[best] {
				best = i
			}
		}
		parts[best], rest[best] = parts[best].AddRaw(1), 0
	}
	return parts
}

// SimulatedPoolID checks the name of a test pool, which is part of a denom.
func SimulatedPoolID(id string) error { return pledgeway.ValidateID(id, MaxIDLength) }

// Validate checks a test pool.
func (p SimulatedPool) Validate() error {
	if err := SimulatedPoolID(p.Id); err != nil {
		return err
	}
	if sdk.ValidateDenom(p.DenomA) != nil || sdk.ValidateDenom(p.DenomB) != nil || p.DenomA >= p.DenomB {
		return invalid("pool %s needs two denoms in ascending order", p.Id)
	}
	if p.FeeBps >= BasisPoints {
		return invalid("pool %s takes everything as a fee", p.Id)
	}
	if p.FeeMode < FeeMode_FEE_MODE_CLAIMABLE || p.FeeMode > FeeMode_FEE_MODE_NONE {
		return invalid("pool %s has no known fee mode", p.Id)
	}
	if p.State < SimulatedPoolState_SIMULATED_POOL_STATE_ACTIVE || p.State > SimulatedPoolState_SIMULATED_POOL_STATE_HALTED {
		return invalid("pool %s has no known state", p.Id)
	}
	for _, v := range []sdkmath.Int{p.ReserveA, p.ReserveB, p.Shares, p.ClaimIndexA, p.ClaimIndexB, p.UnclaimedA, p.UnclaimedB} {
		if v.IsNil() || v.IsNegative() {
			return invalid("pool %s has a missing or negative amount", p.Id)
		}
	}
	if p.FeeIndex.IsNil() {
		return invalid("pool %s has no fee index", p.Id)
	}
	if p.Shares.IsPositive() != (p.ReserveA.IsPositive() && p.ReserveB.IsPositive()) {
		return invalid("pool %s has shares without reserves, or reserves without shares", p.Id)
	}
	return nil
}

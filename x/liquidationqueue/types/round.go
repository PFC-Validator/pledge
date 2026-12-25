package types

import (
	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway/exact"
)

// The rounding favours the round: a bid never gets more than its exact part,
// and what is lost stays in the round until its last bid leaves.

// NewRound starts an empty round.
func NewRound(queue string, slot uint32, round uint64) Round {
	zero := sdkmath.ZeroInt()
	return Round{Queue: queue, Slot: slot, Round: round, Funds: zero, Shares: zero, Collateral: zero, Index: zero, Remainder: zero, Minted: zero}
}

// Join adds funds and returns the shares for them.
func (r *Round) Join(amount sdkmath.Int) sdkmath.Int {
	shares := amount.Mul(ShareUnit)
	if r.Shares.IsPositive() {
		shares = exact.MulDiv(amount, r.Shares, r.Funds)
	}
	r.Funds, r.Shares, r.Minted = r.Funds.Add(amount), r.Shares.Add(shares), r.Minted.Add(shares)
	return shares
}

// Start is the index from which new shares earn. It is rounded up, so that
// they get nothing of what was bought before.
func (r Round) Start() sdkmath.Int {
	if r.Remainder.IsPositive() {
		return r.Index.AddRaw(1)
	}
	return r.Index
}

// Unspent is what some shares are worth.
func (r Round) Unspent(shares sdkmath.Int) sdkmath.Int {
	if shares.IsZero() {
		return sdkmath.ZeroInt()
	}
	return exact.MulDiv(shares, r.Funds, r.Shares)
}

// Earned is the collateral that some shares bought since an index.
//
// Both indexes were rounded by less than one, so a part that is exactly a
// whole unit can look like slightly less. The two that are added make up for
// it. A bid can then get more than its exact part by at most twice its shares
// over IndexUnit. While fewer than a quarter of IndexUnit were ever minted,
// that is less than one for all bids together. Whole numbers that add up to
// less than one more than what was bought add up to no more than it.
func (r Round) Earned(shares, since sdkmath.Int) sdkmath.Int {
	index := r.Index.Sub(since)
	if !index.IsPositive() {
		return sdkmath.ZeroInt()
	}
	if r.Minted.LT(IndexUnit.QuoRaw(4)) {
		index = index.AddRaw(2)
	}
	return exact.MulDiv(shares, index, IndexUnit)
}

// Unsettled is what a bid has earned beyond what was set apart.
func (r Round) Unsettled(b Bid) sdkmath.Int {
	return sdkmath.MaxInt(sdkmath.ZeroInt(), r.Earned(b.Shares, b.Index).Sub(b.Settled))
}

// Split sets apart what a bid has earned before its shares change. It rounds
// down, so that splitting often cannot add up to more.
func (r *Round) Split(b *Bid) {
	earned := sdkmath.MaxInt(sdkmath.ZeroInt(), exact.MulDiv(b.Shares, sdkmath.MaxInt(sdkmath.ZeroInt(), r.Index.Sub(b.Index)), IndexUnit).Sub(b.Settled))
	r.apart(b, earned)
	b.Index, b.Settled = r.Start(), sdkmath.ZeroInt()
}

// Settle sets apart what a bid has earned, once.
func (r *Round) Settle(b *Bid) { r.apart(b, r.Unsettled(*b)) }

func (r *Round) apart(b *Bid, earned sdkmath.Int) {
	b.Claimable, b.Settled, r.Collateral = b.Claimable.Add(earned), b.Settled.Add(earned), r.Collateral.Sub(earned)
}

// Leave takes an amount out for an owner of shares, and returns the shares
// that it burns. All of what the shares are worth burns all of them.
func (r *Round) Leave(shares, amount sdkmath.Int) sdkmath.Int {
	burn := shares
	if amount.LT(r.Unspent(shares)) {
		burn = exact.MulDivUp(amount, r.Shares, r.Funds)
	}
	r.Funds, r.Shares = r.Funds.Sub(amount), r.Shares.Sub(burn)
	return burn
}

// Buy spends funds on collateral for every share, without looking at any bid.
func (r *Round) Buy(collateral, cost sdkmath.Int) {
	r.Funds, r.Collateral = r.Funds.Sub(cost), r.Collateral.Add(collateral)
	scaled := collateral.Mul(IndexUnit).Add(r.Remainder)
	r.Index, r.Remainder = r.Index.Add(scaled.Quo(r.Shares)), scaled.Mod(r.Shares)
	// A round that is nearly used up ends too. Otherwise the next bids would
	// need ever more shares for the same funds.
	r.Over = r.Funds.IsZero() || r.Shares.GT(r.Funds.Mul(MaxShareGrowth)) || r.Index.GT(MaxIndex)
}

// Open reports whether a bid still has something to spend or to claim.
func (b Bid) Open() bool {
	return b.Waiting.IsPositive() || b.Shares.IsPositive() || b.Claimable.IsPositive()
}

// Fees returns the liquidator's and the reserve's part of some proceeds.
func (t Terms) Fees(proceeds sdkmath.Int) (liquidator, reserve sdkmath.Int) {
	part := func(bps uint32) sdkmath.Int {
		return exact.MulDiv(proceeds, sdkmath.NewInt(int64(bps)), sdkmath.NewInt(BasisPoints))
	}
	return part(t.LiquidatorFeeBps), part(t.ReserveFeeBps)
}

// Gross is the least that proceeds must be for a target to remain after the
// fees.
func (t Terms) Gross(target sdkmath.Int) sdkmath.Int {
	return exact.MulDivUp(target, sdkmath.NewInt(BasisPoints), sdkmath.NewInt(int64(BasisPoints-t.LiquidatorFeeBps-t.ReserveFeeBps)))
}

// Net is what the seller receives.
func (f Fill) Net() sdkmath.Int { return f.Proceeds.Sub(f.LiquidatorFee) }

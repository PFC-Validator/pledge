package types

import (
	"math/big"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// Scale is one whole unit of an index.
var Scale = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

// maxFees is more than any lot can earn: 2^128 invariant units, scaled.
var maxFees = new(big.Int).Lsh(Scale, 128)

// Pool is what an adapter says about a pool.
type Pool struct {
	Address    sdk.AccAddress
	ShareDenom string
	FeeMode    FeeMode
	Simulated  bool
	// Open is false when the pool takes no new liquidity and no trades.
	Open bool
	// Reserves are in ascending order of denom, which is also how they are
	// kept when one of them is zero.
	Reserves [2]sdk.Coin
	Shares   sdkmath.Int
	// FeeIndex is the invariant growth per share that fees caused, less what
	// losses took back, scaled by Scale. Only embedded pools have one.
	FeeIndex sdkmath.Int
}

// Invariant is sqrt(a*b) scaled by Scale and rounded down.
func Invariant(a, b sdkmath.Int) *big.Int {
	v := new(big.Int).Mul(a.BigInt(), b.BigInt())
	return v.Sqrt(v.Mul(v, new(big.Int).Mul(Scale, Scale)))
}

// invariant is the scaled invariant rounded down and rounded up.
func (p Pool) invariant() (low, high *big.Int) {
	a, b := p.Reserves[0].Amount, p.Reserves[1].Amount
	low = Invariant(a, b)
	exact := new(big.Int).Mul(a.BigInt(), b.BigInt())
	exact.Mul(exact, new(big.Int).Mul(Scale, Scale))
	if new(big.Int).Mul(low, low).Cmp(exact) == 0 {
		return low, low
	}
	return low, new(big.Int).Add(low, big.NewInt(1))
}

// Part is the reserves that a number of shares stands for, rounded down.
func (p Pool) Part(shares sdkmath.Int) sdk.Coins {
	if !p.Shares.IsPositive() {
		return sdk.Coins{}
	}
	var out sdk.Coins
	for _, r := range p.Reserves {
		out = append(out, sdk.NewCoin(r.Denom, sdkmath.NewIntFromBigInt(mulDiv(r.Amount.BigInt(), shares.BigInt(), p.Shares.BigInt()))))
	}
	return sdk.NewCoins(out...)
}

// mulDiv is a*b/c rounded down, below zero as well.
func mulDiv(a, b, c *big.Int) *big.Int {
	v := new(big.Int).Mul(a, b)
	// Div is Euclidean, which is the floor for a positive divisor.
	return v.Div(v, c)
}

// mulDivUp is a*b/c rounded up.
func mulDivUp(a, b, c *big.Int) *big.Int {
	v := new(big.Int).Mul(a, b)
	v.Neg(v)
	return v.Neg(v.Div(v, c))
}

// Protect is the capital that a deposit of shares puts under protection. It
// is rounded up, in favour of the capital.
func (p Pool) Protect(shares sdkmath.Int) sdkmath.Int {
	_, high := p.invariant()
	return sdkmath.NewIntFromBigInt(mulDivUp(shares.BigInt(), high, p.Shares.BigInt()))
}

// Checkpoint adds the fee growth since the lot's last checkpoint. A loss can
// make it negative, and later fees then have to make up for it first.
func (l *Lot) Checkpoint(index sdkmath.Int) {
	growth := new(big.Int).Mul(l.Shares.BigInt(), index.Sub(l.FeeIndex).BigInt())
	growth.Add(growth, l.Fees.BigInt())
	// An absurd index must not make an exit fail, so the sum saturates.
	if growth.CmpAbs(maxFees) > 0 {
		growth.SetInt64(int64(growth.Sign())).Mul(growth, maxFees)
	}
	l.Fees, l.FeeIndex = sdkmath.NewIntFromBigInt(growth), index
}

// Collectable is how many whole shares of a checkpointed lot are fees. It is
// the smaller of what exceeds the protected capital and what the venue proves
// to be fees, both rounded down, so that a price move, a donation or a
// recovered loss is never taken for one.
func (l Lot) Collectable(p Pool) sdkmath.Int {
	if !l.Fees.IsPositive() || !l.Shares.IsPositive() {
		return sdkmath.ZeroInt()
	}
	low, high := p.invariant()
	if low.Sign() == 0 {
		return sdkmath.ZeroInt()
	}
	total := p.Shares.BigInt()
	growth := l.Shares.Sub(sdkmath.NewIntFromBigInt(mulDivUp(l.Protected.BigInt(), total, low)))
	proven := sdkmath.NewIntFromBigInt(mulDiv(l.Fees.BigInt(), total, high))
	return sdkmath.MaxInt(sdkmath.MinInt(growth, proven), sdkmath.ZeroInt())
}

// Collect takes shares out of the lot as fees. The capital stays protected.
func (l *Lot) Collect(p Pool, shares sdkmath.Int) {
	_, high := p.invariant()
	l.Fees = l.Fees.Sub(sdkmath.NewIntFromBigInt(mulDivUp(shares.BigInt(), high, p.Shares.BigInt())))
	l.Shares = l.Shares.Sub(shares)
}

// Exit takes shares out of the lot as capital, with their part of the
// protection and of the fees that nobody collected.
func (l *Lot) Exit(shares sdkmath.Int) {
	left, all := l.Shares.Sub(shares).BigInt(), l.Shares.BigInt()
	l.Protected = sdkmath.NewIntFromBigInt(mulDivUp(l.Protected.BigInt(), left, all))
	l.Fees = sdkmath.NewIntFromBigInt(mulDiv(l.Fees.BigInt(), left, all))
	l.Shares = l.Shares.Sub(shares)
}

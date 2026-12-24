package types

import (
	"math/big"

	sdkmath "cosmossdk.io/math"
)

func integer(v *big.Int) sdkmath.Int { return sdkmath.NewIntFromBigInt(v) }

// NewStream is a stream that pays nothing yet.
func NewStream() Stream {
	zero := sdkmath.ZeroInt()
	return Stream{Amount: zero, Cap: zero, Index: zero, Remainder: zero, Earned: zero}
}

// Accrue streams the rewards of some blocks to a stake that did not change in
// them, and returns what was earned. The division's remainder is carried, so
// that the result is the same however the blocks are cut into calls.
//
//	rate = min(amount, cap * staked) / epoch, per unit of stake
//
// Nothing is earned without a stake.
func (s *Stream) Accrue(staked sdkmath.Int, blocks, epoch uint64) sdkmath.Int {
	if blocks == 0 || !staked.IsPositive() || !s.Amount.IsPositive() || !s.Cap.IsPositive() {
		return sdkmath.ZeroInt()
	}
	total := new(big.Int).Mul(s.Amount.BigInt(), Scale.BigInt())
	if capped := new(big.Int).Mul(s.Cap.BigInt(), staked.BigInt()); capped.Cmp(total) < 0 {
		total = capped
	}
	total.Mul(total, new(big.Int).SetUint64(blocks)).Add(total, s.Remainder.BigInt())
	per := new(big.Int).Mul(staked.BigInt(), new(big.Int).SetUint64(epoch))
	step, remainder := total.QuoRem(total, per, new(big.Int))
	s.Index, s.Remainder = s.Index.Add(integer(step)), integer(remainder)
	earned := integer(step).Mul(staked)
	s.Earned = s.Earned.Add(earned)
	return earned
}

// Open starts an epoch's reward.
func (s *Stream) Open(amount, limit sdkmath.Int) {
	s.Amount, s.Cap, s.Remainder, s.Earned = amount, limit, sdkmath.ZeroInt(), sdkmath.ZeroInt()
}

// Close ends the running epoch and returns what nobody earned, scaled.
func (s *Stream) Close() sdkmath.Int {
	unearned := s.Amount.Mul(Scale).Sub(s.Earned)
	zero := sdkmath.ZeroInt()
	s.Open(zero, zero)
	return unearned
}

// Settle credits a stake with what its gauge earned since the last time.
func (c *Credit) Settle(staked, index sdkmath.Int) {
	c.Amount, c.Index = c.Amount.Add(staked.Mul(index.Sub(c.Index))), index
}

// Whole is how many whole units the credit is worth.
func (c Credit) Whole() sdkmath.Int { return c.Amount.Quo(Scale) }

// NewBudget is an empty budget.
func NewBudget(program, denom string) Budget {
	zero := sdkmath.ZeroInt()
	return Budget{Program: program, Denom: denom, Funded: zero, Withdrawn: zero, Paid: zero, Free: zero, Streaming: zero, Owed: zero, Dust: zero}
}

// Refund takes scaled amounts out of the stream. Whole units are free again.
func (b *Budget) Refund(unearned sdkmath.Int) sdkmath.Int {
	b.Streaming = b.Streaming.Sub(unearned)
	total := b.Dust.Add(unearned)
	whole := total.Quo(Scale)
	b.Free, b.Dust = b.Free.Add(whole), total.Sub(whole.Mul(Scale))
	return whole
}

// Held is what the module has to have for the budget.
func (b Budget) Held() sdkmath.Int { return b.Funded.Sub(b.Withdrawn).Sub(b.Paid) }

// Check compares the parts of a budget with its total.
func (b Budget) Check() error {
	scaled := b.Streaming.Add(b.Owed).Add(b.Dust)
	if !b.Free.Mul(Scale).Add(scaled).Equal(b.Held().Mul(Scale)) {
		return invalid("the %s budget of %s does not add up", b.Denom, b.Program)
	}
	return nil
}

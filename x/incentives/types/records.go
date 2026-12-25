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

func over(format string, args ...any) error {
	return errorsmod.Wrapf(pledgeway.ErrLimit, format, args...)
}

// ValidateAmount checks that an amount is positive and within bounds.
func ValidateAmount(amount sdkmath.Int) error {
	if amount.IsNil() || !amount.IsPositive() || amount.GT(MaxAmount) {
		return invalid("an amount must be positive and at most 2^128")
	}
	return nil
}

// ValidateCoins checks a sorted list of coins. It can be empty.
func ValidateCoins(coins sdk.Coins, max uint32) error {
	if len(coins) > int(max) {
		return over("name at most %d coins", max)
	}
	for _, c := range coins {
		if err := ValidateAmount(c.Amount); err != nil {
			return err
		}
	}
	if err := coins.Validate(); err != nil {
		return invalid("%v", err)
	}
	return nil
}

// Validate checks a program's fixed terms.
func (p Program) Validate(limits Params) error {
	if _, _, err := pledgeway.ParseRef(p.Id, MaxIDLength); err != nil {
		return err
	}
	for _, f := range []struct{ name, address string }{{"owner", p.Owner}, {"admin", p.Admin}, {"return_to", p.ReturnTo}} {
		if f.address == "" && f.name == "return_to" {
			continue
		}
		if _, err := pledgeway.Address(f.name, f.address); err != nil {
			return err
		}
	}
	if len(p.Denoms) == 0 || len(p.Denoms) > int(limits.MaxDenoms) {
		return over("a program has 1 to %d reward denoms", limits.MaxDenoms)
	}
	for i, d := range p.Denoms {
		if sdk.ValidateDenom(d) != nil || i > 0 && p.Denoms[i-1] >= d {
			return invalid("the reward denoms must be valid and in ascending order")
		}
	}
	if p.EpochBlocks == 0 || p.EpochBlocks > MaxBlocks || p.NoticeBlocks == 0 || p.NoticeBlocks > MaxBlocks {
		return invalid("epoch_blocks and notice_blocks must be 1 to %d", MaxBlocks)
	}
	if p.Epochs == 0 || p.Epochs > limits.MaxEpochs {
		return over("a program has 1 to %d epochs", limits.MaxEpochs)
	}
	if p.StartHeight <= 0 || p.StartHeight > 1<<62 {
		return invalid("start_height is out of range")
	}
	return nil
}

// Cutoff is the height at which the running epoch ends. There is none once the
// term is over.
func (p Program) Cutoff() (int64, bool) {
	if p.Epoch > p.Epochs || p.Retired {
		return 0, false
	}
	return p.StartHeight + int64(p.Epoch*p.EpochBlocks), true
}

// Backlog is how many cutoffs are due at a height.
func (p Program) Backlog(height int64) uint64 {
	cutoff, ok := p.Cutoff()
	if !ok || height < cutoff {
		return 0
	}
	return min(uint64(height-cutoff)/p.EpochBlocks+1, p.Epochs+1-p.Epoch)
}

// CutoffAfter is the first cutoff of the term that starts an epoch at or
// after a height.
func (p Program) CutoffAfter(height int64) (int64, bool) {
	cutoff := p.StartHeight
	if height > cutoff {
		cutoff += int64((uint64(height-cutoff) + p.EpochBlocks - 1) / p.EpochBlocks * p.EpochBlocks)
	}
	return cutoff, cutoff < p.StartHeight+int64(p.Epochs*p.EpochBlocks) && !p.Retired
}

// Validate checks a plan against the program and its gauges, which are in
// ascending order.
func (plan Plan) Validate(p Program, gauges []Gauge) error {
	if err := ValidateCoins(plan.Emissions, uint32(len(p.Denoms))); err != nil {
		return err
	}
	for _, c := range plan.Emissions {
		if !slices.Contains(p.Denoms, c.Denom) {
			return invalid("%s is not a reward of %s", c.Denom, p.Id)
		}
	}
	total := uint64(plan.IdleBps)
	var open []Gauge
	for _, g := range gauges {
		if !g.Retired {
			open = append(open, g)
		}
	}
	if len(plan.Weights) != len(open) {
		return invalid("a plan must name each of the %d open gauges", len(open))
	}
	for i, w := range plan.Weights {
		g := open[i]
		if w.Gauge != g.Id {
			return invalid("weight %d must be for gauge %d", i, g.Id)
		}
		if w.Bps < g.MinBps || w.Bps > g.MaxBps {
			return invalid("the weight of gauge %d must be %d to %d", g.Id, g.MinBps, g.MaxBps)
		}
		total += uint64(w.Bps)
		if err := w.validateCaps(p); err != nil {
			return err
		}
	}
	if total != BasisPoints {
		return invalid("the weights and idle_bps add up to %d, not %d", total, BasisPoints)
	}
	return nil
}

func (w Weight) validateCaps(p Program) error {
	if len(w.Caps) > len(p.Denoms) {
		return over("gauge %d has more caps than there are rewards", w.Gauge)
	}
	for i, c := range w.Caps {
		if !slices.Contains(p.Denoms, c.Denom) || slices.ContainsFunc(w.Caps[:i], func(o Cap) bool { return o.Denom == c.Denom }) {
			return invalid("the cap for %.80q is not for a reward, or is there twice", c.Denom)
		}
		if err := ValidateAmount(c.Amount); err != nil {
			return err
		}
	}
	return nil
}

// Cap returns the cap for a denom, or zero.
func (w Weight) Cap(denom string) sdkmath.Int {
	for _, c := range w.Caps {
		if c.Denom == denom {
			return c.Amount
		}
	}
	return sdkmath.ZeroInt()
}

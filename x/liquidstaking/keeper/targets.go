package keeper

import (
	"bytes"
	"context"
	"math/big"
	"sort"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidstaking/types"
)

// weighted is one eligible validator and its weight under the active policy.
type weighted struct {
	addr   sdk.ValAddress
	weight uint64
}

// slot is one validator's position against its target.
type slot struct {
	addr     sdk.ValAddress
	eligible bool
	weight   uint64
	current  math.Int
	target   math.Int
}

func (s slot) deficit() math.Int { return s.target.Sub(s.current) }
func (s slot) surplus() math.Int { return s.current.Sub(s.target) }

// canReceive reports whether x/staking would accept a delegation that the
// module is willing to make: the validator is bonded, unjailed and has a
// valid exchange rate.
func (k *Keeper) canReceive(ctx context.Context, addr sdk.ValAddress) bool {
	v, err := k.staking.GetValidator(ctx, addr)
	return err == nil && v.IsBonded() && !v.IsJailed() && !v.InvalidExRate()
}

// eligibleNow rechecks the table fixed at the epoch cutoff against current
// validator status. The check precedes every incoming delegation.
func (k *Keeper) eligibleNow(ctx context.Context, epoch types.EpochState) ([]weighted, error) {
	out := make([]weighted, 0, len(epoch.Eligible))
	for _, w := range epoch.Eligible {
		addr, err := sdk.ValAddressFromBech32(w.Validator)
		if err != nil {
			return nil, err
		}
		if w.Weight > 0 && k.canReceive(ctx, addr) {
			out = append(out, weighted{addr: addr, weight: w.Weight})
		}
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].addr, out[j].addr) < 0 })
	return out, nil
}

// buildSlots computes each eligible validator's target as its share of total
// by weight. Whole base units left by rounding go to the largest fractional
// remainder, then to the lower validator address. A position without a
// target appears with a zero target.
func buildSlots(total math.Int, eligible []weighted, b backing) []slot {
	slots := make([]slot, 0, len(eligible)+len(b.positions))
	index := make(map[string]int, len(eligible))
	sum := new(big.Int)
	for _, e := range eligible {
		sum.Add(sum, new(big.Int).SetUint64(e.weight))
	}
	type remainder struct {
		i   int
		rem *big.Int
	}
	rems := make([]remainder, 0, len(eligible))
	assigned := math.ZeroInt()
	for _, e := range eligible {
		target := math.ZeroInt()
		rem := new(big.Int)
		if sum.Sign() > 0 && total.IsPositive() {
			n := new(big.Int).Mul(total.BigInt(), new(big.Int).SetUint64(e.weight))
			q, r := new(big.Int).QuoRem(n, sum, new(big.Int))
			target, rem = math.NewIntFromBigInt(q), r
		}
		index[string(e.addr)] = len(slots)
		rems = append(rems, remainder{i: len(slots), rem: rem})
		slots = append(slots, slot{addr: e.addr, eligible: true, weight: e.weight, current: math.ZeroInt(), target: target})
		assigned = assigned.Add(target)
	}
	if total.IsPositive() && len(rems) > 0 {
		sort.SliceStable(rems, func(a, c int) bool {
			if cmp := rems[a].rem.Cmp(rems[c].rem); cmp != 0 {
				return cmp > 0
			}
			return bytes.Compare(slots[rems[a].i].addr, slots[rems[c].i].addr) < 0
		})
		left := total.Sub(assigned).Int64()
		for n := int64(0); n < left; n++ {
			i := rems[int(n)%len(rems)].i
			slots[i].target = slots[i].target.AddRaw(1)
		}
	}
	for _, p := range b.positions {
		if i, ok := index[string(p.addr)]; ok {
			slots[i].current = p.tokens
			continue
		}
		slots = append(slots, slot{addr: p.addr, current: p.tokens, target: math.ZeroInt()})
	}
	return slots
}

// allocation is an amount destined for one validator.
type allocation struct {
	addr   sdk.ValAddress
	amount math.Int
}

// byDeficit orders eligible slots by deficit, largest first, then address.
func byDeficit(slots []slot) []slot {
	out := make([]slot, 0, len(slots))
	for _, s := range slots {
		if s.eligible {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if cmp := out[i].deficit().BigInt().Cmp(out[j].deficit().BigInt()); cmp != 0 {
			return cmp > 0
		}
		return bytes.Compare(out[i].addr, out[j].addr) < 0
	})
	return out
}

// planDeposit sends the whole amount to the eligible validator with the
// largest deficit. When that validator's headroom is smaller it continues
// in deficit order across at most maxTargets validators, and it refuses the
// deposit when their combined headroom is insufficient.
//
// Headroom comes from the per-validator caps of the allocation policy. This
// revision of the module has no caps yet, so headroom is unlimited and one
// validator always takes the deposit.
func planDeposit(amount math.Int, slots []slot, maxTargets uint32, headroom func(slot) *math.Int) ([]allocation, error) {
	ordered := byDeficit(slots)
	if len(ordered) == 0 {
		return nil, types.ErrNoEligible
	}
	var plan []allocation
	left := amount
	for i, s := range ordered {
		if uint32(i) >= maxTargets || !left.IsPositive() {
			break
		}
		take := left
		if room := headroom(s); room != nil {
			take = math.MinInt(take, *room)
		}
		if !take.IsPositive() {
			continue
		}
		plan = append(plan, allocation{addr: s.addr, amount: take})
		left = left.Sub(take)
	}
	if left.IsPositive() {
		return nil, types.ErrHeadroom.Wrapf("%s of the amount has no validator within %d targets", left, maxTargets)
	}
	return plan, nil
}

// planCompound spreads a settlement's rewards over the largest deficits,
// giving each validator no more than its deficit. Anything left by rounding
// goes to the largest deficit.
func planCompound(amount math.Int, slots []slot) ([]allocation, error) {
	ordered := byDeficit(slots)
	if len(ordered) == 0 {
		return nil, types.ErrNoEligible
	}
	var plan []allocation
	left := amount
	for _, s := range ordered {
		if !left.IsPositive() {
			break
		}
		take := math.MinInt(left, s.deficit())
		if !take.IsPositive() {
			continue
		}
		plan = append(plan, allocation{addr: s.addr, amount: take})
		left = left.Sub(take)
	}
	if left.IsPositive() {
		if len(plan) == 0 {
			plan = append(plan, allocation{addr: ordered[0].addr, amount: left})
		} else {
			plan[0].amount = plan[0].amount.Add(left)
		}
	}
	return plan, nil
}

func unlimitedHeadroom(slot) *math.Int { return nil }

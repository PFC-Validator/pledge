package types

import (
	"bytes"
	"strconv"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
)

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{MaxIdLength: 64, MaxPageSize: 100, MaxReasonLength: 256, MaxNoticeBlocks: 432_000, MaxBlockGuards: 20}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 1_000, MaxReasonLength: 1_024, MaxNoticeBlocks: 5_000_000, MaxBlockGuards: 200}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint64
	}{
		{"max_id_length", uint64(p.MaxIdLength), uint64(c.MaxIdLength)},
		{"max_page_size", uint64(p.MaxPageSize), uint64(c.MaxPageSize)},
		{"max_reason_length", uint64(p.MaxReasonLength), uint64(c.MaxReasonLength)},
		{"max_notice_blocks", p.MaxNoticeBlocks, c.MaxNoticeBlocks},
		{"max_block_guards", uint64(p.MaxBlockGuards), uint64(c.MaxBlockGuards)},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be 1 to %d", l.name, l.max)
		}
	}
	return nil
}

// DefaultGenesis returns an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// ValidateSetup checks what is fixed when a pool is created.
func ValidateSetup(p Params, owner, authority string, denoms []string, notice uint64) error {
	for _, f := range []struct{ name, address string }{{"owner", owner}, {"guard_authority", authority}} {
		if _, err := pledgeway.Address(f.name, f.address); err != nil {
			return err
		}
	}
	if owner == authority {
		return invalid("the guard authority must be independent of the owner")
	}
	if len(denoms) != 2 || denoms[0] >= denoms[1] {
		return invalid("a pool has two different denoms in order")
	}
	for _, d := range denoms {
		if err := sdk.ValidateDenom(d); err != nil {
			return invalid("%v", err)
		}
	}
	if notice == 0 || notice > p.MaxNoticeBlocks {
		return invalid("notice_blocks must be 1 to %d", p.MaxNoticeBlocks)
	}
	return nil
}

func pair(what string, lists ...[]sdkmath.Int) error {
	for _, l := range lists {
		if len(l) != 2 {
			return invalid("%s needs one amount for each denom", what)
		}
		if err := amounts(what, l...); err != nil {
			return err
		}
	}
	return nil
}

func amounts(what string, list ...sdkmath.Int) error {
	for _, a := range list {
		if a.IsNil() || a.IsNegative() {
			return invalid("%s has a negative or missing amount", what)
		}
	}
	return nil
}

func (p Pool) validate() error {
	if _, _, err := pledgeway.ParseRef(p.Id, Ceilings().MaxIdLength); err != nil {
		return err
	}
	what := "pool " + p.Id
	if err := ValidateSetup(Ceilings(), p.Owner, p.GuardAuthority, p.Denoms, p.NoticeBlocks); err != nil {
		return err
	}
	if err := p.Guard.Validate(Ceilings()); err != nil {
		return err
	}
	if err := pair(what, p.Reserves, p.Fees, p.FeeIndex, p.Losses); err != nil {
		return err
	}
	if err := amounts(what, p.Shares, p.Center, p.AveragePrice, p.LastPrice, p.MinValue, p.AnchorPrice); err != nil {
		return err
	}
	if p.Guard.Version == 0 || p.Guard.Version > p.LastGuard || !p.Center.IsPositive() || p.Shares.GT(exact.MaxAmount()) {
		return invalid("%s has an impossible guard, center or supply", what)
	}
	if p.Shares.IsZero() && (p.Reserves[0].IsPositive() || p.Reserves[1].IsPositive()) {
		return invalid("%s has reserves that belong to nobody", what)
	}
	if p.Guard.Curve.Kind != CurveKind_CURVE_KIND_PCL && !p.Center.Equal(Unit) {
		return invalid("%s has a center that its curve does not use", what)
	}
	return nil
}

// Validate checks that the state agrees with itself.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	type sums struct {
		Pool
		shares   sdkmath.Int
		earned   [2]sdkmath.Int
		receipts uint64
		current  bool
	}
	zero := sdkmath.ZeroInt()
	pools := make(map[string]*sums, len(g.Pools))
	for _, p := range g.Pools {
		if err := p.validate(); err != nil {
			return err
		}
		if _, ok := pools[p.Id]; ok {
			return invalid("pool %s appears twice", p.Id)
		}
		pools[p.Id] = &sums{Pool: p, shares: zero, earned: [2]sdkmath.Int{zero, zero}}
	}
	versions := make(map[string]bool)
	for _, r := range g.Guards {
		p, ok := pools[r.Pool]
		key := r.Pool + " " + strconv.FormatUint(r.Guard.Version, 10)
		if !ok || r.Guard.Version == 0 || r.Guard.Version > p.LastGuard || versions[key] {
			return invalid("guard %s is unknown or appears twice", key)
		}
		if err := r.Guard.Validate(Ceilings()); err != nil {
			return err
		}
		versions[key] = true
		if r.Guard.Version == p.Guard.Version {
			a, err := r.Guard.Marshal()
			if err != nil {
				return err
			}
			b, err := p.Guard.Marshal()
			if err != nil {
				return err
			}
			p.current = bytes.Equal(a, b)
		}
	}
	pending := make(map[string]bool)
	for _, n := range g.PendingGuards {
		p, ok := pools[n.Pool]
		if !ok || pending[n.Pool] || n.Guard.Version != p.LastGuard || n.Guard.Version <= p.Guard.Version || len(n.Commitment) == 0 || n.Approved != (n.EffectiveHeight > 0) {
			return invalid("the pending guard of pool %s is impossible", n.Pool)
		}
		if err := n.Guard.Validate(Ceilings()); err != nil {
			return err
		}
		pending[n.Pool] = true
	}
	owners := make(map[string]bool, len(g.Shares))
	for _, s := range g.Shares {
		p, ok := pools[s.Pool]
		key := s.Pool + " " + s.Owner
		if !ok || owners[key] {
			return invalid("the shares %s are unknown or appear twice", key)
		}
		owners[key] = true
		if _, err := pledgeway.Address("owner", s.Owner); err != nil {
			return err
		}
		if err := pair("shares "+key, s.FeeIndex, s.Owed); err != nil {
			return err
		}
		if err := amounts("shares "+key, s.Shares); err != nil {
			return err
		}
		if s.Empty() || s.FeeIndex[0].GT(p.FeeIndex[0]) || s.FeeIndex[1].GT(p.FeeIndex[1]) {
			return invalid("the shares %s are empty or ahead of their pool", key)
		}
		p.shares = p.shares.Add(s.Shares)
		for i, e := range s.Earned(p.Pool) {
			p.earned[i] = p.earned[i].Add(e)
		}
	}
	for _, r := range g.Receipts {
		p, ok := pools[r.Pool]
		if !ok || r.Id != p.receipts+1 {
			return invalid("the receipts of pool %s are not complete and in order", r.Pool)
		}
		p.receipts++
	}
	for _, p := range g.Pools {
		s := pools[p.Id]
		if !s.shares.Equal(p.Shares) || s.earned[0].GT(p.Fees[0]) || s.earned[1].GT(p.Fees[1]) {
			return invalid("the shares of pool %s do not add up", p.Id)
		}
		if s.receipts != p.LastReceipt || !s.current {
			return invalid("the receipts or guards of pool %s are not complete", p.Id)
		}
	}
	return nil
}

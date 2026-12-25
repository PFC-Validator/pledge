package types

import (
	"slices"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis has no programs.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

type (
	pair    struct{ a, b string }
	gaugeID struct {
		program string
		id      uint64
	}
	positionID struct {
		gaugeID
		owner string
	}
)

// amounts refuses a missing, negative or oversized number.
func amounts(what string, list ...sdkmath.Int) error {
	for _, v := range list {
		if v.IsNil() || v.IsNegative() || v.BigInt().BitLen() > 240 {
			return invalid("%s has a missing, negative or oversized amount", what)
		}
	}
	return nil
}

// index lists records by key and refuses a repeated one.
func index[K comparable, V any](what string, list []V, key func(V) K) (map[K]V, error) {
	out := make(map[K]V, len(list))
	for _, v := range list {
		if _, ok := out[key(v)]; ok {
			return nil, invalid("%s %v appears twice", what, key(v))
		}
		out[key(v)] = v
	}
	return out, nil
}

// add adds to the entry of a key.
func add[K comparable](sums map[K]sdkmath.Int, key K, v sdkmath.Int) {
	if old, ok := sums[key]; ok {
		v = old.Add(v)
	}
	sums[key] = v
}

func equal[K comparable](sums map[K]sdkmath.Int, key K, v sdkmath.Int) bool {
	sum, ok := sums[key]
	return ok && sum.Equal(v) || !ok && v.IsZero()
}

// Validate checks every record and that the budgets agree with the stakes and
// streams. The keeper compares them with the money.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	programs, err := index("program", g.Programs, func(p Program) string { return p.Id })
	if err != nil {
		return err
	}
	streaming, owed := make(map[pair]sdkmath.Int), make(map[pair]sdkmath.Int)
	gauges, err := g.validateGauges(programs, streaming)
	if err != nil {
		return err
	}
	if err := g.validatePrograms(); err != nil {
		return err
	}
	if err := g.validatePositions(programs, gauges, owed); err != nil {
		return err
	}
	if err := g.validateBudgets(programs, streaming, owed); err != nil {
		return err
	}
	return g.validateReceipts(programs)
}

func (g GenesisState) validatePrograms() error {
	for _, p := range g.Programs {
		if err := p.Validate(Ceilings()); err != nil {
			return err
		}
		var gauges []Gauge
		for _, gauge := range g.Gauges {
			if gauge.Program == p.Id {
				gauges = append(gauges, gauge)
			}
		}
		for i, gauge := range gauges {
			if gauge.Id != uint64(i)+1 {
				return invalid("the gauges of %s are not numbered in order", p.Id)
			}
			if p.Retired && !gauge.Retired {
				return invalid("the retired program %s has open gauges", p.Id)
			}
		}
		if p.NextGauge != uint64(len(gauges))+1 || len(gauges) > int(Ceilings().MaxGauges) || p.Epoch > p.Epochs+1 {
			return invalid("program %s counts its gauges or epochs wrong", p.Id)
		}
		for _, plan := range []*Plan{p.Plan, p.NextPlan} {
			if plan == nil {
				continue
			}
			// A plan can be older than a gauge or than its retirement.
			var named []Gauge
			for _, w := range plan.Weights {
				if w.Gauge == 0 || w.Gauge > uint64(len(gauges)) {
					return invalid("a plan of %s names an unknown gauge", p.Id)
				}
				gauge := gauges[w.Gauge-1]
				gauge.Retired = false
				named = append(named, gauge)
			}
			if !slices.IsSortedFunc(named, func(a, b Gauge) int { return int(a.Id) - int(b.Id) }) || plan.EffectiveHeight <= 0 {
				return invalid("a plan of %s is out of order", p.Id)
			}
			if err := plan.Validate(p, named); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g GenesisState) validateGauges(programs map[string]Program, streaming map[pair]sdkmath.Int) (map[gaugeID]Gauge, error) {
	gauges, err := index("gauge", g.Gauges, func(x Gauge) gaugeID { return gaugeID{x.Program, x.Id} })
	if err != nil {
		return nil, err
	}
	for _, x := range g.Gauges {
		p, ok := programs[x.Program]
		if !ok || len(x.Streams) != len(p.Denoms) || x.Height < 0 || x.MinBps > x.MaxBps || x.MaxBps > BasisPoints {
			return nil, invalid("gauge %d does not fit a program", x.Id)
		}
		if err := amounts("a gauge of "+p.Id, x.Staked); err != nil {
			return nil, err
		}
		if x.Staked.GT(MaxStaked) {
			return nil, invalid("gauge %d of %s is over its limit", x.Id, p.Id)
		}
		if cutoff, ok := p.Cutoff(); ok && x.Height > cutoff {
			return nil, invalid("gauge %d of %s is ahead of its program", x.Id, p.Id)
		}
		for d, s := range x.Streams {
			if err := amounts("a stream of "+p.Id, s.Amount, s.Cap, s.Index, s.Remainder, s.Earned); err != nil {
				return nil, err
			}
			unearned := s.Amount.Mul(Scale).Sub(s.Earned)
			divisor := sdkmath.NewIntFromUint64(p.EpochBlocks).Mul(sdkmath.MaxInt(x.Staked, sdkmath.OneInt()))
			if s.Amount.GT(MaxAmount) || s.Cap.GT(MaxAmount) || unearned.IsNegative() || s.Remainder.GTE(divisor) || x.Retired && s.Amount.IsPositive() {
				return nil, invalid("a stream of gauge %d of %s does not add up", x.Id, p.Id)
			}
			add(streaming, pair{p.Id, p.Denoms[d]}, unearned)
		}
	}
	return gauges, nil
}

func (g GenesisState) validatePositions(programs map[string]Program, gauges map[gaugeID]Gauge, owed map[pair]sdkmath.Int) error {
	if _, err := index("position", g.Positions, func(p Position) positionID { return positionID{gaugeID{p.Program, p.Gauge}, p.Owner} }); err != nil {
		return err
	}
	staked := make(map[gaugeID]sdkmath.Int)
	for _, pos := range g.Positions {
		key := gaugeID{pos.Program, pos.Gauge}
		x, ok := gauges[key]
		if !ok || len(pos.Credits) != len(x.Streams) {
			return invalid("a position fits no gauge")
		}
		if _, err := pledgeway.Address("owner", pos.Owner); err != nil {
			return err
		}
		if err := amounts("a position", pos.Staked); err != nil {
			return err
		}
		if pos.Staked.GT(x.Staked) {
			return invalid("a position in gauge %d has more than the gauge", pos.Gauge)
		}
		add(staked, key, pos.Staked)
		for d, c := range pos.Credits {
			if err := amounts("a credit", c.Index, c.Amount); err != nil {
				return err
			}
			if c.Index.GT(x.Streams[d].Index) {
				return invalid("a position in gauge %d is ahead of it", pos.Gauge)
			}
			c.Settle(pos.Staked, x.Streams[d].Index)
			add(owed, pair{pos.Program, programs[pos.Program].Denoms[d]}, c.Amount)
		}
	}
	for key, x := range gauges {
		if !equal(staked, key, x.Staked) {
			return invalid("the positions in gauge %d of %s do not add up to it", x.Id, x.Program)
		}
	}
	return nil
}

func (g GenesisState) validateBudgets(programs map[string]Program, streaming, owed map[pair]sdkmath.Int) error {
	budgets, err := index("budget", g.Budgets, func(b Budget) pair { return pair{b.Program, b.Denom} })
	if err != nil {
		return err
	}
	if _, err := index("funding", g.Fundings, func(f Funding) pair { return pair{f.Program, f.Id} }); err != nil {
		return err
	}
	funded := make(map[pair]sdkmath.Int)
	for _, f := range g.Fundings {
		if _, ok := programs[f.Program]; !ok || f.Id == "" || len(f.Id) > MaxFundingID || len(f.Amount) == 0 {
			return invalid("a funding belongs to no program")
		}
		if _, err := pledgeway.Address("from", f.From); err != nil {
			return err
		}
		if err := ValidateCoins(f.Amount, Ceilings().MaxDenoms); err != nil {
			return err
		}
		for _, c := range f.Amount {
			add(funded, pair{f.Program, c.Denom}, c.Amount)
		}
	}
	for key, b := range budgets {
		if err := amounts("a budget of "+b.Program, b.Funded, b.Withdrawn, b.Paid, b.Free, b.Streaming, b.Owed, b.Dust); err != nil {
			return err
		}
		if err := b.Check(); err != nil {
			return err
		}
		if b.Dust.GTE(Scale) || !equal(streaming, key, b.Streaming) || !equal(owed, key, b.Owed) || !equal(funded, key, b.Funded) {
			return invalid("the %s budget of %s does not match its records", b.Denom, b.Program)
		}
	}
	for _, sums := range []map[pair]sdkmath.Int{streaming, owed, funded} {
		for key, v := range sums {
			if _, ok := budgets[key]; !ok && !v.IsZero() {
				return invalid("%s has no %s budget", key.a, key.b)
			}
		}
	}
	return nil
}

func (g GenesisState) validateReceipts(programs map[string]Program) error {
	if _, err := index("receipt", g.Receipts, func(r EpochReceipt) positionID { return positionID{gaugeID{r.Program, r.Epoch}, r.Denom} }); err != nil {
		return err
	}
	for _, r := range g.Receipts {
		p, ok := programs[r.Program]
		if !ok || r.Epoch == 0 || r.Epoch > min(p.Epoch, p.Epochs) || !slices.Contains(p.Denoms, r.Denom) {
			return invalid("a receipt fits no epoch")
		}
		if err := amounts("a receipt", r.Emission, r.Shortfall, r.Reserved, r.Refunded); err != nil {
			return err
		}
		if r.Reserved.Add(r.Shortfall).GT(r.Emission) {
			return invalid("epoch %d of %s set aside more than its plan", r.Epoch, r.Program)
		}
	}
	for _, p := range g.Programs {
		n := uint64(0)
		for _, r := range g.Receipts {
			if r.Program == p.Id {
				n++
			}
		}
		if n != min(p.Epoch, p.Epochs)*uint64(len(p.Denoms)) {
			return invalid("%s lacks the receipts of its epochs", p.Id)
		}
	}
	return nil
}

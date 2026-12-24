package types

import (
	"slices"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// DefaultGenesis has no schedule, so everything is free.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// Validate checks every record and what they say about each other. The keeper
// checks what needs the chain's height or its balances.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	revisions := map[uint64]bool{0: true}
	for i, s := range g.Schedules {
		if err := s.Validate(); err != nil {
			return err
		}
		before := Schedule{}
		if i > 0 {
			before = g.Schedules[i-1]
		}
		if s.Revision > g.LastRevision || s.Predecessor != before.Revision || s.EffectiveHeight <= before.EffectiveHeight {
			return invalid("schedule %d does not follow %d", s.Revision, before.Revision)
		}
		revisions[s.Revision] = true
	}
	if err := g.validateCharges(revisions); err != nil {
		return err
	}
	return g.validateAllocation()
}

func (g GenesisState) validateCharges(revisions map[uint64]bool) error {
	type key struct{ module, operation string }
	type total struct{ basis, fee sdkmath.Int }
	totals, seen, ended := map[key]total{}, map[[3]string]bool{}, map[key]bool{}
	for _, r := range g.Receipts {
		if err := r.validate(); err != nil {
			return err
		}
		if !revisions[r.Revision] {
			return invalid("the receipt of %s has an unknown revision", r.Operation)
		}
		id := [3]string{r.Module, r.Operation, r.Fill}
		if seen[id] {
			return invalid("the receipt of %s is repeated", r.Operation)
		}
		seen[id] = true
		k := key{r.Module, r.Operation}
		t, ok := totals[k]
		if !ok {
			t = total{sdkmath.ZeroInt(), sdkmath.ZeroInt()}
		}
		totals[k] = total{t.basis.Add(r.Basis.Amount), t.fee.Add(r.Fee.Amount)}
	}
	for _, s := range g.Series {
		k := key{s.Module, s.Operation}
		t, ok := totals[k]
		if !ok || ended[k] || s.Basis.Amount.IsNil() || s.Fee.Amount.IsNil() || !t.basis.Equal(s.Basis.Amount) || !t.fee.Equal(s.Fee.Amount) {
			return invalid("the total of operation %s is not that of its receipts", s.Operation)
		}
		if s.Terms != nil {
			if err := s.Terms.Validate(); err != nil {
				return err
			}
		}
		if !revisions[s.Revision] || s.Terms != nil && s.Terms.Revision != s.Revision {
			return invalid("operation %s has an unknown revision", s.Operation)
		}
		ended[k] = true
	}
	for _, r := range g.Reservations {
		c := r.Charge
		if err := c.Validate(); err != nil {
			return err
		}
		k := key{c.Module, c.Operation}
		if _, charged := totals[k]; charged || ended[k] {
			return invalid("operation %s is reserved and charged, or repeated", c.Operation)
		}
		ended[k] = true
		if !revisions[r.Revision] || r.Height < 0 {
			return invalid("the reservation of %s has an unknown revision or a negative height", c.Operation)
		}
		if err := r.Rule.Validate(); err != nil {
			return err
		}
		feeDenom := c.Basis.Denom
		if r.Rule.Formula != Formula_FORMULA_ZERO {
			if c.Terms == nil {
				return invalid("the reservation of %s has a price and no terms", c.Operation)
			}
			feeDenom = c.Terms.MaxFee.Denom
		}
		due, err := r.Rule.Due(c.Basis, feeDenom)
		if err != nil {
			return err
		}
		if r.Held.Amount.IsNil() || r.Held.Denom != due.Denom || !r.Held.Amount.Equal(due.Amount) {
			return invalid("the reservation of %s does not hold its fee", c.Operation)
		}
	}
	return nil
}

func (r Receipt) validate() error {
	c := Charge{Module: r.Module, Action: r.Action, Instance: r.Instance, Operation: r.Operation, Fill: r.Fill, Payer: r.Payer,
		Basis: r.Basis, Protected: sdkmath.ZeroInt()}
	if err := c.Validate(); err != nil {
		return err
	}
	if err := CheckAmount("fee", r.Fee.Amount); err != nil {
		return err
	}
	if err := CheckAmount("refunded", r.Refunded); err != nil {
		return err
	}
	if r.Outcome != Outcome_OUTCOME_COLLECTED && (r.Outcome != Outcome_OUTCOME_RELEASED || !r.Fee.Amount.IsZero()) || r.Height < 0 || len(r.Digest) != 32 {
		return invalid("the receipt of %s has a wrong outcome, height or digest", r.Operation)
	}
	sum := sdkmath.ZeroInt()
	for _, credit := range r.Credits {
		if err := CheckAmount("credit", credit.Amount); err != nil {
			return err
		}
		sum = sum.Add(credit.Amount)
	}
	if !sum.Equal(r.Fee.Amount) {
		return invalid("the credits of %s do not add up to its fee", r.Operation)
	}
	return nil
}

func (g GenesisState) validateAllocation() error {
	a := g.Allocation
	if a.Calendar == nil {
		if len(a.Policies)+len(a.Closes)+len(a.Awards)+len(g.Credits)+len(g.Releases) > 0 {
			return invalid("an allocation needs a calendar")
		}
	} else if err := a.Calendar.Validate(); err != nil {
		return err
	} else if len(a.Policies) == 0 || a.Policies[0].FirstPeriod != 0 {
		return invalid("a calendar needs a policy for period 0")
	}
	for i, p := range a.Policies {
		if err := p.Validate(); err != nil {
			return err
		}
		if p.Revision > a.LastRevision || i == 0 && p.Predecessor != 0 ||
			i > 0 && (p.Predecessor != a.Policies[i-1].Revision || p.FirstPeriod <= a.Policies[i-1].FirstPeriod) {
			return invalid("policy %d is out of order", p.Revision)
		}
	}
	for i, p := range a.Pauses {
		if p.Height < 0 || i > 0 && p.Height <= a.Pauses[i-1].Height {
			return invalid("the pauses are out of order")
		}
	}
	type awardID struct {
		period uint64
		denom  string
		leg    Leg
	}
	awards := map[awardID]sdkmath.Int{}
	for i, c := range a.Closes {
		if c.Period != uint64(i) || i > 0 && c.PreviousId != a.Closes[i-1].Id || i == 0 && c.PreviousId != "" {
			return invalid("the closes do not follow each other at period %d", c.Period)
		}
		if !slices.ContainsFunc(a.Policies, func(p AllocationPolicy) bool { return p.Revision == c.PolicyRevision }) {
			return invalid("the close of period %d has an unknown policy", c.Period)
		}
		for _, e := range c.Entries {
			if err := e.validate(); err != nil {
				return err
			}
			for _, leg := range AwardLegs {
				if v := e.Amount(leg); v.IsPositive() {
					awards[awardID{c.Period, e.Statement.Denom, leg}] = v
				}
			}
		}
	}
	for _, w := range a.Awards {
		id := awardID{w.Period, w.Denom, w.Leg}
		sealed, ok := awards[id]
		if !ok || w.Amount.IsNil() || w.Released.IsNil() || !sealed.Equal(w.Amount) || w.Released.IsNegative() || w.Released.GT(w.Amount) {
			return invalid("the award of period %d in %s is not that of its close", w.Period, w.Denom)
		}
		delete(awards, id)
	}
	if len(awards) > 0 {
		return invalid("%d awards are missing", len(awards))
	}
	for _, sums := range [][]PeriodAmount{g.Credits, g.Releases} {
		for _, s := range sums {
			if err := sdk.ValidateDenom(s.Denom); err != nil {
				return invalid("a period's sum: %v", err)
			}
			if s.Period < uint64(len(a.Closes)) || s.Amount.IsNil() || !s.Amount.IsPositive() {
				return invalid("the sum of %s in period %d is not positive, or the period is closed", s.Denom, s.Period)
			}
		}
	}
	return nil
}

func (e CloseEntry) validate() error {
	if err := e.Statement.Validate(); err != nil {
		return err
	}
	for _, v := range []sdkmath.Int{e.Fees, e.Releases, e.OpenAwards, e.Free, e.Budget, e.Burn, e.Pol, e.Btc, e.Usd} {
		if v.IsNil() || v.IsNegative() || v.GT(maxNet) {
			return invalid("a close of %s has an amount out of range", e.Statement.Denom)
		}
	}
	if e.Net.IsNil() || e.Carry.IsNil() || !e.Net.Equal(e.Budget.Add(e.Carry)) || !e.Burn.Add(e.Pol).Add(e.Btc).Add(e.Usd).Equal(e.Budget) {
		return invalid("a close of %s does not add up", e.Statement.Denom)
	}
	return nil
}

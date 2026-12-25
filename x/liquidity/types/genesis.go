package types

import (
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis has no mandates.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// Validate checks every record. The keeper compares them with the book.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	epochs := make(map[string]uint64)
	for _, m := range g.Mandates {
		if _, ok := epochs[m.Id]; ok {
			return invalid("mandate %s appears twice", m.Id)
		}
		if err := m.validate(); err != nil {
			return err
		}
		epochs[m.Id] = m.Epoch.Number
	}
	type key struct {
		mandate string
		epoch   uint64
	}
	seen := make(map[key]bool)
	for _, r := range g.Receipts {
		last, ok := epochs[r.Mandate]
		id := key{r.Mandate, r.Epoch.Number}
		if !ok || seen[id] || r.Epoch.Number == 0 || r.Epoch.Number > last || r.Epoch.Phase != Phase_PHASE_CLOSED {
			return invalid("receipt %d of %s fits no epoch", r.Epoch.Number, r.Mandate)
		}
		seen[id] = true
		if err := r.Epoch.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (m Mandate) validate() error {
	if err := lptypes.ValidateID(m.Id); err != nil {
		return err
	}
	if _, err := pledgeway.Address("owner", m.Owner); err != nil {
		return err
	}
	if err := blocks("delay_blocks", m.DelayBlocks); err != nil {
		return err
	}
	if err := m.Config.Validate(Ceilings()); err != nil {
		return err
	}
	if m.Pending != nil {
		if err := m.Pending.Config.Validate(Ceilings()); err != nil {
			return err
		}
	}
	for _, p := range []*Plan{m.Plan, m.NextPlan} {
		if p == nil {
			continue
		}
		if err := p.Validate(m.Config); err != nil {
			return err
		}
		if p.Id == 0 || p.Id >= m.NextPlanId || p.ExpiresHeight <= p.EffectiveHeight {
			return invalid("a plan of %s does not fit it", m.Id)
		}
		if _, err := pledgeway.Address("strategist", p.Strategist); err != nil {
			return err
		}
	}
	if m.Plan != nil && !m.Plan.Usable() {
		return invalid("the plan of %s was never approved", m.Id)
	}
	if m.NextPlanId == 0 || m.NextEpochHeight < 0 || int(m.Epoch.Cursor) > len(m.Config.Positions) {
		return invalid("mandate %s counts wrong", m.Id)
	}
	if m.Closing != nil {
		for _, coins := range []sdk.Coins{m.Closing.Holdings, m.Closing.Funded, m.Closing.Returned} {
			if err := coins.Validate(); err != nil {
				return invalid("the closing of %s: %v", m.Id, err)
			}
		}
	}
	return m.Epoch.validate()
}

func (e Epoch) validate() error {
	if e.Phase < Phase_PHASE_CLOSED || e.Phase > Phase_PHASE_INCREASE {
		return invalid("epoch %d has no known phase", e.Number)
	}
	for _, v := range []sdkmath.Int{e.Value, e.Held, e.Turnover, e.Cost, e.Base} {
		if v.IsNil() || v.Abs().GT(MaxValue) {
			return invalid("epoch %d has a missing or oversized amount", e.Number)
		}
	}
	if err := sdk.Coins(e.Moved).Validate(); err != nil {
		return invalid("epoch %d: %v", e.Number, err)
	}
	return nil
}

// NewEpoch has not done anything yet.
func NewEpoch(number uint64) Epoch {
	zero := sdkmath.ZeroInt()
	return Epoch{Number: number, Phase: Phase_PHASE_CLOSED, Value: zero, Held: zero, Turnover: zero, Cost: zero, Base: zero}
}

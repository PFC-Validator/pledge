package types

import (
	"bytes"
	"strconv"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{MaxIdLength: 64, MaxPageSize: 100, MaxReferenceLength: 256, MaxNoticeBlocks: 432_000, MaxBlockLiquidations: 100, MaxBlockMarkets: 50}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 1_000, MaxReferenceLength: 1_024, MaxNoticeBlocks: 5_000_000, MaxBlockLiquidations: 10_000, MaxBlockMarkets: 1_000}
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
		{"max_reference_length", uint64(p.MaxReferenceLength), uint64(c.MaxReferenceLength)},
		{"max_notice_blocks", p.MaxNoticeBlocks, c.MaxNoticeBlocks},
		{"max_block_liquidations", uint64(p.MaxBlockLiquidations), uint64(c.MaxBlockLiquidations)},
		{"max_block_markets", uint64(p.MaxBlockMarkets), uint64(c.MaxBlockMarkets)},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be 1 to %d", l.name, l.max)
		}
	}
	return nil
}

// DefaultGenesis returns an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

func amounts(what string, list ...sdkmath.Int) error {
	for _, a := range list {
		if a.IsNil() || a.IsNegative() {
			return invalid("%s has a negative or missing amount", what)
		}
	}
	return nil
}

func (m Market) validate() error {
	what := "market " + m.Id
	if _, _, err := pledgeway.ParseRef(m.Id, Ceilings().MaxIdLength); err != nil {
		return err
	}
	if _, err := pledgeway.Address("owner", m.Owner); err != nil {
		return err
	}
	if err := m.Terms.Validate(Ceilings(), m.Owner); err != nil {
		return err
	}
	if err := m.Config.Validate(Ceilings()); err != nil {
		return err
	}
	if err := amounts(what, m.Cash, m.Debt, m.Collateral, m.Credits, m.Reserve, m.Supplied, m.Deficit, m.Inventory, m.InventoryValue,
		m.Impaired, m.UnitNum, m.UnitDen, m.ReserveDrawn, m.DeficitTotal); err != nil {
		return err
	}
	if !m.Supplied.Equal(m.Cash.Add(m.Debt).Add(m.Deficit).Add(m.InventoryValue)) {
		return invalid("%s owes its lender %s and has other parts", what, m.Supplied)
	}
	if m.Deficit.GT(m.DeficitTotal) || !m.UnitNum.IsPositive() || !m.UnitDen.IsPositive() || m.UnitNum.GT(MaxUnits) || m.UnitDen.GT(MaxUnits) {
		return invalid("%s has impossible units or losses", what)
	}
	if m.Config.Version == 0 || m.Config.Version > m.LastConfig || m.PriceAfterUnixTime < 0 || m.PriceAfterUnixTime > MaxTime || m.LiquidationHeight < 0 {
		return invalid("%s has an impossible version or time", what)
	}
	switch m.Lifecycle {
	case Lifecycle_LIFECYCLE_ACTIVE, Lifecycle_LIFECYCLE_SETTLEMENT_ONLY:
		if m.FinalPrice != nil || m.SettledUnixTime != 0 || m.Inventory.IsPositive() || m.InventoryValue.IsPositive() {
			return invalid("%s has a settlement and is not settled", what)
		}
	case Lifecycle_LIFECYCLE_SETTLED:
		if m.FinalPrice == nil || m.SettledUnixTime <= 0 {
			return invalid("%s is settled without a final price", what)
		}
		return m.FinalPrice.Validate()
	default:
		return invalid("%s has unknown lifecycle %s", what, m.Lifecycle)
	}
	return nil
}

// Validate checks that the state agrees with itself.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	type sums struct {
		Market
		debt, collateral, credits, impaired, drawn, deficits sdkmath.Int
		liquidations, events                                 uint64
		open                                                 bool
	}
	zero := sdkmath.ZeroInt()
	markets := make(map[string]*sums, len(g.Markets))
	for _, m := range g.Markets {
		if err := m.validate(); err != nil {
			return err
		}
		if _, ok := markets[m.Id]; ok {
			return invalid("market %s appears twice", m.Id)
		}
		markets[m.Id] = &sums{Market: m, debt: zero, collateral: zero, credits: zero, impaired: zero, drawn: zero, deficits: zero}
	}
	current := make(map[string]bool)
	versions := make(map[string]bool)
	for _, c := range g.Configs {
		m, ok := markets[c.Market]
		key := c.Market + " " + strconv.FormatUint(c.Config.Version, 10)
		if !ok || c.Config.Version == 0 || c.Config.Version > m.LastConfig || versions[key] {
			return invalid("config %s is unknown or appears twice", key)
		}
		if err := c.Config.Validate(Ceilings()); err != nil {
			return err
		}
		versions[key] = true
		if c.Config.Version == m.Config.Version {
			a, err := c.Config.Marshal()
			if err != nil {
				return err
			}
			b, err := m.Config.Marshal()
			if err != nil {
				return err
			}
			current[c.Market] = bytes.Equal(a, b)
		}
	}
	pending := make(map[string]bool)
	for _, p := range g.PendingConfigs {
		m, ok := markets[p.Market]
		if !ok || pending[p.Market] || p.Config.Version != m.LastConfig || p.Config.Version <= m.Config.Version || len(p.Commitment) == 0 || p.Approved != (p.EffectiveHeight > 0) {
			return invalid("the pending config of market %s is impossible", p.Market)
		}
		if err := p.Config.Validate(Ceilings()); err != nil {
			return err
		}
		pending[p.Market] = true
	}
	positions := make(map[string]bool, len(g.Positions))
	for _, p := range g.Positions {
		m, ok := markets[p.Market]
		key := p.Market + " " + p.Borrower
		if !ok || positions[key] {
			return invalid("position %s is unknown or appears twice", key)
		}
		positions[key] = true
		if _, err := pledgeway.Address("borrower", p.Borrower); err != nil {
			return err
		}
		if err := amounts("position "+key, p.Collateral, p.Debt, p.Credit, p.Impaired, p.BlockRepaid); err != nil {
			return err
		}
		// A debt without collateral is a loss, and a loss is recorded as one.
		if p.Empty() || p.Debt.IsPositive() && p.Collateral.IsZero() || p.Impaired.GT(p.Debt) || p.LiquidatedHeight < 0 {
			return invalid("position %s is empty or has an unrecorded loss", key)
		}
		m.debt, m.collateral = m.debt.Add(p.Debt), m.collateral.Add(p.Collateral)
		m.credits, m.impaired = m.credits.Add(p.Credit), m.impaired.Add(p.Impaired)
	}
	for _, l := range g.Liquidations {
		m, ok := markets[l.Market]
		if !ok || l.Id != m.liquidations+1 {
			return invalid("the liquidations of market %s are not complete and in order", l.Market)
		}
		m.liquidations++
		if err := amounts("a liquidation of market "+l.Market, l.DebtBefore, l.CollateralBefore, l.Seized, l.Proceeds, l.LiquidatorFee,
			l.ReserveFee, l.Repaid, l.Surplus, l.Shortfall, l.ReserveDraw, l.Deficit); err != nil {
			return err
		}
		if !l.Shortfall.Equal(l.ReserveDraw.Add(l.Deficit)) || l.Repaid.Add(l.Shortfall).GT(l.DebtBefore) || l.Seized.GT(l.CollateralBefore) ||
			!l.Settlement && !l.Proceeds.Equal(l.LiquidatorFee.Add(l.ReserveFee).Add(l.Repaid).Add(l.Surplus)) {
			return invalid("liquidation %d of market %s does not add up", l.Id, l.Market)
		}
		m.drawn, m.deficits = m.drawn.Add(l.ReserveDraw), m.deficits.Add(l.Deficit)
	}
	for _, e := range g.Events {
		m, ok := markets[e.Market]
		if !ok || e.Id != m.events+1 || e.Open() && m.open || e.State < EventState_EVENT_STATE_PROPOSED || e.State > EventState_EVENT_STATE_CANCELLED {
			return invalid("the events of market %s are not complete and in order", e.Market)
		}
		if err := e.Validate(Ceilings()); err != nil {
			return err
		}
		if err := amounts("an event of market "+e.Market, e.PriorNum, e.PriorDen); err != nil {
			return err
		}
		m.events, m.open = m.events+1, m.open || e.Open()
	}
	for _, m := range g.Markets {
		s := markets[m.Id]
		if !s.debt.Equal(m.Debt) || !s.collateral.Equal(m.Collateral) || !s.credits.Equal(m.Credits) || !s.impaired.Equal(m.Impaired) {
			return invalid("the positions of market %s do not add up", m.Id)
		}
		if s.liquidations != m.LastLiquidation || s.events != m.LastEvent || !s.drawn.Equal(m.ReserveDrawn) || !s.deficits.Equal(m.DeficitTotal) {
			return invalid("the losses or events of market %s do not add up", m.Id)
		}
		if !current[m.Id] {
			return invalid("the config of market %s is not among its versions", m.Id)
		}
	}
	return nil
}

// Validate checks what an event's proposer chose.
func (e MarketEvent) Validate(p Params) error {
	switch e.Kind {
	case EventKind_EVENT_KIND_ADJUST:
		if e.Num == 0 || e.Den == 0 || e.Num > MaxFactor || e.Den > MaxFactor || e.Num == e.Den {
			return invalid("num and den must be different and 1 to %d", MaxFactor)
		}
	case EventKind_EVENT_KIND_DELIST:
		if e.Num != 0 || e.Den != 0 {
			return invalid("a delisting has no num and den")
		}
	default:
		return invalid("unknown event kind %s", e.Kind)
	}
	if e.EffectiveUnixTime <= 0 || e.EffectiveUnixTime > MaxTime {
		return invalid("an event needs a time")
	}
	if e.Reference == "" || len(e.Reference) > int(p.MaxReferenceLength) {
		return invalid("reference must be 1 to %d bytes", p.MaxReferenceLength)
	}
	return nil
}

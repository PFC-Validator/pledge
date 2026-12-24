package types

import (
	"bytes"
	"strconv"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{MaxIdLength: 64, MaxPageSize: 100, MaxNoticeBlocks: 432_000, MaxFills: 50, MaxBlockLiquidations: 100, MaxBlockMarkets: 50, MaxBlockCloses: 200, MaxPositionLiquidations: 10}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 1_000, MaxNoticeBlocks: 5_000_000, MaxFills: 1_000, MaxBlockLiquidations: 10_000, MaxBlockMarkets: 1_000, MaxBlockCloses: 10_000, MaxPositionLiquidations: 1_000}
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
		{"max_notice_blocks", p.MaxNoticeBlocks, c.MaxNoticeBlocks},
		{"max_fills", uint64(p.MaxFills), uint64(c.MaxFills)},
		{"max_block_liquidations", uint64(p.MaxBlockLiquidations), uint64(c.MaxBlockLiquidations)},
		{"max_block_markets", uint64(p.MaxBlockMarkets), uint64(c.MaxBlockMarkets)},
		{"max_block_closes", uint64(p.MaxBlockCloses), uint64(c.MaxBlockCloses)},
		{"max_position_liquidations", uint64(p.MaxPositionLiquidations), uint64(c.MaxPositionLiquidations)},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be 1 to %d", l.name, l.max)
		}
	}
	// Otherwise one position could use up what its market has.
	if p.MaxPositionLiquidations > p.MaxBlockLiquidations/2 {
		return invalid("max_position_liquidations must be at most half of max_block_liquidations")
	}
	return nil
}

// DefaultGenesis returns an empty module, in which no market exists.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

func amounts(what string, list ...sdkmath.Int) error {
	for _, a := range list {
		if a.IsNil() || a.IsNegative() {
			return invalid("%s has a negative or missing amount", what)
		}
	}
	return nil
}

func signed(what string, list ...sdkmath.Int) error {
	for _, a := range list {
		if a.IsNil() {
			return invalid("%s has a missing number", what)
		}
	}
	return nil
}

func (m Market) validate() error {
	what := "market " + m.Id
	if _, _, err := pledgeway.ParseRef(m.Id, Ceilings().MaxIdLength); err != nil {
		return err
	}
	if err := sdk.ValidateDenom(Contract(m.Id)); err != nil {
		return invalid("%v", err)
	}
	if _, err := pledgeway.Address("owner", m.Owner); err != nil {
		return err
	}
	if err := m.Terms.Validate(Ceilings(), m.Owner); err != nil {
		return err
	}
	if err := m.Config.Validate(); err != nil {
		return err
	}
	if err := amounts(what, m.Margin, m.Claims, m.Pool, m.Insurance, m.Deficit, m.Haircut, m.Dust, m.InsuranceDrawn, m.SettledPool, m.SettledClaims, m.WindowValue); err != nil {
		return err
	}
	if err := signed(what, m.FundingIndex, m.FundingCarry, m.WindowPremium, m.WindowDistance, m.Basis); err != nil {
		return err
	}
	if m.LongLots > MaxLots || m.ShortLots > MaxLots || m.LastPrice > MaxPrice || m.BasisLots > MaxLots || m.WindowLots > MaxLots ||
		m.WindowPremium.Abs().GT(m.WindowValue) || m.FundingCarry.Abs().GTE(carryScale) {
		return invalid("%s has an impossible size or price", what)
	}
	for _, t := range []int64{m.EpochUnixTime, m.PremiumUnixTime, m.EndedUnixTime} {
		if t < 0 || t > MaxTime {
			return invalid("%s has an impossible time", what)
		}
	}
	if m.Config.Version == 0 || m.Config.Version > m.LastConfig {
		return invalid("%s has an impossible version", what)
	}
	ended := m.Lifecycle >= Lifecycle_LIFECYCLE_SETTLEMENT_ONLY
	final := m.Lifecycle >= Lifecycle_LIFECYCLE_FINALIZING
	switch {
	case m.Lifecycle < Lifecycle_LIFECYCLE_INACTIVE || m.Lifecycle > Lifecycle_LIFECYCLE_SETTLED:
		return invalid("%s has unknown lifecycle %s", what, m.Lifecycle)
	case m.Lifecycle == Lifecycle_LIFECYCLE_INACTIVE && (m.Margin.IsPositive() || m.LongLots > 0 || m.ShortLots > 0 || m.EpochUnixTime != 0):
		return invalid("%s was never active and has positions", what)
	case m.Lifecycle != Lifecycle_LIFECYCLE_INACTIVE && m.EpochUnixTime == 0:
		return invalid("%s has no funding window", what)
	case m.Lifecycle == Lifecycle_LIFECYCLE_ACTIVE && m.WindowLots < m.LongLots:
		return invalid("%s has more open lots than its funding window", what)
	case ended != (m.EndedUnixTime > 0) || ended != (m.Reason != "") || !ended && m.Deficit.IsPositive():
		return invalid("%s must have ended if it has a deficit, and then have a reason and a time", what)
	case final != (m.FinalPrice != nil) || final && (m.FinalPrice.Price == 0 || m.FinalPrice.Price > MaxPrice):
		return invalid("%s must have a final price once it is settled, and only then", what)
	case m.Lifecycle != Lifecycle_LIFECYCLE_FINALIZING && m.LongLots != m.ShortLots:
		return invalid("%s has %d long lots and %d short ones", what, m.LongLots, m.ShortLots)
	case m.Lifecycle == Lifecycle_LIFECYCLE_SETTLED:
		if m.LongLots != 0 || m.SettledPool.GT(m.SettledClaims) || m.Claims.GT(m.SettledClaims) || m.Pool.GT(m.SettledPool) {
			return invalid("%s has an impossible settlement", what)
		}
	case !m.Haircut.IsZero() || !m.Dust.IsZero() || !m.SettledPool.IsZero() || !m.SettledClaims.IsZero():
		return invalid("%s has a settlement and is not settled", what)
	}
	return nil
}

// tally adds up what the records of one market say.
type tally struct {
	Market
	margin, claims, cost, drawn, deficit sdkmath.Int
	long, short                          uint64
	epochs, liquidations                 uint64
	funding                              sdkmath.Int
	current                              bool
}

// check compares a market with its records. The last comparison is the one
// that matters: what the pool still has to pay is exactly what the winners have
// not received and the losers have not paid.
func (t *tally) check() error {
	m, owed := t.Market, t.Claims.Add(t.Haircut).Sub(t.cost)
	if m.Lifecycle == Lifecycle_LIFECYCLE_FINALIZING {
		// Some positions are closed at the final price and others are not yet.
		owed = owed.Add(m.Terms.Value(1, m.FinalPrice.Price).MulRaw(int64(m.LongLots) - int64(m.ShortLots)))
	}
	switch {
	case !t.margin.Equal(m.Margin) || !t.claims.Equal(m.Claims) || t.long != m.LongLots || t.short != m.ShortLots:
		return invalid("the positions of market %s do not add up", m.Id)
	case t.liquidations != m.LastLiquidation || t.epochs != m.Epoch || !t.funding.Equal(m.FundingIndex):
		return invalid("the liquidations or funding windows of market %s are not complete", m.Id)
	case !t.current:
		return invalid("the config of market %s is not among its versions", m.Id)
	case t.drawn.GT(m.InsuranceDrawn) || !t.deficit.Sub(m.InsuranceDrawn.Sub(t.drawn)).Equal(m.Deficit):
		return invalid("the losses of market %s do not add up", m.Id)
	case !m.Pool.Add(m.Deficit).Add(m.Dust).Equal(owed):
		return invalid("the pool of market %s does not match its results", m.Id)
	}
	return nil
}

// Validate checks that the state agrees with itself.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	zero := sdkmath.ZeroInt()
	markets := make(map[string]*tally, len(g.Markets))
	for _, m := range g.Markets {
		if err := m.validate(); err != nil {
			return err
		}
		if _, ok := markets[m.Id]; ok {
			return invalid("market %s appears twice", m.Id)
		}
		markets[m.Id] = &tally{Market: m, margin: zero, claims: zero, cost: zero, drawn: zero, deficit: zero, funding: zero}
	}
	if err := g.validateConfigs(markets); err != nil {
		return err
	}
	positions := make(map[string]bool, len(g.Positions))
	for _, p := range g.Positions {
		t, ok := markets[p.Market]
		key := p.Market + " " + p.Trader
		if !ok || positions[key] {
			return invalid("position %s is unknown or appears twice", key)
		}
		positions[key] = true
		if err := p.validate(); err != nil {
			return err
		}
		t.margin, t.claims = t.margin.Add(p.Margin), t.claims.Add(p.Claim)
		t.cost = t.cost.Add(p.Cost).Add(p.OutstandingFunding(t.Market))
		if p.Lots > 0 {
			t.long += p.AbsLots()
		} else {
			t.short += p.AbsLots()
		}
	}
	if err := g.validateOrders(markets); err != nil {
		return err
	}
	for _, e := range g.Epochs {
		t, ok := markets[e.Market]
		if !ok || e.First != t.epochs+1 || e.Last < e.First || e.Payment.IsNil() || e.Premium.IsNil() || e.FundingIndex.IsNil() || e.Reason != "" && !e.Payment.IsZero() {
			return invalid("the funding windows of market %s are not complete and in order", e.Market)
		}
		t.epochs, t.funding = e.Last, t.funding.Add(e.Payment)
		if !t.funding.Equal(e.FundingIndex) {
			return invalid("the funding of market %s does not add up in window %d", e.Market, e.Last)
		}
	}
	marks := make(map[string]bool, len(g.CancelMarks))
	for _, c := range g.CancelMarks {
		if err := intents.ValidateIntentID(c.OrderId); err != nil {
			return err
		}
		if _, err := pledgeway.Address("trader", c.Trader); err != nil {
			return err
		}
		if key := c.Trader + " " + c.OrderId; marks[key] {
			return invalid("the cancellation of %s appears twice", c.OrderId)
		} else {
			marks[key] = true
		}
	}
	for _, m := range g.Markets {
		if err := markets[m.Id].check(); err != nil {
			return err
		}
	}
	return nil
}

func (p Position) validate() error {
	what := "position " + p.Market + " " + p.Trader
	if _, err := pledgeway.Address("trader", p.Trader); err != nil {
		return err
	}
	if err := amounts(what, p.Margin, p.Claim, p.Fees); err != nil {
		return err
	}
	if err := signed(what, p.Cost, p.FundingIndex, p.Realized, p.Funding); err != nil {
		return err
	}
	if p.Empty() || p.Lots > MaxLots || p.Lots < -MaxLots || p.Lots == 0 && !p.Cost.IsZero() {
		return invalid("%s is empty, too large, or has a cost without lots", what)
	}
	return nil
}

func (g GenesisState) validateConfigs(markets map[string]*tally) error {
	versions := make(map[string]bool)
	for _, c := range g.Configs {
		t, ok := markets[c.Market]
		key := c.Market + " " + strconv.FormatUint(c.Config.Version, 10)
		if !ok || c.Config.Version == 0 || c.Config.Version > t.LastConfig || versions[key] {
			return invalid("config %s is unknown or appears twice", key)
		}
		if err := c.Config.Validate(); err != nil {
			return err
		}
		versions[key] = true
		if c.Config.Version == t.Config.Version {
			a, err := c.Config.Marshal()
			if err != nil {
				return err
			}
			b, err := t.Config.Marshal()
			if err != nil {
				return err
			}
			t.current = bytes.Equal(a, b)
		}
	}
	pending := make(map[string]bool)
	for _, p := range g.PendingConfigs {
		t, ok := markets[p.Market]
		if !ok || pending[p.Market] || p.Config.Version != t.LastConfig || p.Config.Version <= t.Config.Version || p.Approved != (p.EffectiveHeight > 0) {
			return invalid("the pending config of market %s is impossible", p.Market)
		}
		if err := p.Config.Validate(); err != nil {
			return err
		}
		pending[p.Market] = true
	}
	return nil
}

// validateOrders checks the orders against the receipts of what they did.
func (g GenesisState) validateOrders(markets map[string]*tally) error {
	type done struct {
		lots  uint64
		value sdkmath.Int
	}
	receipts := make(map[string]done)
	record := func(order string, lots, price uint64) {
		d, ok := receipts[order]
		if !ok {
			d.value = sdkmath.ZeroInt()
		}
		receipts[order] = done{d.lots + lots, d.value.Add(sdkmath.NewIntFromUint64(lots).Mul(sdkmath.NewIntFromUint64(price)))}
	}
	fills := make(map[string]bool, len(g.Fills))
	for _, f := range g.Fills {
		key := f.Market + " " + f.Id
		if markets[f.Market] == nil || fills[key] {
			return invalid("fill %s is unknown or appears twice", key)
		}
		fills[key] = true
		if f.Lots == 0 || f.Lots > MaxLots || f.Price == 0 || f.Price > MaxPrice {
			return invalid("fill %s has an impossible size or price", key)
		}
		for _, l := range []Leg{f.Buy, f.Sell} {
			if l.Closed > f.Lots || l.Opened != f.Lots-l.Closed {
				return invalid("fill %s does not add up", key)
			}
			if err := signed("fill "+key, l.Realized, l.Fee); err != nil {
				return err
			}
			record(l.OrderId, f.Lots, f.Price)
		}
	}
	for _, l := range g.Liquidations {
		t, ok := markets[l.Market]
		if !ok || l.Id != t.liquidations+1 {
			return invalid("the liquidations of market %s are not complete and in order", l.Market)
		}
		t.liquidations++
		if err := amounts("a liquidation of market "+l.Market, l.Shortfall, l.InsuranceDraw, l.Deficit, l.InsuranceFee, l.LiquidatorFee); err != nil {
			return err
		}
		if err := signed("a liquidation of market "+l.Market, l.Equity, l.Realized); err != nil {
			return err
		}
		if l.Lots == 0 || l.Lots > MaxLots || l.Price == 0 || l.Price > MaxPrice || !l.Shortfall.Equal(l.InsuranceDraw.Add(l.Deficit)) {
			return invalid("liquidation %d of market %s does not add up", l.Id, l.Market)
		}
		t.drawn, t.deficit = t.drawn.Add(l.InsuranceDraw), t.deficit.Add(l.Deficit)
		if l.OrderId != "" {
			record(l.OrderId, l.Lots, l.Price)
		}
	}
	for _, o := range g.Orders {
		if err := intents.ValidateIntentID(o.Id); err != nil {
			return err
		}
		if _, err := pledgeway.Address("trader", o.Trader); err != nil {
			return err
		}
		if err := amounts("order "+o.Id, o.Value, o.Fee, o.Waived); err != nil {
			return err
		}
		d, ok := receipts[o.Id]
		if !ok {
			d.value = sdkmath.ZeroInt()
		}
		t := markets[o.Terms.Market]
		if t == nil || o.Lots == 0 || o.Lots > MaxLots || o.Filled > o.Lots || o.Filled != d.lots || !o.Value.Equal(d.value) {
			return invalid("order %s is of an unknown market or does not match its fills", o.Id)
		}
		if o.Waived.GT(o.Value) || !o.Fee.Equal(o.Due(t.Terms)) {
			return invalid("order %s did not pay the fee it was signed for", o.Id)
		}
		delete(receipts, o.Id)
	}
	if len(receipts) > 0 {
		return invalid("%d orders with fills are missing or appear twice", len(receipts))
	}
	return nil
}
